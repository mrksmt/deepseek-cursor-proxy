package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mrksmt/deepseek-cursor-proxy/internal/config"
)

// flakyUpstream fails the first `failures` requests with `status`, then answers.
func flakyUpstream(t *testing.T, failures int32, status int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !bytes.Contains(body, []byte(`"messages"`)) {
			t.Errorf("attempt %d got an empty or truncated body: %q", hits.Load()+1, body)
		}
		if n := hits.Add(1); n <= failures {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"error":{"message":"attempt %d failed"}}`, n)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"model":"deepseek-v4-pro","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(ts.Close)
	return ts, &hits
}

func postSimple(t *testing.T, proxyURL string) (int, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"model": "deepseek-v4-pro",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}}})
	req, _ := http.NewRequest(http.MethodPost, proxyURL+"/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer sk-test")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestRetriesTransientUpstreamErrors(t *testing.T) {
	for _, status := range []int{429, 500, 502, 503, 504} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			upstream, hits := flakyUpstream(t, 2, status)
			proxy := newTestProxy(t, upstream.URL, nil)
			code, body := postSimple(t, proxy.URL)
			if code != 200 || !strings.Contains(body, `"ok"`) {
				t.Fatalf("got %d %s, want 200 after retries", code, body)
			}
			if hits.Load() != 3 {
				t.Fatalf("upstream hits = %d, want 3", hits.Load())
			}
		})
	}
}

func TestDoesNotRetryClientErrors(t *testing.T) {
	upstream, hits := flakyUpstream(t, 100, http.StatusBadRequest)
	proxy := newTestProxy(t, upstream.URL, nil)
	code, body := postSimple(t, proxy.URL)
	if code != 400 || !strings.Contains(body, "attempt 1 failed") {
		t.Fatalf("got %d %s, want the upstream 400 passed through", code, body)
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream hits = %d, want 1", hits.Load())
	}
}

func TestRetriesExhaustedReturnsLastUpstreamError(t *testing.T) {
	upstream, hits := flakyUpstream(t, 100, http.StatusServiceUnavailable)
	proxy := newTestProxy(t, upstream.URL, func(c *config.Config) { c.UpstreamMaxRetries = 2 })
	code, body := postSimple(t, proxy.URL)
	if code != 503 || !strings.Contains(body, "attempt 3 failed") {
		t.Fatalf("got %d %s, want the third attempt's 503", code, body)
	}
	if hits.Load() != 3 {
		t.Fatalf("upstream hits = %d, want 3", hits.Load())
	}
}

func TestRetriesConnectionErrors(t *testing.T) {
	// A server that closes the first connection without answering.
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer upstream.Close()
	proxy := newTestProxy(t, upstream.URL, nil)
	if code, body := postSimple(t, proxy.URL); code != 200 {
		t.Fatalf("got %d %s, want 200 after reconnect", code, body)
	}
}

func TestRetryDelay(t *testing.T) {
	if d := retryDelay(time.Second, 0, 3*time.Second); d != 3*time.Second {
		t.Fatalf("Retry-After not honored: %s", d)
	}
	if d := retryDelay(time.Second, 0, time.Hour); d != maxRetryDelay {
		t.Fatalf("Retry-After not capped: %s", d)
	}
	if d := retryDelay(time.Second, 2, 0); d < 4*time.Second || d > 5*time.Second {
		t.Fatalf("backoff for attempt 2 = %s, want 4s..5s", d)
	}
	if d := parseRetryAfter("7"); d != 7*time.Second {
		t.Fatalf("parseRetryAfter(7) = %s", d)
	}
	if d := parseRetryAfter("garbage"); d != 0 {
		t.Fatalf("parseRetryAfter(garbage) = %s", d)
	}
}
