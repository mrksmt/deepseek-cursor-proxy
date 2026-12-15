package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mrksmt/deepseek-cursor-proxy/internal/config"
	"github.com/mrksmt/deepseek-cursor-proxy/internal/store"
)

// fakeDeepSeek is an upstream that validates conversation history the way
// DeepSeek does in thinking mode and replies with a scripted agent turn:
// tool call, tool call, final answer.
type fakeDeepSeek struct {
	t        *testing.T
	mu       sync.Mutex
	requests []map[string]any
}

var agentScript = []struct {
	reasoning string
	toolID    string
	toolName  string
	toolArgs  string
	content   string
}{
	{reasoning: "R1: read the file first", toolID: "call_1", toolName: "read_file", toolArgs: `{"path":"a.go"}`},
	{reasoning: "R2: now grep for usages", toolID: "call_2", toolName: "grep", toolArgs: `{"pattern":"Foo"}`},
	{reasoning: "R3: enough context", content: "done: Foo is used once"},
}

func (f *fakeDeepSeek) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var payload map[string]any
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.requests = append(f.requests, payload)
	f.mu.Unlock()

	messages, _ := payload["messages"].([]any)
	if msg := validateDeepSeekHistory(messages); msg != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, `{"error":{"message":%q,"type":"invalid_request_error"}}`, msg)
		return
	}

	toolResults := 0
	for _, m := range messages {
		if m.(map[string]any)["role"] == "tool" {
			toolResults++
		}
	}
	if toolResults >= len(agentScript) {
		http.Error(w, "script exhausted", http.StatusInternalServerError)
		return
	}
	step := agentScript[toolResults]

	if stream, _ := payload["stream"].(bool); stream {
		writeScriptedStream(w, step.reasoning, step.toolID, step.toolName, step.toolArgs, step.content)
		return
	}
	message := map[string]any{
		"role":              "assistant",
		"content":           step.content,
		"reasoning_content": step.reasoning,
	}
	finish := "stop"
	if step.toolID != "" {
		finish = "tool_calls"
		message["tool_calls"] = []any{map[string]any{
			"id": step.toolID, "type": "function",
			"function": map[string]any{"name": step.toolName, "arguments": step.toolArgs},
		}}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"id": "chatcmpl-1", "object": "chat.completion", "model": "deepseek-v4-pro",
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}},
		"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
	})
}

// validateDeepSeekHistory mirrors DeepSeek's thinking-mode request checks.
func validateDeepSeekHistory(messages []any) string {
	pendingToolIDs := map[string]bool{}
	afterTool := false
	for i, raw := range messages {
		m, ok := raw.(map[string]any)
		if !ok {
			return fmt.Sprintf("messages[%d] is not an object", i)
		}
		role, _ := m["role"].(string)
		content, _ := m["content"].(string)
		if strings.Contains(content, "map[") {
			return fmt.Sprintf("messages[%d] contains a Go map dump", i)
		}
		switch role {
		case "system", "user":
			afterTool = false
		case "assistant":
			tcs, _ := m["tool_calls"].([]any)
			reasoning, _ := m["reasoning_content"].(string)
			if (len(tcs) > 0 || afterTool) && reasoning == "" {
				return fmt.Sprintf("messages[%d]: missing reasoning_content in thinking mode tool-call history", i)
			}
			pendingToolIDs = map[string]bool{}
			for _, tc := range tcs {
				id, _ := tc.(map[string]any)["id"].(string)
				pendingToolIDs[id] = true
			}
			afterTool = false
		case "tool":
			id, _ := m["tool_call_id"].(string)
			if !pendingToolIDs[id] {
				return fmt.Sprintf("messages[%d]: tool message with unknown tool_call_id %q", i, id)
			}
			afterTool = true
		default:
			return fmt.Sprintf("messages[%d]: unknown role %q", i, role)
		}
	}
	return ""
}

