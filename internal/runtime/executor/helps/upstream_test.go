package helps

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

func TestDoJSON_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("method = %s", r.Method)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test" {
			t.Fatalf("Authorization = %q", got)
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) != `{"ok":true}` {
			t.Fatalf("body = %s", body)
		}
		w.Header().Set("X-Test", "1")
		_, _ = w.Write([]byte(`{"usage":{"prompt_tokens":1}}`))
	}))
	t.Cleanup(srv.Close)

	headers := make(http.Header)
	headers.Set("Authorization", "Bearer test")
	headers.Set("Content-Type", "application/json")

	status, body, respHeaders, err := DoJSON(context.Background(), nil, UpstreamRequest{
		Provider: "test",
		Method:   http.MethodPost,
		URL:      srv.URL,
		Headers:  headers,
		Body:     []byte(`{"ok":true}`),
		Client:   srv.Client(),
	})
	if err != nil {
		t.Fatalf("DoJSON: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if !strings.Contains(string(body), "prompt_tokens") {
		t.Fatalf("body = %s", body)
	}
	if respHeaders.Get("X-Test") != "1" {
		t.Fatalf("headers missing X-Test")
	}
}

func TestDoJSON_Non2xxReturnsUpstreamStatusError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusBadGateway)
	}))
	t.Cleanup(srv.Close)

	_, _, _, err := DoJSON(context.Background(), nil, UpstreamRequest{
		Provider: "test",
		Method:   http.MethodPost,
		URL:      srv.URL,
		Body:     []byte(`{}`),
		Client:   srv.Client(),
	})
	if err == nil {
		t.Fatal("expected error")
	}
	ue, ok := err.(UpstreamStatusError)
	if !ok {
		t.Fatalf("err type = %T, want UpstreamStatusError", err)
	}
	if ue.StatusCode() != http.StatusBadGateway {
		t.Fatalf("StatusCode = %d", ue.StatusCode())
	}
	if !strings.Contains(ue.Error(), "nope") {
		t.Fatalf("msg = %q", ue.Error())
	}
}

func TestDoStream_SuccessLeavesBodyOpen(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: hi\n"))
	}))
	t.Cleanup(srv.Close)

	resp, err := DoStream(context.Background(), nil, UpstreamRequest{
		Provider: "test",
		Method:   http.MethodPost,
		URL:      srv.URL,
		Body:     []byte(`{}`),
		Client:   srv.Client(),
	})
	if err != nil {
		t.Fatalf("DoStream: %v", err)
	}
	defer resp.Body.Close()
	data, errRead := io.ReadAll(resp.Body)
	if errRead != nil {
		t.Fatalf("read: %v", errRead)
	}
	if !strings.Contains(string(data), "data: hi") {
		t.Fatalf("body = %s", data)
	}
}

func testGzipBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(raw); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func testDecodeGzip(body io.ReadCloser, contentEncoding string) (io.ReadCloser, error) {
	if !strings.EqualFold(strings.TrimSpace(contentEncoding), "gzip") {
		return body, nil
	}
	gz, err := gzip.NewReader(body)
	if err != nil {
		return nil, err
	}
	return &replayReadCloser{Reader: gz, closer: body}, nil
}

func testAlwaysCompress(req *http.Request, body []byte, _ *config.Config) *http.Request {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, _ = gz.Write(body)
	_ = gz.Close()
	compressedBytes := buf.Bytes()
	cloned := req.Clone(req.Context())
	if cloned.Header == nil {
		cloned.Header = make(http.Header)
	}
	cloned.Header.Del("Content-Length")
	cloned.Header.Set("Content-Encoding", "gzip")
	cloned.ContentLength = int64(len(compressedBytes))
	cloned.Body = io.NopCloser(bytes.NewReader(compressedBytes))
	return cloned
}

