package gateway

import (
	"encoding/json"

	"github.com/ashhart/tf-starlight/internal/observations"
)

// rankingUsage accepts explicit token counts, never a vendor's document or search-unit billing count.
func (m *meter) rankingUsage(data []byte) {
	parsed, err := ParseBody(data)
	if err != nil {
		return
	}
	usage, ok := parsed.Raw("usage")
	if !ok || !uniqueCalibrationJSON(usage) {
		return
	}
	if raw, exists := parsed.Raw("error"); exists && reportedError(raw) {
		return
	}
	var u struct {
		Prompt     *int64 `json:"prompt_tokens"`
		Input      *int64 `json:"input_tokens"`
		Total      *int64 `json:"total_tokens"`
		Completion *int64 `json:"completion_tokens"`
		Output     *int64 `json:"output_tokens"`
	}
	if json.Unmarshal(usage, &u) != nil {
		return
	}
	for _, n := range []*int64{u.Prompt, u.Input, u.Total, u.Completion, u.Output} {
		if n != nil && (*n < 0 || *n > observations.MaxCounter) {
			return
		}
	}
	if u.Completion != nil && *u.Completion != 0 || u.Output != nil && *u.Output != 0 || u.Prompt != nil && u.Input != nil {
		return
	}
	prompt := u.Prompt
	if prompt == nil {
		prompt = u.Input
	}
	if prompt != nil && u.Total != nil && *prompt != *u.Total {
		return
	}
	if prompt == nil {
		prompt = u.Total
	}
	if prompt != nil {
		m.usage.Prompt, m.usage.Observed = *prompt, true
	}
}
