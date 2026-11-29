package gateway

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ashhart/tf-starlight/internal/catalog"
	"github.com/ashhart/tf-starlight/internal/providers"
)

func rankInfo(t *testing.T, protocol, raw string) (Info, error) {
	t.Helper()
	b, err := ParseBody([]byte(raw))
	if err != nil {
		return Info{}, err
	}
	return inspect(protocol, b, []byte(raw))
}

func TestRankingPairsAndContextAdmission(t *testing.T) {
	in, err := rankInfo(t, providers.Rerank, `{"model":"rank","query":"abc","documents":["d","ef"],"top_n":1}`)
	if err != nil || in.Estimate != 521 || in.ContextEstimate != 261 || in.MaxTokens != 0 || in.MaxField != "" {
		t.Fatalf("pair work %+v, %v", in, err)
	}
	b, _ := ParseBody([]byte(`{"model":"rank"}`))
	if err := applyMax(b, &in, catalog.Grant{MaxContext: 260}, 8192, providers.Rerank); err == nil {
		t.Fatal("pair context grant bypassed")
	}
	if err := applyMax(b, &in, catalog.Grant{MaxContext: 261}, 8192, providers.Rerank); err != nil || strings.Contains(string(b.Bytes()), "max_tokens") {
		t.Fatalf("scoring invented output capacity: %s, %v", b.Bytes(), err)
	}
	for _, raw := range []string{
		`{"model":"rank","text_1":["a","b"],"text_2":"q"}`,
		`{"model":"rank","text_1":"q","text_2":["a","b"]}`,
		`{"model":"rank","text_1":["a","b"],"text_2":["q","q"]}`,
	} {
		got, err := rankInfo(t, providers.Score, raw)
		if err != nil || got.Estimate != 516 {
			t.Fatalf("broadcast %s: %+v %v", raw, got, err)
		}
	}
}

func TestRankingRefusesMalformedAndGenerationInputs(t *testing.T) {
	for _, raw := range []string{
		`{"model":"rank","query":"","documents":["a"]}`,
		`{"model":"rank","query":"q","documents":[]}`,
		`{"model":"rank","query":"q","documents":[null]}`,
		`{"model":"rank","query":"q","documents":[{"text":"a","text":"b"}]}`,
		`{"model":"rank","query":"q","documents":[[{"type":"image_url","text":"a"}]]}`,
		`{"model":"rank","query":"q","documents":["a"],"top_n":0}`,
		`{"model":"rank","query":"q","documents":["a"],"top_n":"1"}`,
		`{"model":"rank","query":"q","documents":["a"],"top_n":1.0}`,
		`{"model":"rank","query":"q","documents":["a"],"stream":true}`,
		`{"model":"rank","query":"q","documents":["a"],"max_tokens":8}`,
		`{"model":"rank","query":"q","documents":["a"],"priority":"background"}`,
		`{"model":"rank","query":"q","documents":["a"],"texts":["b"]}`,
	} {
		if _, err := rankInfo(t, providers.Rerank, raw); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	for _, raw := range []string{
		`{"model":"rank","text_1":["a","b"],"text_2":["a","b","c"]}`,
		`{"model":"rank","text_1":"q","text_2":["a"],"top_n":1}`,
		`{"model":"rank","text_1":"q","text_2":null}`,
	} {
		if _, err := rankInfo(t, providers.Score, raw); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	docs := make([]string, maxRankingPairs+1)
	for i := range docs {
		docs[i] = "document"
	}
	raw, _ := json.Marshal(map[string]any{"model": "rank", "query": "q", "documents": docs})
	if _, err := rankInfo(t, providers.Rerank, string(raw)); err == nil {
		t.Fatal("unbounded pair count")
	}
}

func TestRankingTextShapesAndModelKinds(t *testing.T) {
	for _, raw := range []string{
		`{"model":"rank","query":{"text":"q"},"documents":[{"text":"a","id":"document-1"}]}`,
		`{"model":"rank","query":[{"type":"text","text":"q"}],"documents":[[{"type":"text","text":"a"}]]}`,
	} {
		if _, err := rankInfo(t, providers.Rerank, raw); err != nil {
			t.Errorf("refused %s: %v", raw, err)
		}
	}
	if _, err := rankInfo(t, providers.TEIRerank, `{"model":"rank","query":"q","texts":[{"text":"a"}]}`); err == nil {
		t.Fatal("TEI silently accepted non-string text")
	}
	if _, err := rankInfo(t, providers.RerankV2, `{"model":"rank","query":"q","documents":[{"text":"a"}]}`); err == nil {
		t.Fatal("Cohere v2 silently accepted non-string text")
	}
	for _, p := range []string{providers.Rerank, providers.RerankV2, providers.TEIRerank, providers.Score} {
		if !servesKind(p, "rerank") || servesKind(p, "chat") || servesKind(p, "embedding") {
			t.Fatalf("kind leak: %s", p)
		}
	}
	for _, p := range []string{providers.ChatCompletions, providers.Completions, providers.Messages, providers.Responses, providers.Embeddings} {
		if servesKind(p, "rerank") {
			t.Fatalf("reranker used for %s", p)
		}
	}
}

func TestRankingUsageNeverInventsTokens(t *testing.T) {
	for _, raw := range []string{
		`{"results":[],"usage":{"total_tokens":47}}`,
		`{"data":[],"usage":{"prompt_tokens":47,"completion_tokens":0,"total_tokens":47}}`,
		`{"results":[],"usage":{"input_tokens":47,"output_tokens":0}}`,
		`{"usage":{"total_tokens":47},"Usage":{"total_tokens":0}}`,
	} {
		m := &meter{protocol: providers.Rerank}
		m.body([]byte(raw))
		if !m.usage.Observed || m.usage.Prompt != 47 || m.usage.Completion != 0 {
			t.Fatalf("lost tokens %s: %+v", raw, m.usage)
		}
	}
	for _, raw := range []string{
		`[{"index":0,"score":0.8}]`, `{"results":[],"meta":{"billed_units":{"search_units":1}}}`,
		`{"usage":{}}`, `{"usage":{"total_tokens":"47"}}`, `{"usage":{"total_tokens":-1}}`,
		`{"usage":{"total_tokens":1.5}}`, `{"usage":{"total_tokens":47,"total_tokens":0}}`,
		`{"usage":{"total_tokens":47,"TOTAL_TOKENS":0}}`, `{"usage":{"total_tokens":47,"prompt_tokens":30}}`,
		`{"usage":{"input_tokens":10,"prompt_tokens":10}}`, `{"usage":{"total_tokens":47,"completion_tokens":1}}`,
		`{"error":{"message":"failed"},"usage":{"total_tokens":47}}`,
	} {
		m := &meter{protocol: providers.Rerank}
		m.body([]byte(raw))
		if m.usage.Observed {
			t.Fatalf("invented/ambiguous usage: %s", raw)
		}
	}
}
