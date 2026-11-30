package e2e_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ashhart/tf-starlight/internal/ids"
)

func (f *fleet) waveModel(base, name, kind, protocol string) (string, string) {
	provider, model, route := ids.New(), ids.New(), ids.New()
	sealed, err := f.starlight.Keys.Seal([]byte("provider-key"), "providers.credential:"+provider)
	if err != nil {
		f.t.Fatal(err)
	}
	exec(f.t, f.pool, `INSERT INTO providers (id,name,kind,base_url,credential,headers,max_classification,internal)
		VALUES ($1,$2,'openai_compatible',$3,$4,'{"OpenAI-Organization":"org-example","OpenAI-Project":"proj-example"}','internal',true)`, provider, name+"-provider", base, sealed)
	exec(f.t, f.pool, `INSERT INTO models (id,name,display_name,kind,route_policy) VALUES ($1,$2,$2,$3,'cloud_only')`, model, name, kind)
	exec(f.t, f.pool, `INSERT INTO model_grants (id,model_id,project_id) VALUES ($1,$2,$3)`, ids.New(), model, f.project)
	exec(f.t, f.pool, `INSERT INTO provider_routes (id,model_id,provider_id,upstream_model,protocols,price_input_micros)
		VALUES ($1,$2,$3,$4,$5,1000000)`, route, model, provider, "upstream-"+name, []string{protocol})
	f.starlight.Egress.Allow(map[string]bool{"127.0.0.1": true}, false)
	return model, route
}

func TestRankingGatewayProtocolsAndSettlement(t *testing.T) {
	f := startStarlight(t, nil)
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer provider-key" {
			t.Errorf("provider method/auth: %s %v", r.Method, r.Header)
		}
		var body map[string]json.RawMessage
		data, _ := io.ReadAll(r.Body)
		if json.Unmarshal(data, &body) != nil {
			t.Errorf("invalid forwarded JSON")
		}
		for _, key := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens", "priority"} {
			if _, ok := body[key]; ok {
				t.Errorf("generation field injected: %s", key)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		switch string(body["model"]) {
		case `"upstream-rank-v1"`:
			io.WriteString(w, `{"results":[{"index":0,"relevance_score":0.9}],"usage":{"total_tokens":47}}`)
		case `"upstream-rank-v2"`:
			io.WriteString(w, `{"results":[{"index":0,"relevance_score":0.9}],"meta":{"billed_units":{"search_units":1}}}`)
		case `"upstream-rank-tei"`:
			io.WriteString(w, `[{"index":0,"score":0.9}]`)
		case `"upstream-rank-score"`:
			if r.URL.Path != "/score" {
				t.Errorf("score path %s", r.URL.Path)
			}
			io.WriteString(w, `{"object":"list","data":[{"index":0,"score":0.9}],"usage":{"prompt_tokens":47,"completion_tokens":0,"total_tokens":47}}`)
		default:
			t.Errorf("wrong upstream model %s", body["model"])
		}
	}))
	defer upstream.Close()
	for _, tc := range []struct {
		name, protocol, path, body string
		observed                   bool
	}{
		{"rank-v1", "rerank.v1", "/v1/rerank", `"query":"q","documents":["a"]`, true},
		{"rank-v2", "rerank.v2", "/v2/rerank", `"query":"q","documents":["a"]`, false},
		{"rank-tei", "rerank.tei", "/v1/rerank", `"query":"q","texts":["a"]`, false},
		{"rank-score", "rerank.score", "/v1/score", `"text_1":"q","text_2":["a"]`, true},
	} {
		mid, _ := f.waveModel(upstream.URL, tc.name, "rerank", tc.protocol)
		resp, body := f.call("POST", tc.path, f.key, `{"model":"`+tc.name+`",`+tc.body+`}`, "X-Starlight-Priority", "batch")
		if resp.StatusCode != 200 || resp.Header.Get("X-Starlight-Route") != "cloud" {
			t.Fatalf("%s: %d %s", tc.name, resp.StatusCode, body)
		}
		var prompt, completion, cost int64
		if err := f.pool.QueryRow(f.ctx, `SELECT prompt_tokens,completion_tokens,cost_micros FROM usage_events WHERE model_id=$1`, mid).Scan(&prompt, &completion, &cost); err != nil {
			t.Fatal(err)
		}
		var observed bool
		if err := f.pool.QueryRow(f.ctx, `SELECT observed FROM terminal_leases WHERE receipt::jsonb->>'model'=$1`, mid).Scan(&observed); err != nil {
			t.Fatal(err)
		}
		if completion != 0 || observed != tc.observed || prompt <= 0 || cost != prompt || tc.observed && prompt != 47 {
			t.Fatalf("%s accounting %d %d %d %v", tc.name, prompt, completion, cost, observed)
		}
		if resp, body := f.call("POST", "/v1/chat/completions", f.key, `{"model":"`+tc.name+`","messages":[]}`); resp.StatusCode != 400 {
			t.Fatalf("reranker chat: %d %s", resp.StatusCode, body)
		}
	}
	before := calls.Load()
	if resp, _ := f.call("POST", "/v1/rerank", f.key, `{"model":"qwen3.8-27b","query":"q","documents":["a"]}`); resp.StatusCode != 400 {
		t.Fatalf("chat ranking: %d", resp.StatusCode)
	}
	if resp, _ := f.call("POST", "/v1/rerank", f.key, `{"model":"rank-v1","query":"q","documents":["a"],"stream":true}`); resp.StatusCode != 400 {
		t.Fatalf("stream ranking: %d", resp.StatusCode)
	}
	if resp, _ := f.call("POST", "/v1/rerank", f.key, `{"model":"rank-v2","query":"q","documents":["a"]}`); resp.StatusCode != 503 {
		t.Fatalf("dialect widened: %d", resp.StatusCode)
	}
	if calls.Load() != before {
		t.Fatal("refused request reached provider")
	}
	exec(t, f.pool, `UPDATE model_grants SET max_context=300 WHERE model_id=(SELECT id FROM models WHERE name='rank-v1')`)
	f.starlight.Catalog.Flush()
	if resp, _ := f.call("POST", "/v1/rerank", f.key, `{"model":"rank-v1","query":"`+strings.Repeat("q", 100)+`","documents":["a"]}`); resp.StatusCode != 400 {
		t.Fatalf("pair context grant: %d", resp.StatusCode)
	}
	exec(t, f.pool, `DELETE FROM model_grants WHERE model_id=(SELECT id FROM models WHERE name='rank-v1')`)
	f.starlight.Catalog.Flush()
	if resp, _ := f.call("POST", "/v1/rerank", f.key, `{"model":"rank-v1","query":"q","documents":["a"]}`); resp.StatusCode != 404 {
		t.Fatalf("missing model grant: %d", resp.StatusCode)
	}
}
