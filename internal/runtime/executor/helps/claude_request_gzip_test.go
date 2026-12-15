package helps

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

func TestIsAnthropicUpstreamURL(t *testing.T) {
	tests := []struct {
		name   string
		rawURL string
		want   bool
	}{
		{name: "exact https host", rawURL: "https://api.anthropic.com/v1/messages", want: true},
		{name: "https host uppercase", rawURL: "HTTPS://API.ANTHROPIC.COM/v1/messages", want: true},
		{name: "https subdomain", rawURL: "https://us.api.anthropic.com/v1/messages", want: true},
		{name: "https with port", rawURL: "https://api.anthropic.com:443/v1/messages", want: true},
		{name: "http rejected", rawURL: "http://api.anthropic.com/v1/messages", want: false},
		{name: "suffix spoofing rejected", rawURL: "https://evil-api.anthropic.com/v1/messages", want: false},
		{name: "other domain rejected", rawURL: "https://api.anthropic.com.evil.example/v1/messages", want: false},
		{name: "localhost rejected", rawURL: "https://127.0.0.1:8080/v1/messages", want: false},
		{name: "empty rejected", rawURL: "", want: false},
		{name: "malformed rejected", rawURL: "://bad-url", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsAnthropicUpstreamURL(tt.rawURL); got != tt.want {
				t.Fatalf("IsAnthropicUpstreamURL(%q) = %v, want %v", tt.rawURL, got, tt.want)
			}
		})
	}
}

func TestCompressClaudeRequest(t *testing.T) {
	largeBody := []byte(strings.Repeat(`{"role":"user","content":"hello world"}`, 250))
	if len(largeBody) < claudeGzipMinBytes {
		t.Fatalf("test body len = %d, want >= %d", len(largeBody), claudeGzipMinBytes)
	}

	enabledCfg := &config.Config{}
	enabledCfg.Claude.UpstreamRequestCompression = true

	t.Run("disabled config returns nil", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(largeBody))
		if got := CompressClaudeRequest(req, largeBody, &config.Config{}); got != nil {
			t.Fatalf("expected nil when disabled, got %+v", got)
		}
	})

	t.Run("non-anthropic URL returns nil", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, "https://proxy.example.com/v1/messages", bytes.NewReader(largeBody))
		if got := CompressClaudeRequest(req, largeBody, enabledCfg); got != nil {
			t.Fatalf("expected nil for non-anthropic host, got %+v", got)
		}
	})

	t.Run("http scheme returns nil", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, "http://api.anthropic.com/v1/messages", bytes.NewReader(largeBody))
		if got := CompressClaudeRequest(req, largeBody, enabledCfg); got != nil {
			t.Fatalf("expected nil for non-https scheme, got %+v", got)
		}
	})

	t.Run("small body returns nil", func(t *testing.T) {
		small := []byte(`{"messages":[]}`)
		req, _ := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(small))
		if got := CompressClaudeRequest(req, small, enabledCfg); got != nil {
			t.Fatalf("expected nil for small body, got %+v", got)
		}
	})

	t.Run("existing Content-Encoding returns nil", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(largeBody))
		req.Header.Set("Content-Encoding", "br")
		if got := CompressClaudeRequest(req, largeBody, enabledCfg); got != nil {
			t.Fatalf("expected nil when Content-Encoding already set")
		}
	})

	t.Run("eligible request compresses and clears Content-Length header", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(largeBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Content-Length", "999999")

		compressed := CompressClaudeRequest(req, largeBody, enabledCfg)
		if compressed == nil {
			t.Fatal("expected compressed request, got nil")
		}
		if got := compressed.Header.Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", got)
		}
		if got := compressed.Header.Get("Content-Length"); got != "" {
			t.Fatalf("Content-Length header = %q, want empty", got)
		}
		if compressed.ContentLength <= 0 || compressed.ContentLength >= int64(len(largeBody)) {
			t.Fatalf("ContentLength = %d, want in (0, %d)", compressed.ContentLength, len(largeBody))
		}
		rawCompressed, errRead := io.ReadAll(compressed.Body)
		if errRead != nil {
			t.Fatalf("read compressed body: %v", errRead)
		}
		if int64(len(rawCompressed)) != compressed.ContentLength {
			t.Fatalf("compressed bytes len = %d, ContentLength = %d", len(rawCompressed), compressed.ContentLength)
		}
		gz, errGZ := gzip.NewReader(bytes.NewReader(rawCompressed))
		if errGZ != nil {
			t.Fatalf("gzip.NewReader: %v", errGZ)
		}
		defer func() { _ = gz.Close() }()
		decompressed, errDecomp := io.ReadAll(gz)
		if errDecomp != nil {
			t.Fatalf("decompress: %v", errDecomp)
		}
		if !bytes.Equal(decompressed, largeBody) {
			t.Fatalf("decompressed payload mismatch")
		}
		replayBody, errGet := compressed.GetBody()
		if errGet != nil {
			t.Fatalf("GetBody: %v", errGet)
		}
		replayed, errReplay := io.ReadAll(replayBody)
		if errReplay != nil || !bytes.Equal(replayed, rawCompressed) {
			t.Fatalf("GetBody replay mismatch: err=%v", errReplay)
		}
	})
}

