package transform

import "testing"

func TestCheckClientModel(t *testing.T) {
	for _, model := range []string{"", "deepseek-flash", "deepseek-v4-pro", "deepseek-v4-flash:low:nothink", "deepseek-flash:mm0:max"} {
		if err := CheckClientModel(model); err != nil {
			t.Errorf("CheckClientModel(%q) = %v, want nil", model, err)
		}
	}
	for _, model := range []string{"muse-ember-1.1", "gpt-5.6", "claude-sonnet-5-5:max", "deepseek"} {
		if err := CheckClientModel(model); err == nil {
			t.Errorf("CheckClientModel(%q) = nil, want error", model)
		}
	}
}