func writeScriptedStream(w http.ResponseWriter, reasoning, toolID, toolName, toolArgs, content string) {
	w.Header().Set("Content-Type", "text/event-stream")
	flusher := w.(http.Flusher)
	send := func(chunk string) {
		fmt.Fprintf(w, "data: %s\n\n", chunk)
		flusher.Flush()
	}
	half := len(reasoning) / 2
	send(fmt.Sprintf(`{"id":"c","object":"chat.completion.chunk","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"role":"assistant","content":null,"reasoning_content":%q}}]}`, reasoning[:half]))
	send(fmt.Sprintf(`{"id":"c","object":"chat.completion.chunk","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"content":null,"reasoning_content":%q}}]}`, reasoning[half:]))
	finish := "stop"
	if toolID != "" {
		finish = "tool_calls"
		send(fmt.Sprintf(`{"id":"c","object":"chat.completion.chunk","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":%q,"type":"function","function":{"name":%q,"arguments":""}}]}}]}`, toolID, toolName))
		send(fmt.Sprintf(`{"id":"c","object":"chat.completion.chunk","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":%q}}]}}]}`, toolArgs))
	} else {
		send(fmt.Sprintf(`{"id":"c","object":"chat.completion.chunk","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"content":%q}}]}`, content))
	}
	send(fmt.Sprintf(`{"id":"c","object":"chat.completion.chunk","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{},"finish_reason":%q}]}`, finish))
	send(`{"id":"c","object":"chat.completion.chunk","model":"deepseek-v4-pro","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
	send("[DONE]")
}

func newTestProxy(t *testing.T, upstreamURL string, mutate func(*config.Config)) *httptest.Server {
	t.Helper()
	cfg := config.NewDefaultConfig()
	cfg.UpstreamBaseURL = upstreamURL
	cfg.Ngrok = false
	cfg.Verbose = false
	cfg.DisplayReasoning = true
	cfg.CollapsibleReasoning = true
	if mutate != nil {
		mutate(cfg)
	}
	rs, err := store.NewReasoningStore(context.Background(), ":memory:", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rs.Close(context.Background()) })
	srv := NewProxyServer(cfg, rs)
	srv.retryBaseDelay = 10 * time.Millisecond
	ts := httptest.NewServer(srv.httpServer.Handler)
	t.Cleanup(ts.Close)
	return ts
}

// assistantReply is what Cursor keeps from a response: visible content and
// tool calls. reasoning_content is NOT echoed back, exactly like Cursor.
type assistantReply struct {
	content   string
	toolCalls []any
}

func postChat(t *testing.T, proxyURL string, history []any, stream bool) assistantReply {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"model": "deepseek-v4-pro", "stream": stream, "messages": history,
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "read_file"}}},
	})
	req, _ := http.NewRequest(http.MethodPost, proxyURL+"/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer sk-test")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("proxy returned %d: %s", resp.StatusCode, b)
	}
	if !stream {
		var out struct {
			Choices []struct {
				Message struct {
					Content   string `json:"content"`
					ToolCalls []any  `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return assistantReply{content: out.Choices[0].Message.Content, toolCalls: out.Choices[0].Message.ToolCalls}
	}
	return readSSEReply(t, resp.Body)
}

