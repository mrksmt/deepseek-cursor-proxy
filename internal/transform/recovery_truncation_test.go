package transform

import (
	"testing"

	"github.com/mrksmt/deepseek-cursor-proxy/internal/config"
	"github.com/mrksmt/deepseek-cursor-proxy/internal/models"
)

func rawToolCall(id string) map[string]any {
	return map[string]any{
		"id":   id,
		"type": "function",
		"function": map[string]any{
			"name":      "read_file",
			"arguments": `{"path":"a.go"}`,
		},
	}
}

func recoveryHistory(assistantContent string) []any {
	assistant := map[string]any{
		"role":       "assistant",
		"content":    assistantContent,
		"tool_calls": []any{rawToolCall("call_1")},
	}
	return []any{
		map[string]any{"role": "system", "content": "agent"},
		map[string]any{"role": "user", "content": "read the file"},
		assistant,
		map[string]any{"role": "tool", "tool_call_id": "call_1", "content": "package main"},
	}
}

func TestRecoverModePlaceholderOnCacheMiss(t *testing.T) {
	cfg := config.NewDefaultConfig()
	cfg.Thinking = "enabled"
	cfg.MissingReasoningStrategy = "recover"

	payload := map[string]any{
		"model":    "deepseek-v4-pro",
		"messages": recoveryHistory(""),
	}
	prepared := PrepareUpstreamRequest(t.Context(), payload, cfg, nil, "Bearer test")

	if prepared.MissingReasoningMessages != 0 {
		t.Fatalf("MissingReasoningMessages = %d, want 0 (recover mode must not leave missing reasoning)", prepared.MissingReasoningMessages)
	}
	if prepared.RecoveredReasoningMessages != 1 {
		t.Fatalf("RecoveredReasoningMessages = %d, want 1", prepared.RecoveredReasoningMessages)
	}
	if prepared.RecoveryNotice == "" {
		t.Fatalf("expected a recovery notice when only a placeholder could be used")
	}

	msgs, _ := prepared.Payload["messages"].([]any)
	assistant, ok := msgs[2].(map[string]any)
	if !ok {
		t.Fatalf("messages[2] is %T, want object", msgs[2])
	}
	if got, _ := assistant["reasoning_content"].(string); got != RecoveryPlaceholderReasoning {
		t.Fatalf("reasoning_content = %q, want placeholder", got)
	}
	if !hasRecoveryStrategy(prepared, "placeholder_reasoning") {
		t.Fatalf("RecoverySteps = %+v, want placeholder_reasoning", prepared.RecoverySteps)
	}
}

func TestRecoverModeUsesEmbeddedThinkingBlockOnCacheMiss(t *testing.T) {
	cfg := config.NewDefaultConfig()
	cfg.Thinking = "enabled"
	cfg.MissingReasoningStrategy = "recover"

	content := "<details>\n<summary>Thinking</summary>\n\nR1: read a.go first\n</details>\n\nvisible answer"
	payload := map[string]any{
		"model":    "deepseek-v4-pro",
		"messages": recoveryHistory(content),
	}
	prepared := PrepareUpstreamRequest(t.Context(), payload, cfg, nil, "Bearer test")

	if prepared.RecoveredReasoningMessages != 1 {
		t.Fatalf("RecoveredReasoningMessages = %d, want 1", prepared.RecoveredReasoningMessages)
	}
	if prepared.RecoveryNotice != "" {
		t.Fatalf("inline mirrored reasoning is exact; recovery notice should stay empty, got %q", prepared.RecoveryNotice)
	}

	msgs, _ := prepared.Payload["messages"].([]any)
	assistant, _ := msgs[2].(map[string]any)
	if got, _ := assistant["reasoning_content"].(string); got != "R1: read a.go first" {
		t.Fatalf("reasoning_content = %q, want extracted reasoning", got)
	}
	if got, _ := assistant["content"].(string); got != "visible answer" {
		t.Fatalf("content = %q, want thinking block stripped", got)
	}
	if !hasRecoveryStrategy(prepared, "embedded_reasoning") {
		t.Fatalf("RecoverySteps = %+v, want embedded_reasoning", prepared.RecoverySteps)
	}
}

