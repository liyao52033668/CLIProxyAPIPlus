package helps

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// NormalizeCodexInputAudio rewrites inline input_audio content parts on raw
// Codex Responses JSON into the sibling audio_url data URL shape accepted by
// the ChatGPT Codex backend. It returns body untouched when no rewrite applies.
func NormalizeCodexInputAudio(body []byte) []byte {
	if len(body) == 0 || !bytes.Contains(body, []byte(`"input_audio"`)) {
		return body
	}
	input := gjson.GetBytes(body, "input")
	if !input.Exists() || !input.IsArray() {
		return body
	}
	out := body
	changed := false
	input.ForEach(func(itemIdx, item gjson.Result) bool {
		content := item.Get("content")
		if !content.Exists() || !content.IsArray() {
			return true
		}
		content.ForEach(func(partIdx, part gjson.Result) bool {
			if !part.IsObject() || part.Get("type").String() != "input_audio" {
				return true
			}
			if existingURL := part.Get("audio_url"); existingURL.Type == gjson.String && strings.TrimSpace(existingURL.String()) != "" {
				return true
			}
			audioData := strings.TrimSpace(part.Get("input_audio.data").String())
			if audioData == "" {
				audioData = strings.TrimSpace(part.Get("data").String())
			}
			if audioData == "" {
				return true
			}
			audioFormat := firstNonEmptyTrimmed(
				part.Get("input_audio.format").String(),
				part.Get("input_audio.mime_type").String(),
				part.Get("format").String(),
				part.Get("mime_type").String(),
			)
			audioURL := audioData
			if len(audioData) < len("data:") || !strings.EqualFold(audioData[:len("data:")], "data:") {
				audioURL = "data:" + codexInputAudioMIMEType(audioFormat) + ";base64," + audioData
			}
			partJSON := []byte(`{"type":"input_audio","audio_url":""}`)
			partJSON, _ = sjson.SetBytes(partJSON, "audio_url", audioURL)
			path := fmt.Sprintf("input.%d.content.%d", itemIdx.Int(), partIdx.Int())
			if updated, errSet := sjson.SetRawBytes(out, path, partJSON); errSet == nil {
				out = updated
				changed = true
			}
			return true
		})
		return true
	})
	if !changed {
		return body
	}
	return out
}

func firstNonEmptyTrimmed(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func codexInputAudioMIMEType(audioFormat string) string {
	normalized := strings.ToLower(strings.TrimSpace(audioFormat))
	if strings.Contains(normalized, "/") {
		return normalized
	}
	switch normalized {
	case "", "wav":
		return "audio/wav"
	case "mp3", "mpeg":
		return "audio/mpeg"
	case "ogg":
		return "audio/ogg"
	case "flac":
		return "audio/flac"
	case "aac":
		return "audio/aac"
	case "webm":
		return "audio/webm"
	case "m4a", "mp4":
		return "audio/mp4"
	case "pcm16", "pcm":
		return "audio/pcm"
	case "g711_ulaw", "g711_alaw":
		return "audio/basic"
	default:
		return "audio/" + normalized
	}
}

// ContainsChatVideoURLPart reports whether an OpenAI Chat Completions request
// payload carries a user video_url content part that Responses/Codex cannot
// represent.
func ContainsChatVideoURLPart(payload []byte) bool {
	if len(payload) == 0 || !bytes.Contains(payload, []byte(`"video_url"`)) {
		return false
	}
	messages := gjson.GetBytes(payload, "messages")
	if !messages.Exists() || !messages.IsArray() {
		return false
	}
	found := false
	messages.ForEach(func(_, message gjson.Result) bool {
		if !strings.EqualFold(strings.TrimSpace(message.Get("role").String()), "user") {
			return true
		}
		content := message.Get("content")
		if !content.Exists() || !content.IsArray() {
			return true
		}
		content.ForEach(func(_, part gjson.Result) bool {
			if strings.EqualFold(strings.TrimSpace(part.Get("type").String()), "video_url") {
				found = true
				return false
			}
			return true
		})
		return !found
	})
	return found
}
