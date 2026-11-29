package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ashhart/tf-starlight/internal/httpx"
)

type lifecycleReader struct {
	body io.ReadCloser
	idle time.Duration
}

func (r lifecycleReader) Read(p []byte) (int, error) {
	var expired atomic.Bool
	timer := time.AfterFunc(r.idle, func() {
		expired.Store(true)
		_ = r.body.Close()
	})
	n, err := r.body.Read(p)
	timer.Stop()
	if expired.Load() {
		return n, context.DeadlineExceeded
	}
	return n, err
}

// relayStored bounds lifecycle I/O without interpreting, rebuilding or charging a provider's saved event stream.
func relayStored(ctx context.Context, w http.ResponseWriter, resp *http.Response, limit int64, idle, writeTimeout time.Duration) {
	stop := context.AfterFunc(ctx, func() { _ = resp.Body.Close() })
	defer stop()
	rc := http.NewResponseController(w)
	defer func() { _ = rc.SetWriteDeadline(time.Now().Add(writeTimeout)) }()
	reader := lifecycleReader{body: resp.Body, idle: idle}
	ct := resp.Header.Get("Content-Type")
	streaming := resp.StatusCode == http.StatusOK && strings.HasPrefix(strings.ToLower(ct), "text/event-stream")
	if !streaming {
		body, err := io.ReadAll(io.LimitReader(reader, limit+1))
		if err != nil || int64(len(body)) > limit || ctx.Err() != nil {
			_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
			httpx.Write(w, httpx.OpenAI, httpx.Errorf(http.StatusBadGateway, "upstream_error", "the stored response could not be read"))
			return
		}
		w.Header().Set("Content-Type", ct)
		if retry := resp.Header.Get("Retry-After"); retry != "" {
			w.Header().Set("Retry-After", retry)
		}
		_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
		w.WriteHeader(resp.StatusCode)
		if _, err := w.Write(body); err != nil {
			panic(http.ErrAbortHandler)
		}
		return
	}
	if resp.ContentLength > limit {
		_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
		httpx.Write(w, httpx.OpenAI, httpx.Errorf(http.StatusBadGateway, "upstream_error", "stored event stream exceeds the gateway byte limit"))
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	w.WriteHeader(resp.StatusCode)
	if err := rc.Flush(); err != nil {
		panic(http.ErrAbortHandler)
	}
	buffer := make([]byte, 32<<10)
	var sent int64
	emptyReads := 0
	for {
		_ = rc.SetWriteDeadline(time.Time{})
		n, err := reader.Read(buffer[:min(int64(len(buffer)), limit-sent+1)])
		if ctx.Err() != nil || sent+int64(n) > limit {
			panic(http.ErrAbortHandler)
		}
		if n > 0 {
			emptyReads = 0
			_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
			if _, writeErr := w.Write(buffer[:n]); writeErr != nil {
				panic(http.ErrAbortHandler)
			}
			if flushErr := rc.Flush(); flushErr != nil {
				panic(http.ErrAbortHandler)
			}
			sent += int64(n)
		} else {
			emptyReads++
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return
			}
			panic(http.ErrAbortHandler)
		}
		if emptyReads > 100 {
			panic(http.ErrAbortHandler)
		}
	}
}
