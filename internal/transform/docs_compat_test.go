package transform

import (
	"testing"

	"github.com/mrksmt/deepseek-cursor-proxy/internal/config"
)

func TestNormalizeReasoningEffortMapsOfficialAliases(t *testing.T) {
	tests := map[string]string{
		"minimal":  "low",
		"low":      "low",
		"medium":   "high",
		"high":     "high",
		"xhigh":    "high",
		"max":      "max",
		"ultra":    "max",
		"none":     "none",
		"LOW":      "low",
		" Medium ": "high",
		"banana":   "low", // fallback to proxy default
	}
	for in, want := range tests {
		if got := NormalizeReasoningEffort(in); got != want {
			t.Errorf("NormalizeReasoningEffort(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUpstreamEffortIsCanonical(t *testing.T) {
	cfg := config.NewDefaultConfig()
	payload := func(model string) map[string]any {
		return map[string]any{
			"model":    model,
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		}
	}

	if got := PrepareUpstreamRequest(t.Context(), payload("deepseek-flash"), cfg, nil, "Bearer test").Payload["reasoning_effort"]; got != "low" {
		t.Fatalf("default upstream reasoning_effort = %v, want low", got)
	}

	cases := map[string]string{
		"deepseek-flash:minimal": "low",
		"deepseek-flash:medium":  "high",
		"deepseek-flash:xhigh":   "high",
		"deepseek-flash:ultra":   "max",
		"deepseek-flash:max":     "max",
		"deepseek-flash:high":    "high",
	}
	for model, want := range cases {
		got := PrepareUpstreamRequest(t.Context(), payload(model), cfg, nil, "Bearer test").Payload["reasoning_effort"]
		if got != want {
			t.Errorf("%s: upstream reasoning_effort = %v, want %q", model, got, want)
		}
	}
}

func TestNoneEffortDisablesThinkingAndDropsEffortField(t *testing.T) {
	cfg := config.NewDefaultConfig()
	payload := map[string]any{
		"model":            "deepseek-flash:none",
		"reasoning_effort": "max", // stale client value must not survive
		"messages":         []any{map[string]any{"role": "user", "content": "hi"}},
	}
	prepared := PrepareUpstreamRequest(t.Context(), payload, cfg, nil, "Bearer test")
	if prepared.UpstreamThinking != "disabled" {
		t.Fatalf("UpstreamThinking = %q, want disabled", prepared.UpstreamThinking)
	}
	if _, ok := prepared.Payload["reasoning_effort"]; ok {
		t.Fatalf("reasoning_effort must be omitted when thinking is disabled, got %v", prepared.Payload["reasoning_effort"])
	}
	thinking, _ := prepared.Payload["thinking"].(map[string]any)
	if thinking["type"] != "disabled" {
		t.Fatalf("thinking = %v, want disabled", thinking)
	}

	cfgNoThink := config.NewDefaultConfig()
	cfgNoThink.Thinking = "disabled"
	payload2 := map[string]any{
		"model":            "deepseek-flash",
		"reasoning_effort": "max",
		"messages":         []any{map[string]any{"role": "user", "content": "hi"}},
	}
	prepared2 := PrepareUpstreamRequest(t.Context(), payload2, cfgNoThink, nil, "Bearer test")
	if _, ok := prepared2.Payload["reasoning_effort"]; ok {
		t.Fatalf("reasoning_effort must be omitted when thinking is configured disabled")
	}
}

func TestPlainAssistantReasoningRestoredWhenToolsPresent(t *testing.T) {
	cfg := config.NewDefaultConfig()
	payload := map[string]any{
		"model": "deepseek-flash",
		"tools": []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":       "read_file",
				"parameters": map[string]any{"type": "object"},
			},
		}},
		"messages": []any{
			map[string]any{"role": "system", "content": "agent"},
			map[string]any{"role": "user", "content": "q1"},
			map[string]any{"role": "assistant", "content": "plain answer without tool calls"},
			map[string]any{"role": "user", "content": "q2"},
		},
	}
	prepared := PrepareUpstreamRequest(t.Context(), payload, cfg, nil, "Bearer test")
	if prepared.MissingReasoningMessages != 0 {
		t.Fatalf("MissingReasoningMessages = %d, want 0", prepared.MissingReasoningMessages)
	}
	msgs := prepared.Payload["messages"].([]any)
	assistant := msgs[2].(map[string]any)
	if got, _ := assistant["reasoning_content"].(string); got != RecoveryPlaceholderReasoning {
		t.Fatalf("assistant reasoning_content = %q, want placeholder", got)
	}
}

func TestPlainAssistantReasoningUsesEmbeddedBlockWhenToolsPresent(t *testing.T) {
	cfg := config.NewDefaultConfig()
	payload := map[string]any{
		"model": "deepseek-flash",
		"tools": []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":       "read_file",
				"parameters": map[string]any{"type": "object"},
			},
		}},
		"messages": []any{
			map[string]any{"role": "system", "content": "agent"},
			map[string]any{"role": "user", "content": "q1"},
			map[string]any{"role": "assistant", "content": "<details>\n<summary>Thinking</summary>\nplain thought\n</details>\n\nplain answer"},
			map[string]any{"role": "user", "content": "q2"},
		},
	}
	prepared := PrepareUpstreamRequest(t.Context(), payload, cfg, nil, "Bearer test")
	if prepared.RecoveryNotice != "" {
		t.Fatalf("exact embedded reasoning should not show a notice, got %q", prepared.RecoveryNotice)
	}
	msgs := prepared.Payload["messages"].([]any)
	assistant := msgs[2].(map[string]any)
	if got, _ := assistant["reasoning_content"].(string); got != "plain thought" {
		t.Fatalf("assistant reasoning_content = %q, want embedded thought", got)
	}
	if got, _ := assistant["content"].(string); got != "plain answer" {
		t.Fatalf("assistant content = %q, want stripped text", got)
	}
}

func TestPlainAssistantWithoutToolsDoesNotRequireReasoning(t *testing.T) {
	cfg := config.NewDefaultConfig()
	cfg.MissingReasoningStrategy = "reject"
	payload := map[string]any{
		"model": "deepseek-flash",
		"messages": []any{
			map[string]any{"role": "system", "content": "agent"},
			map[string]any{"role": "user", "content": "q1"},
			map[string]any{"role": "assistant", "content": "plain answer"},
			map[string]any{"role": "user", "content": "q2"},
		},
	}
	prepared := PrepareUpstreamRequest(t.Context(), payload, cfg, nil, "Bearer test")
	if prepared.MissingReasoningMessages != 0 {
		t.Fatalf("MissingReasoningMessages = %d, want 0 without tools", prepared.MissingReasoningMessages)
	}
}

func TestEmbeddedReasoningExtractsUnclosedBlock(t *testing.T) {
	cfg := config.NewDefaultConfig()
	payload := map[string]any{
		"model":    "deepseek-flash",
		"messages": recoveryHistory("<details>\n<summary>Thinking</summary>\n\npartial thought without closing tag"),
	}
	prepared := PrepareUpstreamRequest(t.Context(), payload, cfg, nil, "Bearer test")
	msgs := prepared.Payload["messages"].([]any)
	assistant := msgs[2].(map[string]any)
	if got, _ := assistant["reasoning_content"].(string); got != "partial thought without closing tag" {
		t.Fatalf("assistant reasoning_content = %q, want extracted unclosed reasoning", got)
	}
}
