package helps

import (
	"bytes"
	"testing"

	"github.com/tidwall/gjson"
)

func TestNormalizeCodexInputAudio(t *testing.T) {
	t.Run("rewrites nested input_audio data and format", func(t *testing.T) {
		body := []byte(`{"model":"gpt-5","input":[{"role":"user","content":[{"type":"input_text","text":"transcribe"},{"type":"input_audio","input_audio":{"data":"AQID","format":"mp3"}}]}]}`)
		out := NormalizeCodexInputAudio(body)
		if got := gjson.GetBytes(out, "input.0.content.1.type").String(); got != "input_audio" {
			t.Fatalf("type = %q, want input_audio", got)
		}
		if got := gjson.GetBytes(out, "input.0.content.1.audio_url").String(); got != "data:audio/mpeg;base64,AQID" {
			t.Fatalf("audio_url = %q, want data:audio/mpeg;base64,AQID", got)
		}
		if gjson.GetBytes(out, "input.0.content.1.input_audio").Exists() {
			t.Fatalf("nested input_audio should be replaced: %s", out)
		}
	})

	t.Run("rewrites flat data and preserves existing data URL prefix", func(t *testing.T) {
		body := []byte(`{"input":[{"role":"user","content":[{"type":"input_audio","data":"data:audio/ogg;base64,AAAA"},{"type":"input_audio","data":"BBBB","mime_type":"audio/opus"}]}]}`)
		out := NormalizeCodexInputAudio(body)
		if got := gjson.GetBytes(out, "input.0.content.0.audio_url").String(); got != "data:audio/ogg;base64,AAAA" {
			t.Fatalf("first audio_url = %q", got)
		}
		if got := gjson.GetBytes(out, "input.0.content.1.audio_url").String(); got != "data:audio/opus;base64,BBBB" {
			t.Fatalf("second audio_url = %q", got)
		}
	})

	t.Run("leaves existing audio_url and non-audio payloads untouched", func(t *testing.T) {
		existing := []byte(`{"input":[{"role":"user","content":[{"type":"input_audio","audio_url":"data:audio/wav;base64,XYZ"}]}]}`)
		if got := NormalizeCodexInputAudio(existing); !bytes.Equal(got, existing) {
			t.Fatalf("expected untouched slice for existing audio_url")
		}
		noAudio := []byte(`{"input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
		if got := NormalizeCodexInputAudio(noAudio); !bytes.Equal(got, noAudio) {
			t.Fatalf("expected untouched slice without input_audio")
		}
	})

	t.Run("maps known audio format aliases", func(t *testing.T) {
		cases := map[string]string{
			"":          "audio/wav",
			"wav":       "audio/wav",
			"mp3":       "audio/mpeg",
			"ogg":       "audio/ogg",
			"flac":      "audio/flac",
			"aac":       "audio/aac",
			"webm":      "audio/webm",
			"m4a":       "audio/mp4",
			"pcm16":     "audio/pcm",
			"g711_ulaw": "audio/basic",
			"opus":      "audio/opus",
		}
		for format, wantMIME := range cases {
			if got := codexInputAudioMIMEType(format); got != wantMIME {
				t.Fatalf("codexInputAudioMIMEType(%q) = %q, want %q", format, got, wantMIME)
			}
		}
	})
}

func TestContainsChatVideoURLPart(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		want    bool
	}{
		{
			name:    "user message with video_url",
			payload: `{"messages":[{"role":"user","content":[{"type":"text","text":"watch"},{"type":"video_url","video_url":{"url":"https://example.com/v.mp4"}}]}]}`,
			want:    true,
		},
		{
			name:    "assistant message with video_url ignored",
			payload: `{"messages":[{"role":"assistant","content":[{"type":"video_url","video_url":{"url":"https://example.com/v.mp4"}}]}]}`,
			want:    false,
		},
		{
			name:    "user message with image_url only",
			payload: `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/i.png"}}]}]}`,
			want:    false,
		},
		{
			name:    "empty payload",
			payload: "",
			want:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ContainsChatVideoURLPart([]byte(tt.payload)); got != tt.want {
				t.Fatalf("ContainsChatVideoURLPart() = %v, want %v", got, tt.want)
			}
		})
	}
}
