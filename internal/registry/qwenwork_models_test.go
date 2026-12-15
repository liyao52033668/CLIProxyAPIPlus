package registry

import "testing"

func TestCleanQwenworkModelNameCaseInsensitive(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: "qwenwork/flash", want: "flash"},
		{in: "QwenWork/flash", want: "flash"},
		{in: "QWENWORK/glm-5.4", want: "glm-5.4"},
		{in: "qwenwork/flash(high)", want: "flash(high)"},
		{in: "flash", want: "flash"},
		{in: "qwenwork/", want: "qwenwork/"},
	}
	for _, tc := range cases {
		if got := CleanQwenworkModelName(tc.in); got != tc.want {
			t.Errorf("CleanQwenworkModelName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if !IsKnownQwenworkModel("QwenWork/flash") || !IsKnownQwenworkModel("flash") {
		t.Fatal("IsKnownQwenworkModel failed for known model")
	}
	if IsKnownQwenworkModel("unknown-model") {
		t.Fatal("IsKnownQwenworkModel returned true for unknown model")
	}
}
