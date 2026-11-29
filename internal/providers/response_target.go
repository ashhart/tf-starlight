package providers

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var responseName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

var responseIncludes = map[string]bool{
	"file_search_call.results": true, "web_search_call.results": true,
	"web_search_call.action.sources": true, "message.input_image.image_url": true,
	"computer_call_output.output.image_url": true, "code_interpreter_call.outputs": true,
	"reasoning.encrypted_content": true, "message.output_text.logprobs": true,
}

// ResponseTarget builds a bounded, canonical path to an existing response; it accepts no destination URL.
func ResponseTarget(method, id, operation, rawQuery string) (string, error) {
	if !responseName.MatchString(id) || len(rawQuery) > 4096 {
		return "", fmt.Errorf("invalid response id or query length")
	}
	switch {
	case operation == "" && (method == http.MethodGet || method == http.MethodDelete):
	case operation == "input_items" && method == http.MethodGet:
	case operation == "cancel" && method == http.MethodPost:
	default:
		return "", fmt.Errorf("unsupported response operation")
	}
	q, err := url.ParseQuery(rawQuery)
	if err != nil || method != http.MethodGet && len(q) != 0 {
		return "", fmt.Errorf("invalid response query")
	}
	out := url.Values{}
	for key, values := range q {
		if key == "include" || key == "include[]" {
			if len(values) > len(responseIncludes) || len(out["include[]"]) != 0 {
				return "", fmt.Errorf("invalid or repeated include")
			}
			seen := map[string]bool{}
			for _, v := range values {
				if !responseIncludes[v] || seen[v] {
					return "", fmt.Errorf("invalid or repeated include value")
				}
				seen[v] = true
				out.Add("include[]", v)
			}
			continue
		}
		if len(values) != 1 {
			return "", fmt.Errorf("repeated response query parameter %s", key)
		}
		v := values[0]
		valid := false
		if operation == "" {
			switch key {
			case "stream", "include_obfuscation":
				valid = v == "true" || v == "false"
			case "starting_after":
				valid = decimal(v, 0, 1<<53-1)
			}
		} else if operation == "input_items" {
			switch key {
			case "after":
				valid = responseName.MatchString(v)
			case "limit":
				valid = decimal(v, 1, 100)
			case "order":
				valid = v == "asc" || v == "desc"
			}
		}
		if !valid {
			return "", fmt.Errorf("unsupported or invalid response query parameter %s", key)
		}
		out.Set(key, v)
	}
	if out.Has("starting_after") && out.Get("stream") != "true" {
		return "", fmt.Errorf("starting_after requires stream=true")
	}
	path := "/responses/" + id
	if operation != "" {
		path += "/" + operation
	}
	if len(out) != 0 {
		path += "?" + out.Encode()
	}
	return path, nil
}

func decimal(s string, low, high int64) bool {
	if s == "" || len(s) > 16 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return err == nil && n >= low && n <= high
}

func canonicalResponsePath(method, path string) (string, error) {
	base, query, _ := strings.Cut(path, "?")
	if !strings.HasPrefix(base, "/responses/") {
		return "", fmt.Errorf("invalid response path")
	}
	id, operation, _ := strings.Cut(strings.TrimPrefix(base, "/responses/"), "/")
	return ResponseTarget(method, id, operation, query)
}
