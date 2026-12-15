package config

import "testing"

func TestValidateReasoningEffort(t *testing.T) {
	// Every value the DeepSeek API accepts (canonical levels plus compatibility
	// aliases) must pass validation; aliases are normalized before upstream.
	for _, effort := range []string{"none", "minimal", "low", "medium", "high", "xhigh", "ultra", "max", "LOW", " Medium "} {
		cfg := NewDefaultConfig()
		cfg.ReasoningEffort = effort
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate(%q) returned %v, want nil", effort, err)
		}
	}

	for _, effort := range []string{"", "banana", "mid"} {
		cfg := NewDefaultConfig()
		cfg.ReasoningEffort = effort
		if err := cfg.Validate(); err == nil {
			t.Fatalf("Validate(%q) returned nil, want error (unknown level must not be guessed)", effort)
		}
	}
}

func TestDefaultReasoningEffortIsLow(t *testing.T) {
	if got := NewDefaultConfig().ReasoningEffort; got != "low" {
		t.Fatalf("default reasoning_effort = %q, want low", got)
	}
}
