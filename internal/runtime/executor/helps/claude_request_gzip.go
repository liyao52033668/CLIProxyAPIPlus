package helps

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

const (
	claudeGzipMinBytes              = 4096
	claudeEncodingRejectionMaxBytes = 1 << 20
)

var claudeGzipWriterPool = sync.Pool{
	New: func() any {
		return gzip.NewWriter(io.Discard)
	},
}

// IsAnthropicUpstreamURL reports whether rawURL targets api.anthropic.com over HTTPS.
func IsAnthropicUpstreamURL(rawURL string) bool {
	parsed, errParse := url.Parse(strings.TrimSpace(rawURL))
	if errParse != nil || parsed == nil || !strings.EqualFold(parsed.Scheme, "https") {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	return host == "api.anthropic.com" || strings.HasSuffix(host, ".api.anthropic.com")
}

func hasRequestContentEncodingHeader(h http.Header) bool {
	for key, values := range h {
		if !strings.EqualFold(key, "Content-Encoding") {
			continue
		}
		for _, v := range values {
			if strings.TrimSpace(v) != "" {
				return true
			}
		}
	}
	return false
}

// CompressClaudeRequest returns a gzip-compressed clone of req for eligible
// Claude upstream requests, or nil when compression is disabled, ineligible,
// or does not shrink the payload.
func CompressClaudeRequest(req *http.Request, body []byte, cfg *config.Config) *http.Request {
	if req == nil || cfg == nil || !cfg.Claude.UpstreamRequestCompression ||
		req.URL == nil || !IsAnthropicUpstreamURL(req.URL.String()) ||
		len(body) < claudeGzipMinBytes || hasRequestContentEncodingHeader(req.Header) {
		return nil
	}
	var compressed bytes.Buffer
	writer, _ := claudeGzipWriterPool.Get().(*gzip.Writer)
	if writer == nil {
		writer = gzip.NewWriter(&compressed)
	} else {
		writer.Reset(&compressed)
	}
	_, errWrite := writer.Write(body)
	errClose := writer.Close()
	writer.Reset(io.Discard)
	if errWrite != nil || errClose != nil {
		return nil
	}
	claudeGzipWriterPool.Put(writer)
	compressedBytes := compressed.Bytes()
	if len(compressedBytes) >= len(body) {
		return nil
	}
	compressedReq := req.Clone(req.Context())
	if compressedReq.Header == nil {
		compressedReq.Header = make(http.Header)
	}
	compressedReq.Header.Del("Content-Length")
	compressedReq.ContentLength = int64(len(compressedBytes))
	compressedReq.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(compressedBytes)), nil
	}
	compressedReq.Body = io.NopCloser(bytes.NewReader(compressedBytes))
	compressedReq.Header.Set("Content-Encoding", "gzip")
	return compressedReq
}

type errTailReader struct {
	err error
}

func (e errTailReader) Read([]byte) (int, error) {
	return 0, e.err
}

type replayReadCloser struct {
	io.Reader
	closer io.Closer
}

func (r *replayReadCloser) Close() error {
	if r.closer == nil {
		return nil
	}
	return r.closer.Close()
}

// ClaudeRejectedRequestEncodingBody reports whether resp and its already-decoded
// error body indicate that the upstream rejected the gzip request encoding.
// Only HTTP 415 or an encoding-rejection HTTP 400 qualify so ordinary invalid
// requests are not uploaded twice.
func ClaudeRejectedRequestEncodingBody(resp *http.Response, decodedBody []byte) bool {
	if resp == nil {
		return false
	}
	if resp.StatusCode == http.StatusUnsupportedMediaType {
		return true
	}
	if resp.StatusCode != http.StatusBadRequest {
		return false
	}
	return isClaudeEncodingRejectionBody(decodedBody)
}

// ClaudeRejectedRequestEncoding reports whether resp rejects the gzip request
// encoding. Only HTTP 415 or an encoding-rejection HTTP 400 qualify so ordinary
// invalid requests are not uploaded twice.
func ClaudeRejectedRequestEncoding(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	if resp.StatusCode == http.StatusUnsupportedMediaType {
		return true
	}
	if resp.StatusCode != http.StatusBadRequest || resp.Body == nil {
		return false
	}
	origBody := resp.Body
	raw, errRead := io.ReadAll(io.LimitReader(origBody, claudeEncodingRejectionMaxBytes))
	if errRead != nil {
		resp.Body = &replayReadCloser{
			Reader: io.MultiReader(bytes.NewReader(raw), errTailReader{err: errRead}),
			closer: origBody,
		}
		return false
	}
	resp.Body = &replayReadCloser{
		Reader: io.MultiReader(bytes.NewReader(raw), origBody),
		closer: origBody,
	}
	return isClaudeEncodingRejectionBody(raw)
}

func isClaudeEncodingRejectionBody(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return false
	}
	lower := strings.ToLower(string(trimmed))
	for _, token := range []string{
		"request_body_encoding_unsupported",
		"request_body_encoding_invalid",
		"request_body_encoding_malformed",
		"unsupported content-encoding",
		"unsupported content encoding",
		"invalid content-encoding",
		"invalid content encoding",
		"unknown content-encoding",
		"unknown content encoding",
		"bad content-encoding",
		"bad content encoding",
		"malformed content-encoding",
		"malformed content encoding",
		"unrecognized content-encoding",
		"unrecognized content encoding",
		"disallowed content-encoding",
		"disallowed content encoding",
		"failed to decode",
		"failed to decompress",
		"cannot decode",
		"cannot decompress",
	} {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}