func TestRejectModeStillReportsMissingReasoning(t *testing.T) {
	cfg := config.NewDefaultConfig()
	cfg.Thinking = "enabled"
	cfg.MissingReasoningStrategy = "reject"

	payload := map[string]any{
		"model":    "deepseek-v4-pro",
		"messages": recoveryHistory(""),
	}
	prepared := PrepareUpstreamRequest(t.Context(), payload, cfg, nil, "Bearer test")

	if prepared.MissingReasoningMessages != 1 {
		t.Fatalf("MissingReasoningMessages = %d, want 1 in reject mode", prepared.MissingReasoningMessages)
	}
	if prepared.RecoveredReasoningMessages != 0 {
		t.Fatalf("RecoveredReasoningMessages = %d, want 0 in reject mode", prepared.RecoveredReasoningMessages)
	}
	msgs, _ := prepared.Payload["messages"].([]any)
	assistant, _ := msgs[2].(map[string]any)
	if got, _ := assistant["reasoning_content"].(string); got != "" {
		t.Fatalf("reasoning_content = %q, want empty in reject mode", got)
	}
}

func TestThinkingModeTruncatesHistory(t *testing.T) {
	cfg := config.NewDefaultConfig()
	cfg.Thinking = "enabled"
	cfg.MissingReasoningStrategy = "recover"
	cfg.MaxMessages = 4

	payload := map[string]any{
		"model": "deepseek-v4-pro",
		"messages": []any{
			map[string]any{"role": "system", "content": "agent"},
			map[string]any{"role": "user", "content": "u1"},
			map[string]any{"role": "assistant", "content": "a1"},
			map[string]any{"role": "user", "content": "u2"},
			map[string]any{"role": "assistant", "content": "a2"},
			map[string]any{"role": "user", "content": "u3"},
		},
	}
	prepared := PrepareUpstreamRequest(t.Context(), payload, cfg, nil, "Bearer test")

	if prepared.TruncationSkipped {
		t.Fatalf("truncation must not be skipped in thinking+recover mode")
	}
	if prepared.TruncatedMessages != 2 {
		t.Fatalf("TruncatedMessages = %d, want 2", prepared.TruncatedMessages)
	}
	msgs, _ := prepared.Payload["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("upstream messages = %d, want 4", len(msgs))
	}
	firstKept := msgs[1].(map[string]any)
	if firstKept["content"] != "u2" {
		t.Fatalf("first kept message content = %v, want u2 (round boundary cut)", firstKept["content"])
	}
}

func TestMM0DisablesConfiguredTruncation(t *testing.T) {
	cfg := config.NewDefaultConfig()
	cfg.MaxMessages = 4

	history := []any{
		map[string]any{"role": "system", "content": "agent"},
		map[string]any{"role": "user", "content": "u1"},
		map[string]any{"role": "assistant", "content": "a1"},
		map[string]any{"role": "user", "content": "u2"},
		map[string]any{"role": "assistant", "content": "a2"},
		map[string]any{"role": "user", "content": "u3"},
	}

	withMM0 := PrepareUpstreamRequest(t.Context(), map[string]any{
		"model":    "deepseek-flash:mm0",
		"messages": history,
	}, cfg, nil, "Bearer test")
	if withMM0.TruncatedMessages != 0 {
		t.Fatalf("mm0 TruncatedMessages = %d, want 0 (cap disabled)", withMM0.TruncatedMessages)
	}
	if msgs, _ := withMM0.Payload["messages"].([]any); len(msgs) != len(history) {
		t.Fatalf("mm0 messages = %d, want %d", len(msgs), len(history))
	}

	withMM2 := PrepareUpstreamRequest(t.Context(), map[string]any{
		"model":    "deepseek-flash:mm2",
		"messages": history,
	}, cfg, nil, "Bearer test")
	if withMM2.TruncatedMessages == 0 {
		t.Fatalf("mm2 should override max_messages=4 and truncate")
	}
	if msgs, _ := withMM2.Payload["messages"].([]any); len(msgs) != 2 {
		t.Fatalf("mm2 messages = %d, want 2", len(msgs))
	}
}

func hasRecoveryStrategy(prepared *models.PreparedRequest, strategy string) bool {
	for _, step := range prepared.RecoverySteps {
		if step.Strategy == strategy {
			return true
		}
	}
	return false
}
