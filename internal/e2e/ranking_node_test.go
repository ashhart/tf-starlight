package e2e_test

import (
	"strings"
	"testing"
)

func TestRankingThroughSignedNodePermits(t *testing.T) {
	f := startStarlight(t, nil)
	exec(t, f.pool, `UPDATE models SET kind='rerank' WHERE id=$1`, f.model)
	f.enrolNode(f.nodeURL)
	for _, tc := range []struct{ method, path, input, want string }{
		{"POST", "/v1/rerank", `"query":"q","documents":["a"]`, `"relevance_score"`},
		{"PUT", "/rerank", `"query":"q","documents":["a"]`, `"relevance_score"`},
		{"POST", "/v2/rerank", `"query":"q","documents":["a"]`, `"search_units"`},
		{"POST", "/v1/rerank", `"query":"q","texts":["a"]`, `[{"index"`},
		{"POST", "/score", `"text_1":"q","text_2":["a"]`, `"data"`},
	} {
		resp, body := f.call(tc.method, tc.path, f.key, `{"model":"qwen3.8-27b",`+tc.input+`}`,
			"X-Starlight-Priority", "batch", "X-Starlight-Classification", "confidential")
		if resp.StatusCode != 200 || resp.Header.Get("X-Starlight-Route") != "local" || !strings.Contains(body, tc.want) {
			t.Fatalf("node %s %s: %d %s", tc.method, tc.path, resp.StatusCode, body)
		}
	}
	var leases, observations int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*),count(*) FILTER (WHERE observed) FROM terminal_leases`).Scan(&leases, &observations); err != nil {
		t.Fatal(err)
	}
	if leases != 5 || observations != 3 {
		t.Fatalf("dialect accounting: %d leases, %d token observations", leases, observations)
	}
}
