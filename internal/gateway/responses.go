package gateway

import (
	"context"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/ashhart/tf-starlight/internal/admission"
	"github.com/ashhart/tf-starlight/internal/db"
	"github.com/ashhart/tf-starlight/internal/httpx"
	"github.com/ashhart/tf-starlight/internal/ids"
	"github.com/ashhart/tf-starlight/internal/providers"
)

var responseID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

type owner struct {
	principalType, principalID, projectID string
	replica, route                        *string
}

func (g *Gateway) owner(ctx context.Context, id string) (owner, bool) {
	var o owner
	err := g.Pool.QueryRow(ctx, `SELECT principal_type, principal_id, project_id, replica_id, route_id FROM response_objects
		WHERE response_id = $1 AND expires_at > now()`, id).Scan(&o.principalType, &o.principalID, &o.projectID, &o.replica, &o.route)
	return o, err == nil
}

func (c *call) owns(o owner) bool {
	p := c.caller.P
	return o.principalType == string(p.Type) && o.principalID == p.ID && o.projectID == p.ProjectID
}

// continuation pins a previous_response_id request to the replica or route that stored it, for its owner only.
func (g *Gateway) continuation(ctx context.Context, c *call) error {
	if c.protocol != providers.Responses || c.info.PreviousID == "" {
		return nil
	}
	o, ok := g.owner(ctx, c.info.PreviousID)
	if !ok || !c.owns(o) {
		e := httpx.Errorf(http.StatusNotFound, "previous_response_not_found", "previous_response_id was not found")
		e.Param = "previous_response_id"
		return e
	}
	if o.replica != nil {
		c.req.Only = *o.replica
		c.plan.cloud = nil
	} else {
		c.req.Only = *o.route
		c.plan.local = false
	}
	return nil
}

// remember records who owns a stored response so only they can read, delete or continue it.
func (g *Gateway) remember(ctx context.Context, c *call, l *admission.Lease, out relayed) {
	if c.protocol != providers.Responses || !c.info.Store || out.status != http.StatusOK || !responseID.MatchString(out.responseID) {
		return
	}
	var replica, route *string
	if l.Target.Local() {
		replica = &l.Target.ReplicaID
	} else {
		route = &l.Target.Route.ID
	}
	p := c.caller.P
	_, _ = g.Pool.Exec(context.WithoutCancel(ctx), `INSERT INTO response_objects (response_id, principal_type, principal_id, project_id, replica_id,
		route_id, expires_at) VALUES ($1,$2,$3,$4,$5,$6, now() + interval '7 days') ON CONFLICT (response_id) DO NOTHING`,
		out.responseID, string(p.Type), p.ID, p.ProjectID, replica, route)
}

// storedResponse keeps lifecycle requests on the owner's original route.
func (g *Gateway) storedResponse(w http.ResponseWriter, r *http.Request) {
	limit := 10 * time.Minute
	if v := g.Config.RequestTimeout.Duration; v > 0 && v < limit {
		limit = v
	}
	ctx, cancel := context.WithTimeout(r.Context(), limit)
	defer cancel()
	r = r.WithContext(ctx)
	rc := http.NewResponseController(w)
	deadline, _ := ctx.Deadline()
	_ = rc.SetReadDeadline(minTime(deadline, time.Now().Add(bodyDeadline)))
	defer rc.SetReadDeadline(time.Time{})
	caller, token, hint, ip, err := g.authenticate(r)
	if err != nil {
		g.refuse(w, httpx.OpenAI, err)
		return
	}
	id := r.PathValue("id")
	c := &call{caller: caller, token: token, hint: hint, ip: ip}
	if !responseID.MatchString(id) {
		httpx.Write(w, httpx.OpenAI, httpx.Errorf(http.StatusNotFound, "not_found", "response not found"))
		return
	}
	o, ok := g.owner(ctx, id)
	if !ok || !c.owns(o) || !g.responseScope(ctx, c, o) {
		httpx.Write(w, httpx.OpenAI, httpx.Errorf(http.StatusNotFound, "not_found", "response not found"))
		return
	}
	op := strings.TrimPrefix(r.URL.Path, "/v1/responses/"+id)
	op = strings.TrimPrefix(op, "/")
	path, err := providers.ResponseTarget(r.Method, id, op, r.URL.RawQuery)
	if err != nil {
		g.refuse(w, httpx.OpenAI, badParam("query", err.Error()))
		return
	}
	raw, err := httpx.ReadBody(r, 1024)
	if err != nil {
		g.refuse(w, httpx.OpenAI, err)
		return
	}
	if len(raw) != 0 {
		body, err := ParseBody(raw)
		if r.Method != http.MethodPost || err != nil || len(body.keys) != 0 {
			g.refuse(w, httpx.OpenAI, badParam("body", "response lifecycle requests accept no body fields"))
			return
		}
	}
	_ = rc.SetReadDeadline(time.Time{})
	watched, stopWatch := context.WithCancelCause(ctx)
	defer stopWatch(nil)
	stop := g.watch(watched, stopWatch, c)
	defer stop()
	var resp *http.Response
	if o.replica != nil {
		if op == "input_items" || r.URL.RawQuery != "" {
			g.refuse(w, httpx.OpenAI, badParam("query", "this local replica does not support input-item listing or retrieval query options"))
			return
		}
		resp, err = g.fromReplica(watched, *o.replica, r.Method, "/v1"+path)
	} else if o.route != nil {
		resp, err = g.fromRoute(watched, *o.route, r.Method, path)
	} else {
		err = providers.ErrProtocol
	}
	if err != nil {
		httpx.Write(w, httpx.OpenAI, httpx.Errorf(http.StatusBadGateway, "upstream_unreachable", "the server holding this response did not answer"))
		return
	}
	defer resp.Body.Close()
	if r.Method == http.MethodDelete && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = g.Pool.Exec(ctx, "DELETE FROM response_objects WHERE response_id = $1", id)
	}
	relayStored(watched, w, resp, maxResponse, time.Minute, 30*time.Second)
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (g *Gateway) fromReplica(ctx context.Context, replicaID, method, path string) (*http.Response, error) {
	var t admission.Target
	err := g.Pool.QueryRow(ctx, `SELECT r.id, r.node_id, n.address, d.id, d.revision, m.name FROM replicas r
		JOIN nodes n ON n.id = r.node_id JOIN deployments d ON d.id = r.deployment_id JOIN models m ON m.id = d.model_id
		WHERE r.id = $1 AND n.status = 'active'`, replicaID).Scan(&t.ReplicaID, &t.NodeID, &t.NodeAddress, &t.DeploymentID, &t.Revision, &t.ServedName)
	if db.NotFound(err) {
		return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"error":{"message":"the replica holding this response is gone","type":"not_found_error","code":"not_found"}}`))}, nil
	}
	if err != nil {
		return nil, err
	}
	d, err := g.Nodes.Do(ctx, &admission.Lease{ID: ids.New(), Target: t}, method, path, nil, "", "standard", 0)
	return d.Resp, err
}

func (g *Gateway) fromRoute(ctx context.Context, routeID, method, path string) (*http.Response, error) {
	route, err := g.Catalog.Route(ctx, routeID)
	if err != nil {
		return nil, err
	}
	return g.Providers.Fetch(ctx, route, method, path)
}
