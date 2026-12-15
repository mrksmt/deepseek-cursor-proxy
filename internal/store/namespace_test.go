package store

import "testing"

// DeepSeek currently serves two distinct models: deepseek-flash
// (V4.1-Flash) and deepseek-v4-pro. Legacy deepseek-v4-flash* names are still
// accepted as aliases of Flash; reasoning must be shared with Flash but never
// with the separate Pro model.
func TestCacheNamespaceSeparatesFlashAndPro(t *testing.T) {
	flash := ComputeReasoningCacheNamespace("https://api.deepseek.com", "deepseek-flash", "enabled", "Bearer sk-test")

	legacyFlash := ComputeReasoningCacheNamespace("https://api.deepseek.com", "deepseek-v4-flash", "enabled", "Bearer sk-test")
	if legacyFlash != flash {
		t.Fatalf("legacy deepseek-v4-flash must share flash namespace: %s vs %s", legacyFlash, flash)
	}
	legacyVision := ComputeReasoningCacheNamespace("https://api.deepseek.com", "deepseek-v4-flash-vision-exp", "enabled", "Bearer sk-test")
	if legacyVision != flash {
		t.Fatalf("legacy deepseek-v4-flash-vision-exp must share flash namespace: %s vs %s", legacyVision, flash)
	}

	pro := ComputeReasoningCacheNamespace("https://api.deepseek.com", "deepseek-v4-pro", "enabled", "Bearer sk-test")
	if pro == flash {
		t.Fatalf("deepseek-v4-pro and deepseek-flash must not share a namespace: %s", pro)
	}

	differentModel := ComputeReasoningCacheNamespace("https://api.deepseek.com", "deepseek-other", "enabled", "Bearer sk-test")
	if differentModel == flash {
		t.Fatalf("unrelated model must not share namespace: %s", differentModel)
	}

	differentThinking := ComputeReasoningCacheNamespace("https://api.deepseek.com", "deepseek-flash", "disabled", "Bearer sk-test")
	if differentThinking == flash {
		t.Fatalf("different thinking mode must yield a different namespace")
	}

	differentAuth := ComputeReasoningCacheNamespace("https://api.deepseek.com", "deepseek-flash", "enabled", "Bearer sk-other")
	if differentAuth == flash {
		t.Fatalf("different authorization must yield a different namespace")
	}
}
