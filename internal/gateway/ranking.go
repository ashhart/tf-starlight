package gateway

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/ashhart/tf-starlight/internal/providers"
	"github.com/ashhart/tf-starlight/internal/routing"
)

const maxRankingPairs = 1024

func rankingProtocol(protocol string) bool {
	switch protocol {
	case providers.Rerank, providers.RerankV2, providers.TEIRerank, providers.Score:
		return true
	}
	return false
}

func servesKind(protocol, kind string) bool {
	if rankingProtocol(protocol) {
		return kind == "rerank"
	}
	if protocol == providers.Embeddings {
		return kind == "embedding"
	}
	return kind == "chat"
}

// inspectRanking counts every pair before admission; it never adds generation fields to a scoring request.
func inspectRanking(protocol string, b *Body, raw []byte, in Info) (Info, error) {
	stream, _, err := b.Bool("stream")
	if err != nil || stream {
		return in, badParam("stream", "ranking endpoints do not stream")
	}
	for _, field := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens", "n", "best_of", "stream_options", "priority"} {
		if _, ok := b.Raw(field); ok {
			return in, badParam(field, field+" is not supported on ranking endpoints")
		}
	}
	var left, right []string
	if protocol == providers.Score {
		for _, field := range []string{"query", "documents", "texts", "top_n", "return_documents", "return_text"} {
			if _, ok := b.Raw(field); ok {
				return in, badParam(field, field+" is not a pair-scoring field")
			}
		}
		left, err = scoringTexts(b, "text_1")
		if err == nil {
			right, err = scoringTexts(b, "text_2")
		}
	} else {
		query, _ := b.Raw("query")
		q, e := rankingText(query, protocol == providers.Rerank)
		if e != nil {
			return in, badParam("query", "query must contain nonempty text")
		}
		left = []string{q}
		field := "documents"
		if protocol == providers.TEIRerank {
			field = "texts"
			if _, exists := b.Raw("documents"); exists {
				return in, badParam("documents", "send documents or texts, not both")
			}
		} else if _, exists := b.Raw("texts"); exists {
			return in, badParam("texts", "this endpoint uses documents")
		}
		right, err = rankingList(b, field, protocol == providers.Rerank)
		if raw, present := b.Raw("top_n"); present {
			var top int64
			if json.Unmarshal(raw, &top) != nil || top <= 0 {
				return in, badParam("top_n", "top_n must be a positive integer")
			}
		}
	}
	if err != nil {
		return in, err
	}
	if len(left) != len(right) && len(left) != 1 && len(right) != 1 {
		return in, badParam("text_2", "text lists must have equal lengths or one side must contain one item")
	}
	instruction := ""
	for _, field := range []string{"instruction", "instruct"} {
		value, _, e := b.String(field)
		if e != nil {
			return in, badParam(field, "instruction must be text")
		}
		instruction += value
	}
	for _, field := range []string{"return_documents", "return_text", "raw_scores", "truncate", "return_logits", "return_prompt_token_ids"} {
		if _, _, e := b.Bool(field); e != nil {
			return in, badParam(field, e.Error())
		}
	}
	pairs := max(len(left), len(right))
	in.Choices = 1
	for i := range pairs {
		l, r := left[min(i, len(left)-1)], right[min(i, len(right)-1)]
		// UTF-8 bytes plus template allowance are a conservative estimate, not a tokenizer measurement.
		n := int64(len(l) + len(r) + len(instruction) + 256)
		in.Estimate += n
		in.ContextEstimate = max(in.ContextEstimate, n)
	}
	in.Estimate = max(in.Estimate, estimateTokens(raw))
	in.Affinity = routing.Affinity([]byte(left[0])[:min(len(left[0]), 4096)])
	return in, nil
}

func scoringTexts(b *Body, field string) ([]string, error) {
	v, ok := b.Raw(field)
	if ok && len(v) > 0 && v[0] == '"' {
		s, err := rankingText(v, false)
		if err == nil {
			return []string{s}, nil
		}
	}
	return rankingList(b, field, false)
}

func rankingList(b *Body, field string, objects bool) ([]string, error) {
	raw, ok := b.Raw(field)
	var rows []json.RawMessage
	if !ok || json.Unmarshal(raw, &rows) != nil || len(rows) == 0 || len(rows) > maxRankingPairs {
		return nil, badParam(field, field+" must be a nonempty list of at most 1024 text entries")
	}
	out := make([]string, len(rows))
	for i, row := range rows {
		s, err := rankingText(row, objects)
		if err != nil {
			return nil, badParam(field, field+" must contain nonempty text only")
		}
		out[i] = s
	}
	return out, nil
}

func rankingText(raw []byte, objects bool) (string, error) {
	var text string
	if len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &text) == nil && strings.TrimSpace(text) != "" {
		return text, nil
	}
	if objects && len(raw) > 0 && raw[0] == '{' {
		obj, err := ParseBody(raw)
		if err == nil {
			v, ok, e := obj.String("text")
			if e == nil && ok && strings.TrimSpace(v) != "" {
				return v, nil
			}
		}
	}
	if objects && len(raw) > 0 && raw[0] == '[' {
		var parts []json.RawMessage
		if json.Unmarshal(raw, &parts) == nil && len(parts) > 0 {
			var out bytes.Buffer
			for _, part := range parts {
				obj, err := ParseBody(part)
				if err != nil {
					return "", ErrBody
				}
				kind, _, err := obj.String("type")
				if err != nil || kind != "text" {
					return "", ErrBody
				}
				s, ok, err := obj.String("text")
				if err != nil || !ok {
					return "", ErrBody
				}
				out.WriteString(s)
			}
			if strings.TrimSpace(out.String()) != "" {
				return out.String(), nil
			}
		}
	}
	return "", ErrBody
}
