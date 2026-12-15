package store

import "testing"

// The DeepSeek V4 model family must share one cache namespace so renaming a
// model (deepseek-v4-pro -> deepseek-flash) does not orphan cached reasoning
// and trigger missing reasoning_content errors on existing threads.
func TestCacheNamespaceCollapsesModelFamily(t *testing.T) {
	legacy := ComputeReasoningCacheNamespace("https://api.deepseek.com", "deepseek-v4-pro", "enabled", "max", "Bearer sk-test")
	flash := ComputeReasoningCacheNamespace("https://api.deepseek.com", "deepseek-flash", "enabled", "max", "Bearer sk-test")
	if legacy != flash {
		t.Fatalf("deepseek-v4-pro and deepseek-flash namespaces differ: %s vs %s", legacy, flash)
	}

	differentModel := ComputeReasoningCacheNamespace("https://api.deepseek.com", "deepseek-other", "enabled", "max", "Bearer sk-test")
	if differentModel == flash {
		t.Fatalf("unrelated model must not share namespace: %s", differentModel)
	}

	differentEffort := ComputeReasoningCacheNamespace("https://api.deepseek.com", "deepseek-flash", "enabled", "low", "Bearer sk-test")
	if differentEffort == flash {
		t.Fatalf("different reasoning_effort must yield a different namespace")
	}
}
