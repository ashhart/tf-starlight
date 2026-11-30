package gateway

import "context"

// responseScope applies today's model grant and credential limits to an already-owned resource.
func (g *Gateway) responseScope(ctx context.Context, c *call, o owner) bool {
	var deployment string
	var revision int
	err := g.Pool.QueryRow(ctx, `WITH target AS (
		SELECT model_id, '' AS deployment, 0 AS revision FROM provider_routes WHERE id = $1
		UNION ALL SELECT d.model_id, d.id::text, r.deployment_revision FROM replicas r
		JOIN deployments d ON d.id = r.deployment_id WHERE r.id = $2)
		SELECT m.id, m.name, t.deployment, t.revision FROM target t JOIN models m ON m.id = t.model_id
		WHERE m.status = 'active' AND EXISTS (SELECT 1 FROM model_grants
		WHERE model_id = m.id AND (project_id = $3 OR project_id IS NULL))`, o.route, o.replica, c.caller.P.ProjectID).
		Scan(&c.model.ID, &c.model.Name, &deployment, &revision)
	if err != nil {
		return false
	}
	allowed := c.caller.AllowsModel(c.model.Name)
	for _, name := range c.caller.Models {
		if allowed {
			break
		}
		model, _, err := g.Catalog.Resolve(ctx, c.caller.P.ProjectID, name)
		allowed = err == nil && model.ID == c.model.ID
	}
	if !allowed {
		return false
	}
	if task := c.caller.Task; task != nil {
		if task.LocalOnly && o.replica == nil {
			return false
		}
		if pins := task.Pins[c.model.Name]; len(pins) != 0 {
			for _, pin := range pins {
				if pin.Deployment == deployment && pin.Revision == revision {
					return true
				}
			}
			return false
		}
	}
	return true
}
