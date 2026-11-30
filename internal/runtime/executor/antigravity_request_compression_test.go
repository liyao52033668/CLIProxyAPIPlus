package executor

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

func antigravityCompressionPayload(repeats int) []byte {
	return []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"` +
		strings.Repeat("compressible payload ", repeats) + `"}]}]}}`)
}

func TestEncodeAntigravityRequestBodyDisabledByDefault(t *testing.T) {
	e := NewAntigravityExecutor(&config.Config{})
	payload := antigravityCompressionPayload(400)
	body, compressed := e.encodeAntigravityRequestBody(bytes.NewReader(payload))
	if compressed {
		t.Fatal("compression must stay off unless enabled")
	}
	got, errRead := io.ReadAll(body)
	if errRead != nil {
		t.Fatalf("read body: %v", errRead)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("payload must be forwarded unchanged when compression is off")
	}
}

func TestEncodeAntigravityRequestBodyRespectsThreshold(t *testing.T) {
	cfg := &config.Config{}
	cfg.Antigravity.UpstreamRequestCompression = true
	cfg.Antigravity.UpstreamRequestCompressionMinBytes = 1 << 20
	e := NewAntigravityExecutor(cfg)

	body, compressed := e.encodeAntigravityRequestBody(bytes.NewReader(antigravityCompressionPayload(10)))
	if compressed {
		t.Fatal("bodies below the threshold must stay uncompressed")
	}
	got, _ := io.ReadAll(body)
	if !bytes.Equal(got, antigravityCompressionPayload(10)) {
		t.Fatal("small payload must be forwarded unchanged")
	}
}

func TestEncodeAntigravityRequestBodyCompressesLargeBody(t *testing.T) {
	cfg := &config.Config{}
	cfg.Antigravity.UpstreamRequestCompression = true
	e := NewAntigravityExecutor(cfg)

	payload := antigravityCompressionPayload(400)
	body, compressed := e.encodeAntigravityRequestBody(bytes.NewReader(payload))
	if !compressed {
		t.Fatal("a large, compressible body must be compressed")
	}
	reader, errGzip := gzip.NewReader(body)
	if errGzip != nil {
		t.Fatalf("gzip reader: %v", errGzip)
	}
	defer func() { _ = reader.Close() }()
	decoded, errRead := io.ReadAll(reader)
	if errRead != nil {
		t.Fatalf("gunzip: %v", errRead)
	}
	if !bytes.Equal(decoded, payload) {
		t.Fatal("compressed body must round-trip to the original payload")
	}
}

func TestDoAntigravityRequestRetriesUncompressedOn415(t *testing.T) {
	cfg := &config.Config{}
	cfg.Antigravity.UpstreamRequestCompression = true
	e := NewAntigravityExecutor(cfg)
	payload := antigravityCompressionPayload(400)

	var requests int
	var sawPlainBody bool
	client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		if requests == 1 {
			if got := req.Header.Get("Content-Encoding"); got != "gzip" {
				t.Fatalf("first attempt Content-Encoding = %q, want gzip", got)
			}
			return &http.Response{StatusCode: http.StatusUnsupportedMediaType, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		if got := req.Header.Get("Content-Encoding"); got != "" {
			t.Fatalf("retry Content-Encoding = %q, want empty", got)
		}
		sent, _ := io.ReadAll(req.Body)
		sawPlainBody = bytes.Equal(sent, payload)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}

	bodyReader, compressed := e.encodeAntigravityRequestBody(bytes.NewReader(payload))
	if !compressed {
		t.Fatal("expected the initial body to be compressed")
	}
	req, errReq := http.NewRequest(http.MethodPost, "https://example.invalid/generate", bodyReader)
	if errReq != nil {
		t.Fatalf("new request: %v", errReq)
	}
	req.Header.Set("Content-Encoding", "gzip")

	resp, errDo := doAntigravityRequest(client, req, payload)
	if errDo != nil {
		t.Fatalf("do: %v", errDo)
	}
	defer func() { _ = resp.Body.Close() }()
	if requests != 2 {
		t.Fatalf("requests = %d, want 2 (compressed, then plain)", requests)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 from the retry", resp.StatusCode)
	}
	if !sawPlainBody {
		t.Fatal("retry must resend the exact plain payload")
	}
}
