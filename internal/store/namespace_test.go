package store

import "testing"

// The DeepSeek V4 model family must share one cache namespace so renaming a
// model (deepseek-v4-pro -> deepseek-flash) does not orphan cached reasoning
// and trigger missing reasoning_content errors on existing threads.
func TestCacheNamespaceCollapsesModelFamily(t *testing.T) {
	legacy := ComputeReasoningCacheNamespace("https://api.deepseek.com", "deepseek-v4-pro", "enabled", "Bearer sk-test")
	flash := ComputeReasoningCacheNamespace("https://api.deepseek.com", "deepseek-flash", "enabled", "Bearer sk-test")
	if legacy != flash {
		t.Fatalf("deepseek-v4-pro and deepseek-flash namespaces differ: %s vs %s", legacy, flash)
	}

	differentModel := ComputeReasoningCacheNamespace("https://api.deepseek.com", "deepseek-other", "enabled", "Bearer sk-test")
	if differentModel == flash {
		t.Fatalf("unrelated model must not share namespace: %s", differentModel)
	}

	differentThinking := ComputeReasoningCacheNamespace("https://api.deepseek.com", "deepseek-flash", "disabled", "Bearer sk-test")
	if differentThinking == flash {
		t.Fatalf("different thinking mode must yield a different namespace")
	}
}