func TestDoJSON_CompressedRetryAfterGzipped400EncodingRejection(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			if got := r.Header.Get("Content-Encoding"); got != "gzip" {
				t.Errorf("attempt 1 Content-Encoding = %q, want gzip", got)
			}
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write(testGzipBytes(t, []byte(`{"type":"error","error":{"message":"unsupported content-encoding: gzip"}}`)))
			return
		}
		if got := r.Header.Get("Content-Encoding"); got != "" {
			t.Errorf("attempt 2 Content-Encoding = %q, want empty", got)
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) != `{"ok":true}` {
			t.Errorf("attempt 2 body = %q, want {\"ok\":true}", string(body))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"retried":true}`))
	}))
	t.Cleanup(srv.Close)

	status, body, _, err := DoJSON(context.Background(), nil, UpstreamRequest{
		Provider:                "claude",
		Method:                  http.MethodPost,
		URL:                     srv.URL,
		Body:                    []byte(`{"ok":true}`),
		Client:                  srv.Client(),
		Decode:                  testDecodeGzip,
		Compress:                testAlwaysCompress,
		ShouldRetryUncompressed: ClaudeRejectedRequestEncodingBody,
	})
	if err != nil {
		t.Fatalf("DoJSON() error = %v", err)
	}
	if status != http.StatusOK || string(body) != `{"retried":true}` {
		t.Fatalf("DoJSON() = (%d, %s), want (200, {\"retried\":true})", status, body)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}
}

func TestDoJSON_CompressedOrdinaryGzipped400DoesNotRetryOrDoubleDecode(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write(testGzipBytes(t, []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"bad field"}}`)))
	}))
	t.Cleanup(srv.Close)

	status, _, _, err := DoJSON(context.Background(), nil, UpstreamRequest{
		Provider:                "claude",
		Method:                  http.MethodPost,
		URL:                     srv.URL,
		Body:                    []byte(`{"ok":true}`),
		Client:                  srv.Client(),
		Decode:                  testDecodeGzip,
		Compress:                testAlwaysCompress,
		ShouldRetryUncompressed: ClaudeRejectedRequestEncodingBody,
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if attempts.Load() != 1 {
		t.Fatalf("attempts = %d, want 1", attempts.Load())
	}
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", status)
	}
	ue, ok := err.(UpstreamStatusError)
	if !ok {
		t.Fatalf("err type = %T, want UpstreamStatusError", err)
	}
	if !strings.Contains(ue.Msg, "bad field") {
		t.Fatalf("error msg = %q, want decoded body containing 'bad field'", ue.Msg)
	}
}

func TestDoJSON_CompressedCorruptGzipErrorPropagatesDecodeError(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("not-valid-gzip"))
	}))
	t.Cleanup(srv.Close)

	_, _, _, err := DoJSON(context.Background(), nil, UpstreamRequest{
		Provider:                "claude",
		Method:                  http.MethodPost,
		URL:                     srv.URL,
		Body:                    []byte(`{"ok":true}`),
		Client:                  srv.Client(),
		Decode:                  testDecodeGzip,
		Compress:                testAlwaysCompress,
		ShouldRetryUncompressed: ClaudeRejectedRequestEncodingBody,
	})
	if err == nil {
		t.Fatal("expected decode error")
	}
	if _, isStatus := err.(UpstreamStatusError); isStatus {
		t.Fatalf("expected raw decode error, got UpstreamStatusError: %v", err)
	}
	if attempts.Load() != 1 {
		t.Fatalf("attempts = %d, want 1", attempts.Load())
	}
}

func TestDoStream_CompressedRetryAfter415(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusUnsupportedMediaType)
			return
		}
		if got := r.Header.Get("Content-Encoding"); got != "" {
			t.Errorf("attempt 2 Content-Encoding = %q, want empty", got)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: ok\n"))
	}))
	t.Cleanup(srv.Close)

	resp, err := DoStream(context.Background(), nil, UpstreamRequest{
		Provider:                "claude",
		Method:                  http.MethodPost,
		URL:                     srv.URL,
		Body:                    []byte(`{"ok":true}`),
		Client:                  srv.Client(),
		Decode:                  testDecodeGzip,
		Compress:                testAlwaysCompress,
		ShouldRetryUncompressed: ClaudeRejectedRequestEncodingBody,
	})
	if err != nil {
		t.Fatalf("DoStream() error = %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, errRead := io.ReadAll(resp.Body)
	if errRead != nil {
		t.Fatalf("read stream: %v", errRead)
	}
	if string(data) != "data: ok\n" || attempts.Load() != 2 {
		t.Fatalf("data = %q, attempts = %d", string(data), attempts.Load())
	}
}
