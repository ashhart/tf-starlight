package e2e_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ashhart/tf-starlight/internal/crypto/secret"
	"github.com/ashhart/tf-starlight/internal/ids"
)

func TestResponseLifecyclePreservesOwnerRouteAndOptions(t *testing.T) {
	f := startStarlight(t, nil)
	var calls atomic.Int64
	var failedDelete atomic.Bool
	failedDelete.Store(true)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer provider-key" || r.Header.Get("OpenAI-Organization") != "org-example" || r.Header.Get("OpenAI-Project") != "proj-example" {
			t.Errorf("lifecycle credential or account headers lost: %v", r.Header)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "POST" && r.URL.Path == "/v1/responses":
			io.WriteString(w, `{"id":"resp_wave","object":"response","status":"queued"}`)
		case r.Method == "GET" && r.URL.Path == "/v1/responses/resp_wave/input_items":
			if r.URL.Query().Get("after") != "item_1" || r.URL.Query().Get("limit") != "2" || r.URL.Query().Get("order") != "asc" {
				t.Errorf("pagination lost: %s", r.URL.RawQuery)
			}
			io.WriteString(w, `{"object":"list","data":[{"id":"item_2"}],"has_more":false}`)
		case r.Method == "GET" && r.URL.Query().Get("stream") == "true":
			if r.URL.Query().Get("starting_after") != "4" || r.URL.Query().Get("include[]") != "reasoning.encrypted_content" || r.URL.Query().Get("include_obfuscation") != "false" {
				t.Errorf("stream options lost: %s", r.URL.RawQuery)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "event: response.output_text.delta\ndata: {\"sequence_number\":5,\"delta\":\"hello\"}\n\n")
			http.NewResponseController(w).Flush()
			io.WriteString(w, "event: response.completed\ndata: {\"sequence_number\":6,\"response\":{\"id\":\"resp_wave\"}}\n\n")
		case r.Method == "POST" && r.URL.Path == "/v1/responses/resp_wave/cancel":
			io.WriteString(w, `{"id":"resp_wave","status":"cancelled"}`)
		case r.Method == "DELETE":
			if failedDelete.Load() {
				w.WriteHeader(409)
				io.WriteString(w, `{"error":{"message":"active"}}`)
			} else {
				io.WriteString(w, `{"id":"resp_wave","deleted":true}`)
			}
		case r.Method == "GET" && r.URL.Path == "/v1/responses/resp_wave":
			io.WriteString(w, `{"id":"resp_wave","status":"completed"}`)
		default:
			t.Errorf("unexpected upstream %s %s", r.Method, r.URL.String())
			w.WriteHeader(404)
		}
	}))
	defer upstream.Close()
	f.waveModel(upstream.URL+"/v1", "lifecycle", "chat", "openai.responses")
	resp, body := f.call("POST", "/v1/responses", f.key, `{"model":"lifecycle","input":"test","background":true}`)
	if resp.StatusCode != 200 || !strings.Contains(body, "resp_wave") {
		t.Fatalf("create %d %s", resp.StatusCode, body)
	}
	other := f.secondUserKey()
	restricted, hash := secret.Generate(secret.APIKey)
	exec(t, f.pool, `INSERT INTO api_keys (id, public_id, secret_hash, name, owner_type, owner_id, project_id, models)
		VALUES ($1,$2,$3,'narrow','user',$4,$5,$6)`, ids.New(), secret.PublicID(restricted), hash, f.user.ID, f.project, []string{"qwen3.8-27b"})
	localTask, taskHash := secret.Generate(secret.Task)
	taskID := ids.New()
	exec(t, f.pool, `INSERT INTO tasks (id,root_id,depth,name,owner_type,owner_id,project_id,token_hash,models,max_depth,max_concurrency,expires_at)
		VALUES ($1,$1,0,'local','user',$2,$3,$4,$5,2,4,now()+interval '1 hour')`, taskID, f.user.ID, f.project, taskHash, []string{"lifecycle"})
	before := calls.Load()
	for _, tc := range []struct{ method, path string }{
		{"GET", "/v1/responses/resp_wave?stream=true&starting_after=4"},
		{"GET", "/v1/responses/resp_wave/input_items"},
		{"POST", "/v1/responses/resp_wave/cancel"},
		{"DELETE", "/v1/responses/resp_wave"},
	} {
		for _, key := range []string{other, restricted, localTask} {
			if resp, _ := f.call(tc.method, tc.path, key, ""); resp.StatusCode != 404 {
				t.Errorf("owner or credential scope: %s %d", tc.path, resp.StatusCode)
			}
		}
	}
	if calls.Load() != before {
		t.Fatal("wrong owner reached upstream")
	}
	for _, path := range []string{"/v1/responses/resp_wave?stream=true&stream=false", "/v1/responses/resp_wave/input_items?before=item_1"} {
		if resp, _ := f.call("GET", path, f.key, ""); resp.StatusCode != 400 {
			t.Fatalf("invalid query %d", resp.StatusCode)
		}
	}
	if calls.Load() != before {
		t.Fatal("invalid query reached upstream")
	}
	resp, body = f.call("GET", "/v1/responses/resp_wave?stream=true&starting_after=4&include=reasoning.encrypted_content&include_obfuscation=false", f.key, "")
	if resp.StatusCode != 200 || !strings.Contains(body, `"sequence_number":5`) || !strings.Contains(body, "response.completed") {
		t.Fatalf("replay %d %s", resp.StatusCode, body)
	}
	resp, body = f.call("GET", "/v1/responses/resp_wave/input_items?after=item_1&limit=2&order=asc", f.key, "")
	if resp.StatusCode != 200 || !strings.Contains(body, "item_2") {
		t.Fatalf("items %d %s", resp.StatusCode, body)
	}
	if resp, _ := f.call("DELETE", "/v1/responses/resp_wave", f.key, ""); resp.StatusCode != 409 {
		t.Fatalf("failed delete %d", resp.StatusCode)
	}
	if resp, _ := f.call("GET", "/v1/responses/resp_wave", f.key, ""); resp.StatusCode != 200 {
		t.Fatal("failed deletion lost ownership")
	}
	resp, body = f.call("POST", "/v1/responses/resp_wave/cancel", f.key, `{}`)
	if resp.StatusCode != 200 || !strings.Contains(body, "cancelled") {
		t.Fatalf("cancel %d %s", resp.StatusCode, body)
	}
	var usage int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM usage_events WHERE model_name='lifecycle'`).Scan(&usage); err != nil || usage != 1 {
		t.Fatalf("lifecycle charged new inference: %d %v", usage, err)
	}
	failedDelete.Store(false)
	if resp, _ := f.call("DELETE", "/v1/responses/resp_wave", f.key, ""); resp.StatusCode != 200 {
		t.Fatal("delete failed")
	}
	if resp, _ := f.call("GET", "/v1/responses/resp_wave", f.key, ""); resp.StatusCode != 404 {
		t.Fatal("deleted response retained owner")
	}
}
