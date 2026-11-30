package fakeengine

import "net/http"

// ranking returns distinct fixture dialects and catches generation-field injection in the node path.
func (e *Engine) ranking(w http.ResponseWriter, route string, req map[string]any) {
	for _, key := range []string{"priority", "max_tokens", "max_completion_tokens", "max_output_tokens"} {
		if _, exists := req[key]; exists {
			writeErr(w, http.StatusBadRequest, "unexpected_generation_field", key)
			return
		}
	}
	if _, tei := req["texts"]; tei {
		writeJSON(w, http.StatusOK, []map[string]any{{"index": 0, "score": 0.9}})
		return
	}
	if route == "POST /v1/score" {
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []map[string]any{{"index": 0, "score": 0.9}},
			"usage": map[string]any{"prompt_tokens": 47, "completion_tokens": 0, "total_tokens": 47}})
		return
	}
	out := map[string]any{"results": []map[string]any{{"index": 0, "relevance_score": 0.9}}}
	if route == "POST /v1/rerank" {
		out["usage"] = map[string]any{"total_tokens": 47}
	} else {
		out["meta"] = map[string]any{"billed_units": map[string]any{"search_units": 1}}
	}
	writeJSON(w, http.StatusOK, out)
}
