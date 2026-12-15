package helps

import (
	"testing"
)

func TestCodexModelSkipsAutoImageGeneration(t *testing.T) {
	tests := []struct {
		model string
		want  bool
	}{
		{model: "muse-ember-1.1-free", want: true},
		{model: "muse-spark-1.2", want: true},
		{model: "meta/muse-spark-1.2", want: true},
		{model: "muse-spark-1.2(high)", want: true},
		{model: "gpt-5-codex", want: false},
		{model: "gpt-5.4(medium)", want: false},
		{model: "o3", want: false},
		{model: "", want: false},
		{model: "   ", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			if got := CodexModelSkipsAutoImageGeneration(tt.model); got != tt.want {
				t.Fatalf("CodexModelSkipsAutoImageGeneration(%q) = %v, want %v", tt.model, got, tt.want)
			}
		})
	}
}
