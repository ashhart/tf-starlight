package gateway

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ashhart/tf-starlight/internal/authn"
	"github.com/ashhart/tf-starlight/internal/config"
	"github.com/ashhart/tf-starlight/internal/httpx"
)

func TestStoredResponseTimeoutStartsBeforeAuthentication(t *testing.T) {
	bounded := make(chan bool, 1)
	g := &Gateway{Proxies: &httpx.Proxies{}, Config: config.Defaults().Gateway}
	g.Config.RequestTimeout.Duration = 25 * time.Millisecond
	g.Auth = &authn.Authenticator{JWT: func(ctx context.Context, _ string) (string, error) {
		deadline, ok := ctx.Deadline()
		bounded <- ok && time.Until(deadline) <= 50*time.Millisecond
		<-ctx.Done()
		return "", ctx.Err()
	}}
	mux := http.NewServeMux()
	g.Register(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := srv.Client()
	client.Timeout = time.Second
	req, _ := http.NewRequest("GET", srv.URL+"/v1/responses/resp_slow", nil)
	req.Header.Set("Authorization", "Bearer eyJexample.payload.signature")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == 200 || !<-bounded {
		t.Fatal("authentication escaped the whole-operation deadline")
	}
}

func TestStoredStreamDeclaredOverflowIsRefusedBeforeSuccess(t *testing.T) {
	w := httptest.NewRecorder()
	resp := &http.Response{StatusCode: 200, ContentLength: 33,
		Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: {}\n\n"))}
	defer resp.Body.Close()
	relayStored(context.Background(), w, resp, 32, time.Second, time.Second)
	if w.Code != 502 || strings.Contains(w.Body.String(), "data: {}") {
		t.Fatalf("declared overflow: %d %s", w.Code, w.Body.String())
	}
}

func TestStoredSnapshotSizeIsCheckedBeforeSuccess(t *testing.T) {
	for _, size := range []int{32, 33} {
		w := httptest.NewRecorder()
		resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(strings.Repeat("x", size)))}
		relayStored(context.Background(), w, resp, 32, time.Second, time.Second)
		want := 200
		if size > 32 {
			want = 502
		}
		if w.Code != want || size > 32 && strings.Contains(w.Body.String(), strings.Repeat("x", 32)) {
			t.Fatalf("size %d: %d %s", size, w.Code, w.Body.String())
		}
	}
}

func TestStoredStreamOverflowAbortsHTTP(t *testing.T) {
	for _, extra := range []int{0, 1} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(strings.Repeat("x", 32+extra)))}
			defer resp.Body.Close()
			relayStored(r.Context(), w, resp, 32, time.Second, time.Second)
		}))
		resp, err := srv.Client().Get(srv.URL)
		if err != nil {
			srv.Close()
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		srv.Close()
		if extra == 0 && (err != nil || len(body) != 32) {
			t.Fatalf("exact limit: %d %v", len(body), err)
		}
		if extra == 1 && err == nil {
			t.Fatalf("truncated success: %d bytes", len(body))
		}
	}
}

func TestStoredReplayFlushesAndCancelsUpstream(t *testing.T) {
	closed := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"sequence_number\":7}\n\n")
		http.NewResponseController(w).Flush()
		<-r.Context().Done()
		close(closed)
	}))
	defer upstream.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, _ := http.NewRequestWithContext(r.Context(), "GET", upstream.URL, nil)
		resp, err := upstream.Client().Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		defer resp.Body.Close()
		relayStored(r.Context(), w, resp, 1024, time.Second, time.Second)
	}))
	defer proxy.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", proxy.URL, nil)
	resp, err := proxy.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || !strings.Contains(line, "sequence_number") {
		t.Fatalf("not promptly flushed: %q %v", line, err)
	}
	cancel()
	resp.Body.Close()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream kept running after downstream cancellation")
	}
}

func TestStoredReplayIdleTimeoutAbortsHTTP(t *testing.T) {
	closed := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {}\n\n")
		http.NewResponseController(w).Flush()
		<-r.Context().Done()
		close(closed)
	}))
	defer upstream.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, _ := http.NewRequestWithContext(r.Context(), "GET", upstream.URL, nil)
		resp, err := upstream.Client().Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		defer resp.Body.Close()
		relayStored(r.Context(), w, resp, 1024, 40*time.Millisecond, time.Second)
	}))
	defer proxy.Close()
	resp, err := proxy.Client().Get(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	if err == nil {
		t.Fatal("idle truncation returned successful EOF")
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("idle upstream body was not closed")
	}
}
