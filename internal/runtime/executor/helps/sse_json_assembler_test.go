package helps

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"
)

func TestSSEJSONAssembler_SingleAndMultiLine(t *testing.T) {
	t.Run("single-line SSE with BOM and control lines", func(t *testing.T) {
		a := NewSSEJSONAssembler(4096)
		if frames := a.PushFrames([]byte(":keepalive")); len(frames) != 0 {
			t.Fatalf("expected nil for comment, got %d", len(frames))
		}
		if frames := a.PushFrames([]byte("event: message")); len(frames) != 0 {
			t.Fatalf("expected nil for event line, got %d", len(frames))
		}
		if frames := a.PushFrames([]byte("data")); len(frames) != 0 {
			t.Fatalf("expected nil for bare data line, got %d", len(frames))
		}
		bomLine := append([]byte{0xef, 0xbb, 0xbf}, []byte(`data: {"ok":true}`)...)
		frames := a.PushFrames(bomLine)
		if len(frames) != 1 || string(frames[0]) != `{"ok":true}` {
			t.Fatalf("frames = %q, want [{\"ok\":true}]", frames)
		}
		if frames := a.PushFrames([]byte("data: [DONE]")); len(frames) != 0 {
			t.Fatalf("expected nil for [DONE], got %d", len(frames))
		}
	})

	t.Run("multi-line pretty-printed SSE JSON", func(t *testing.T) {
		a := NewSSEJSONAssembler(4096)
		lines := []string{
			"data: {",
			`data:   "candidates": [`,
			`data:     {"text": "hi"}`,
			"data:   ]",
			"data: }",
		}
		var got [][]byte
		for _, line := range lines {
			got = append(got, a.PushFrames([]byte(line))...)
		}
		if len(got) != 1 {
			t.Fatalf("frame count = %d, want 1", len(got))
		}
		var parsed map[string]any
		if err := json.Unmarshal(got[0], &parsed); err != nil {
			t.Fatalf("unmarshal assembled JSON: %v (raw=%s)", err, got[0])
		}
	})

	t.Run("string split across data lines preserves spaces and avoids unescaped newline", func(t *testing.T) {
		a := NewSSEJSONAssembler(4096)
		if frames := a.PushFrames([]byte(`data: {"text":"hello `)); len(frames) != 0 {
			t.Fatalf("unexpected early frame: %q", frames)
		}
		// Two spaces after "data:": one optional SSE space + one significant space.
		frames := a.PushFrames([]byte(`data:  world"}`))
		if len(frames) != 1 {
			t.Fatalf("frame count = %d, want 1", len(frames))
		}
		var parsed struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(frames[0], &parsed); err != nil {
			t.Fatalf("unmarshal split string JSON: %v (raw=%q)", err, string(frames[0]))
		}
		if parsed.Text != "hello  world" {
			t.Fatalf("text = %q, want %q", parsed.Text, "hello  world")
		}
	})

	t.Run("non-SSE line starting with data does not corrupt pending SSE frame", func(t *testing.T) {
		a := NewSSEJSONAssembler(4096)
		if frames := a.PushFrames([]byte(`dataframe`)); len(frames) != 0 {
			t.Fatalf("expected nil for dataframe when idle, got %q", frames)
		}
		if a.HasPending() {
			t.Fatal("dataframe must not buffer pending state")
		}
		if frames := a.PushFrames([]byte(`data: {"a":`)); len(frames) != 0 {
			t.Fatalf("unexpected early frame: %q", frames)
		}
		if frames := a.PushFrames([]byte(`data_junk`)); len(frames) != 0 {
			t.Fatalf("unexpected frame on data_junk: %q", frames)
		}
		frames := a.PushFrames([]byte(`data: 1}`))
		if len(frames) != 1 || string(frames[0]) != `{"a":1}` {
			t.Fatalf("frames = %q, want [{\"a\":1}]", frames)
		}
	})

	t.Run("blank line discards incomplete event", func(t *testing.T) {
		a := NewSSEJSONAssembler(4096)
		a.PushFrames([]byte(`data: {"broken":`))
		if !a.HasPending() {
			t.Fatal("expected pending state")
		}
		a.PushFrames([]byte(""))
		if a.HasPending() {
			t.Fatal("blank line must clear pending state")
		}
		frames := a.PushFrames([]byte(`data: {"recovered":true}`))
		if len(frames) != 1 || string(frames[0]) != `{"recovered":true}` {
			t.Fatalf("frames = %q, want recovered frame", frames)
		}
	})

	t.Run("raw non-SSE multi-line JSON and Drain", func(t *testing.T) {
		a := NewSSEJSONAssembler(4096)
		a.PushFrames([]byte(`{`))
		a.PushFrames([]byte(`"k":"v"`))
		frames := a.PushFrames([]byte(`}`))
		if len(frames) != 1 {
			t.Fatalf("raw frames = %d, want 1", len(frames))
		}
		if !bytes.Equal(frames[0], []byte(`{"k":"v"}`)) {
			t.Fatalf("raw frame = %q, want {\"k\":\"v\"}", frames[0])
		}
		a.PushFrames([]byte(`data: {"unclosed": 1`))
		if drained := a.Drain(); len(drained) != 0 {
			t.Fatalf("Drain of incomplete frame = %q, want nil", drained)
		}
	})

	t.Run("maxBytes overflow resets cleanly", func(t *testing.T) {
		a := NewSSEJSONAssembler(16)
		a.PushFrames([]byte(`data: {"a":"123456`))
		a.PushFrames([]byte(`data: 78901234567890"}`))
		if a.HasPending() {
			t.Fatal("overflow must clear pending state")
		}
	})

	t.Run("linear scaling on many unclosed lines", func(t *testing.T) {
		a := NewSSEJSONAssembler(4 << 20)
		start := time.Now()
		a.PushFrames([]byte(`data: [`))
		for i := 0; i < 20000; i++ {
			if frames := a.PushFrames([]byte(`data: "x",`)); len(frames) != 0 {
				t.Fatalf("unexpected frame at line %d", i)
			}
		}
		frames := a.PushFrames([]byte(`data: "end"]`))
		elapsed := time.Since(start)
		if len(frames) != 1 {
			t.Fatalf("expected 1 frame at close, got %d", len(frames))
		}
		if elapsed > 2*time.Second {
			t.Fatalf("assembly took %v, expected linear time", elapsed)
		}
	})
}

func TestMapGoogleRPCStatusToHTTP(t *testing.T) {
	tests := []struct {
		code   int
		status string
		want   int
	}{
		{code: 429, status: "", want: 429},
		{code: 503, status: "UNAVAILABLE", want: 503},
		{code: 8, status: "", want: 429},
		{code: 7, status: "", want: 403},
		{code: 16, status: "", want: 401},
		{code: 0, status: "RESOURCE_EXHAUSTED", want: 429},
		{code: 0, status: "UNAVAILABLE", want: 503},
		{code: 0, status: "PERMISSION_DENIED", want: 403},
		{code: 0, status: "UNKNOWN_CUSTOM", want: 502},
	}
	for _, tt := range tests {
		if got := MapGoogleRPCStatusToHTTP(tt.code, tt.status); got != tt.want {
			t.Fatalf("MapGoogleRPCStatusToHTTP(%d, %q) = %d, want %d", tt.code, tt.status, got, tt.want)
		}
	}
}
