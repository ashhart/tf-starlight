package providers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ashhart/tf-starlight/internal/catalog"
)

func TestResponseTargetCanonicalQueries(t *testing.T) {
	got, err := ResponseTarget("GET", "resp_abc", "", "stream=true&starting_after=42&include=reasoning.encrypted_content&include_obfuscation=false")
	want := "/responses/resp_abc?include%5B%5D=reasoning.encrypted_content&include_obfuscation=false&starting_after=42&stream=true"
	if err != nil || got != want {
		t.Fatalf("canonical %q %v", got, err)
	}
	got, err = ResponseTarget("GET", "resp_abc", "input_items", "after=item_1&limit=100&order=asc")
	if err != nil || got != "/responses/resp_abc/input_items?after=item_1&limit=100&order=asc" {
		t.Fatalf("pagination %q %v", got, err)
	}
	for _, method := range []string{"DELETE", "GET"} {
		if _, err := ResponseTarget(method, "resp_abc", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ResponseTarget("POST", "resp_abc", "cancel", ""); err != nil {
		t.Fatal(err)
	}
}

func TestResponseTargetRefusesAmbiguityAndEscapes(t *testing.T) {
	for _, q := range []string{"stream=1", "stream=true&stream=false", "starting_after=1", "stream=true&starting_after=-1", "stream=true&starting_after=1.0", "stream=true&starting_after=9007199254740992", "include=invalid", "include=reasoning.encrypted_content&include[]=message.output_text.logprobs", "include[]=reasoning.encrypted_content&include[]=reasoning.encrypted_content", "include_obfuscation=yes", "url=https://other.example", "after=item_1", "stream=%GG", strings.Repeat("a", 4097)} {
		if _, err := ResponseTarget("GET", "resp_abc", "", q); err == nil {
			t.Errorf("accepted query %q", q)
		}
	}
	for _, q := range []string{"before=item_1", "limit=0", "limit=101", "limit=1&limit=2", "after=../secret", "order=random", "stream=true"} {
		if _, err := ResponseTarget("GET", "resp_abc", "input_items", q); err == nil {
			t.Errorf("accepted pagination %q", q)
		}
	}
	for _, path := range []string{"https://other.example/responses/a", "/responses/../secret", "/responses/a%2F..%2Fsecret", "/responses/a/cancel", "/responses/a/input_items/extra", "/responses/a#fragment"} {
		if _, err := canonicalResponsePath("GET", path); err == nil {
			t.Errorf("accepted path %q", path)
		}
	}
	if _, err := ResponseTarget("DELETE", "resp_abc", "", "stream=true"); err == nil {
		t.Fatal("DELETE query accepted")
	}
}

func TestResponseFetchPreservesBoundCredentialAndHeaders(t *testing.T) {
	var got http.Header
	var path, method string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, path, method = r.Header.Clone(), r.URL.RequestURI(), r.Method
		io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	e := NewDirectEgress()
	e.Allow(map[string]bool{"127.0.0.1": true}, false)
	creds := &Credentials{hits: map[string]cred{"p": {value: "provider-key", headers: map[string]string{"OpenAI-Organization": "org-example", "OpenAI-Project": "proj-example", "Authorization": "wrong", "Cookie": "wrong"}, expires: farFuture()}}}
	c := &Client{Egress: e, Creds: creds}
	route := catalog.ProviderRoute{ProviderID: "p", Kind: "openai_compatible", BaseURL: srv.URL + "/v1", Protocols: []string{Responses}}
	for _, action := range []struct{ method, path string }{
		{"GET", "/responses/resp_1?stream=true&starting_after=2"},
		{"GET", "/responses/resp_1/input_items?limit=1"},
		{"POST", "/responses/resp_1/cancel"},
		{"DELETE", "/responses/resp_1"},
	} {
		resp, err := c.Fetch(context.Background(), route, action.method, action.path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		canonical, _ := canonicalResponsePath(action.method, action.path)
		if path != "/v1"+canonical || method != action.method || got.Get("Authorization") != "Bearer provider-key" || got.Get("Cookie") != "" || got.Get("OpenAI-Organization") != "org-example" || got.Get("OpenAI-Project") != "proj-example" {
			t.Fatalf("routing/auth: %s %s %v", method, path, got)
		}
	}
	e.Allow(map[string]bool{"127.0.0.1": true}, true)
	if _, err := c.Fetch(context.Background(), route, "GET", "/responses/resp_1"); err == nil {
		t.Fatal("lifecycle egress with networking disabled")
	}
}

func TestRankingProviderPathsAreExplicit(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { path = r.URL.Path; io.WriteString(w, `{}`) }))
	defer srv.Close()
	e := NewDirectEgress()
	e.Allow(map[string]bool{"127.0.0.1": true}, false)
	c := &Client{Egress: e, Creds: &Credentials{hits: map[string]cred{"p": {value: "key", expires: farFuture()}}}}
	for _, protocol := range []string{Rerank, RerankV2, TEIRerank, Score} {
		route := catalog.ProviderRoute{ProviderID: "p", Kind: "openai_compatible", BaseURL: srv.URL + "/v2", Protocols: []string{protocol}}
		resp, err := c.Do(context.Background(), route, protocol, []byte(`{}`), http.Header{})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		want := "/v2/rerank"
		if protocol == Score {
			want = "/v2/score"
		}
		if path != want {
			t.Fatalf("%s path %s", protocol, path)
		}
		route.Protocols = []string{ChatCompletions}
		if _, err := c.Do(context.Background(), route, protocol, nil, nil); err != ErrProtocol {
			t.Fatalf("implicit ranking admission %v", err)
		}
	}
}