func readSSEReply(t *testing.T, body io.Reader) assistantReply {
	t.Helper()
	var content strings.Builder
	var toolCalls []map[string]any
	sawDone := false
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			sawDone = true
			break
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content   *string `json:"content"`
					ToolCalls []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Type     string `json:"type"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			t.Fatalf("bad SSE chunk %q: %v", data, err)
		}
		for _, ch := range chunk.Choices {
			if ch.Delta.Content != nil {
				content.WriteString(*ch.Delta.Content)
			}
			for _, d := range ch.Delta.ToolCalls {
				for len(toolCalls) <= d.Index {
					toolCalls = append(toolCalls, map[string]any{"type": "function", "function": map[string]any{"name": "", "arguments": ""}})
				}
				tc := toolCalls[d.Index]
				fn := tc["function"].(map[string]any)
				if d.ID != "" {
					tc["id"] = d.ID
				}
				fn["name"] = fn["name"].(string) + d.Function.Name
				fn["arguments"] = fn["arguments"].(string) + d.Function.Arguments
			}
		}
	}
	if !sawDone {
		t.Fatalf("stream ended without [DONE]; content so far: %q", content.String())
	}
	reply := assistantReply{content: content.String()}
	for _, tc := range toolCalls {
		reply.toolCalls = append(reply.toolCalls, tc)
	}
	return reply
}

// TestAgentLoopKeepsFullHistory drives a multi-step Cursor agent turn through
// the proxy and checks that every upstream request carries the complete,
// structured history with cached reasoning_content restored — no flattening,
// no recovery, no dropped tool results.
func TestAgentLoopKeepsFullHistory(t *testing.T) {
	for _, stream := range []bool{true, false} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			fake := &fakeDeepSeek{t: t}
			upstream := httptest.NewServer(fake)
			defer upstream.Close()
			proxy := newTestProxy(t, upstream.URL, nil)

			history := []any{
				map[string]any{"role": "system", "content": "You are a coding agent."},
				map[string]any{"role": "user", "content": "Where is Foo used?"},
			}
			var final assistantReply
			for step := 0; step < len(agentScript); step++ {
				reply := postChat(t, proxy.URL, history, stream)
				if strings.Contains(reply.content, "Refreshed reasoning_content history") {
					t.Fatalf("step %d: proxy fell back to recovery: %q", step, reply.content)
				}
				// Cursor echoes visible content (including the mirrored
				// <details> thinking block) and tool calls, never reasoning_content.
				assistant := map[string]any{"role": "assistant", "content": reply.content}
				if len(reply.toolCalls) > 0 {
					assistant["tool_calls"] = reply.toolCalls
				}
				history = append(history, assistant)
				for _, tc := range reply.toolCalls {
					id := tc.(map[string]any)["id"].(string)
					history = append(history, map[string]any{"role": "tool", "tool_call_id": id, "content": "result of " + id})
				}
				final = reply
			}

			if !strings.Contains(final.content, "done: Foo is used once") {
				t.Fatalf("final answer missing, got %q", final.content)
			}
			if len(fake.requests) != len(agentScript) {
				t.Fatalf("upstream saw %d requests, want %d", len(fake.requests), len(agentScript))
			}

			last, _ := fake.requests[len(fake.requests)-1]["messages"].([]any)
			wantRoles := []string{"system", "user", "assistant", "tool", "assistant", "tool"}
			if len(last) != len(wantRoles) {
				b, _ := json.MarshalIndent(last, "", "  ")
				t.Fatalf("last upstream request has %d messages, want %d:\n%s", len(last), len(wantRoles), b)
			}
			for i, role := range wantRoles {
				m := last[i].(map[string]any)
				if m["role"] != role {
					t.Fatalf("messages[%d].role = %v, want %s", i, m["role"], role)
				}
			}
			for i, want := range map[int]string{2: agentScript[0].reasoning, 4: agentScript[1].reasoning} {
				m := last[i].(map[string]any)
				if got, _ := m["reasoning_content"].(string); got != want {
					t.Fatalf("messages[%d].reasoning_content = %q, want %q", i, got, want)
				}
				if c, _ := m["content"].(string); strings.Contains(c, "<details>") {
					t.Fatalf("messages[%d] still carries the mirrored thinking block: %q", i, c)
				}
			}
			if id := last[3].(map[string]any)["tool_call_id"]; id != "call_1" {
				t.Fatalf("messages[3].tool_call_id = %v, want call_1", id)
			}
		})
	}
}

// A long stream whose chunks keep arriving must not be cut off by
// request_timeout: the timeout bounds silence, not total duration.
func TestStreamLongerThanTimeoutCompletes(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for i := 0; i < 8; i++ {
			fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"part%d \"}}]}\n\n", i)
			flusher.Flush()
			time.Sleep(300 * time.Millisecond)
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer upstream.Close()
	proxy := newTestProxy(t, upstream.URL, func(c *config.Config) {
		// Whole seconds: the old code truncated fractional timeouts to zero.
		c.RequestTimeout = 1 // total stream ~2.4s, every gap 300ms
		c.DisplayReasoning = false
	})

	reply := postChat(t, proxy.URL, []any{map[string]any{"role": "user", "content": "hi"}}, true)
	if !strings.Contains(reply.content, "part7") {
		t.Fatalf("stream was cut off: %q", reply.content)
	}
}

// An upstream that goes silent must be abandoned after request_timeout
// instead of holding the request (and a concurrency slot) forever.
func TestStalledUpstreamIsAbandoned(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer upstream.Close()
	proxy := newTestProxy(t, upstream.URL, func(c *config.Config) {
		c.RequestTimeout = 0.3
		c.DisplayReasoning = false
	})

	body, _ := json.Marshal(map[string]any{"model": "deepseek-v4-pro", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}}})
	req, _ := http.NewRequest(http.MethodPost, proxy.URL+"/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer sk-test")
	started := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("stalled upstream held the request for %s", elapsed)
	}
	if !strings.Contains(string(b), "hello") || strings.Contains(string(b), "[DONE]") {
		t.Fatalf("unexpected body from stalled stream: %q", b)
	}
}