func TestClaudeRejectedRequestEncodingBody(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{name: "415 always rejected", status: http.StatusUnsupportedMediaType, body: "", want: true},
		{name: "400 unsupported content-encoding", status: http.StatusBadRequest, body: `{"error":{"message":"Unsupported Content-Encoding: gzip"}}`, want: true},
		{name: "400 request_body_encoding_unsupported", status: http.StatusBadRequest, body: `{"error":{"type":"request_body_encoding_unsupported"}}`, want: true},
		{name: "400 failed to decompress", status: http.StatusBadRequest, body: `failed to decompress request body`, want: true},
		{name: "400 ordinary invalid request", status: http.StatusBadRequest, body: `{"error":{"type":"invalid_request_error","message":"max_tokens is required"}}`, want: false},
		{name: "429 ignored", status: http.StatusTooManyRequests, body: `unsupported content-encoding`, want: false},
		{name: "200 ignored", status: http.StatusOK, body: `unsupported content-encoding`, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: tt.status}
			if got := ClaudeRejectedRequestEncodingBody(resp, []byte(tt.body)); got != tt.want {
				t.Fatalf("ClaudeRejectedRequestEncodingBody() = %v, want %v", got, tt.want)
			}
		})
	}
	if ClaudeRejectedRequestEncodingBody(nil, []byte("unsupported content-encoding")) {
		t.Fatal("nil response must return false")
	}
}

type failingReader struct {
	prefix []byte
	err    error
	sent   bool
}

func (f *failingReader) Read(p []byte) (int, error) {
	if !f.sent && len(f.prefix) > 0 {
		f.sent = true
		n := copy(p, f.prefix)
		return n, nil
	}
	return 0, f.err
}

func (f *failingReader) Close() error { return nil }

func TestClaudeRejectedRequestEncoding_PreservesReadErrorAndLargeBodyTail(t *testing.T) {
	t.Run("propagates read error on replay", func(t *testing.T) {
		wantErr := errors.New("connection reset")
		resp := &http.Response{
			StatusCode: http.StatusBadRequest,
			Body:       &failingReader{prefix: []byte("partial"), err: wantErr},
		}
		if ClaudeRejectedRequestEncoding(resp) {
			t.Fatal("expected false on read error")
		}
		data, errRead := io.ReadAll(resp.Body)
		if !errors.Is(errRead, wantErr) {
			t.Fatalf("replayed ReadAll error = %v, want %v", errRead, wantErr)
		}
		if string(data) != "partial" {
			t.Fatalf("replayed prefix = %q, want partial", string(data))
		}
	})

	t.Run("caps inspection and preserves unread tail", func(t *testing.T) {
		payload := strings.Repeat("x", claudeEncodingRejectionMaxBytes+128)
		resp := &http.Response{
			StatusCode: http.StatusBadRequest,
			Body:       io.NopCloser(strings.NewReader(payload)),
		}
		if ClaudeRejectedRequestEncoding(resp) {
			t.Fatal("expected false for unrelated large 400 body")
		}
		replayed, errRead := io.ReadAll(resp.Body)
		if errRead != nil {
			t.Fatalf("read replayed body: %v", errRead)
		}
		if len(replayed) != len(payload) {
			t.Fatalf("replayed length = %d, want %d", len(replayed), len(payload))
		}
	})
}
