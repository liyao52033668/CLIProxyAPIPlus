package helps

import (
	"bytes"
	"strings"

	"github.com/tidwall/gjson"
)

// SSEJSONAssembler reassembles JSON payloads that may span multiple SSE data
// lines (or raw JSON lines without a data: prefix) into complete JSON frames.
// Incomplete or malformed events are discarded when an SSE blank-line boundary
// is reached so one bad event cannot poison the rest of the stream.
type SSEJSONAssembler struct {
	pending  []byte
	maxBytes int
	depth    int
	inString bool
	escaped  bool
	invalid  bool
	fromSSE  bool
}

// NewSSEJSONAssembler creates an SSEJSONAssembler bounded by maxBytes.
// Non-positive limits default to streamScannerBuffer.
func NewSSEJSONAssembler(maxBytes int) *SSEJSONAssembler {
	if maxBytes <= 0 {
		maxBytes = 4 << 20
	}
	return &SSEJSONAssembler{maxBytes: maxBytes}
}

// Reset clears any buffered partial JSON state.
func (a *SSEJSONAssembler) Reset() {
	if a != nil {
		a.pending = nil
		a.depth = 0
		a.inString = false
		a.escaped = false
		a.invalid = false
		a.fromSSE = false
	}
}

// HasPending reports whether the assembler still holds an incomplete event.
func (a *SSEJSONAssembler) HasPending() bool {
	return a != nil && len(a.pending) > 0
}

// PushFrames feeds one scanned line and returns all complete JSON payloads ready
// in FIFO order, or nil if more lines are needed or the line carries no JSON.
func (a *SSEJSONAssembler) PushFrames(line []byte) [][]byte {
	if a == nil {
		if payload := sseJSONLinePayload(line); payload != nil {
			return [][]byte{payload}
		}
		return nil
	}
	raw := sseStripLine(line)
	// A genuine empty line terminates the current SSE event.
	if len(bytes.TrimSpace(raw)) == 0 {
		a.Reset()
		return nil
	}
	ltrimmed := bytes.TrimLeft(raw, " \t")
	if sseIsControlLine(ltrimmed) {
		return nil
	}
	isDataPrefix := bytes.HasPrefix(ltrimmed, []byte("data:"))
	isBareData := bytes.Equal(bytes.TrimRight(ltrimmed, " \t"), []byte("data"))
	if isBareData {
		return nil
	}
	if !isDataPrefix {
		// Raw JSON stream without SSE framing.
		if len(a.pending) > 0 {
			if a.fromSSE {
				return nil
			}
			return a.appendChunk(raw)
		}
		if ltrimmed[0] != '{' && ltrimmed[0] != '[' {
			return nil
		}
		return a.startFrame(ltrimmed, false)
	}
	// Strip the "data:" prefix and at most one optional leading space per SSE spec.
	chunk := ltrimmed[len("data:"):]
	if len(chunk) > 0 && chunk[0] == ' ' {
		chunk = chunk[1:]
	}
	if len(a.pending) == 0 {
		start := bytes.TrimLeft(chunk, " \t")
		if len(start) == 0 || bytes.Equal(bytes.TrimRight(start, " \t"), []byte("[DONE]")) {
			return nil
		}
		if start[0] != '{' && start[0] != '[' {
			return nil
		}
		return a.startFrame(start, true)
	}
	if !a.inString && bytes.Equal(bytes.TrimSpace(chunk), []byte("[DONE]")) {
		return nil
	}
	return a.appendChunk(chunk)
}

func (a *SSEJSONAssembler) startFrame(start []byte, fromSSE bool) [][]byte {
	depth, inString, escaped, invalid := scanJSONFragment(start, 0, false, false, false)
	if !invalid && !inString && depth == 0 {
		candidate := bytes.TrimRight(start, " \t")
		if gjson.ValidBytes(candidate) {
			return [][]byte{bytes.Clone(candidate)}
		}
		return nil
	}
	if invalid || len(start) > a.maxBytes {
		return nil
	}
	a.pending = append([]byte(nil), start...)
	a.depth = depth
	a.inString = inString
	a.escaped = escaped
	a.invalid = invalid
	a.fromSSE = fromSSE
	return nil
}

func (a *SSEJSONAssembler) appendChunk(chunk []byte) [][]byte {
	if a.invalid {
		return nil
	}
	if len(a.pending)+len(chunk) > a.maxBytes {
		a.Reset()
		return nil
	}
	a.pending = append(a.pending, chunk...)
	a.depth, a.inString, a.escaped, a.invalid = scanJSONFragment(chunk, a.depth, a.inString, a.escaped, a.invalid)
	if a.invalid || a.inString || a.depth != 0 {
		return nil
	}
	candidate := bytes.TrimRight(a.pending, " \t")
	if !gjson.ValidBytes(candidate) {
		a.invalid = true
		return nil
	}
	payload := candidate
	a.Reset()
	return [][]byte{payload}
}

func scanJSONFragment(b []byte, depth int, inString, escaped, invalid bool) (int, bool, bool, bool) {
	for _, c := range b {
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth < 0 {
				invalid = true
			}
		}
	}
	return depth, inString, escaped, invalid
}

// Drain emits any complete buffered frame at stream EOF, or nil.
func (a *SSEJSONAssembler) Drain() [][]byte {
	if a == nil || len(a.pending) == 0 {
		return nil
	}
	pending := bytes.TrimRight(a.pending, " \t")
	complete := !a.invalid && !a.inString && a.depth == 0
	a.Reset()
	if complete && gjson.ValidBytes(pending) {
		return [][]byte{pending}
	}
	return nil
}

func sseStripLine(line []byte) []byte {
	raw := bytes.TrimRight(line, "\r\n")
	raw = bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf})
	return raw
}

func sseIsControlLine(trimmed []byte) bool {
	if len(trimmed) == 0 {
		return false
	}
	if trimmed[0] == ':' {
		return true
	}
	if bytes.HasPrefix(trimmed, []byte("event:")) ||
		bytes.HasPrefix(trimmed, []byte("id:")) ||
		bytes.HasPrefix(trimmed, []byte("retry:")) {
		return true
	}
	rtrimmed := bytes.TrimRight(trimmed, " \t")
	return bytes.Equal(rtrimmed, []byte("event")) ||
		bytes.Equal(rtrimmed, []byte("id")) ||
		bytes.Equal(rtrimmed, []byte("retry"))
}

func sseJSONLinePayload(line []byte) []byte {
	raw := sseStripLine(line)
	ltrimmed := bytes.TrimLeft(raw, " \t")
	if len(ltrimmed) == 0 || sseIsControlLine(ltrimmed) {
		return nil
	}
	if bytes.Equal(bytes.TrimRight(ltrimmed, " \t"), []byte("data")) {
		return nil
	}
	if bytes.HasPrefix(ltrimmed, []byte("data:")) {
		ltrimmed = ltrimmed[len("data:"):]
		if len(ltrimmed) > 0 && ltrimmed[0] == ' ' {
			ltrimmed = ltrimmed[1:]
		}
	}
	trimmed := bytes.TrimSpace(ltrimmed)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("[DONE]")) {
		return nil
	}
	if trimmed[0] != '{' && trimmed[0] != '[' {
		return nil
	}
	return trimmed
}

// MapGoogleRPCStatusToHTTP maps an in-band Google RPC error code/status pair
// to an HTTP status code. Valid HTTP 4xx/5xx codes are returned as-is; canonical
// google.rpc.Code integers (1..16) and status strings (e.g. UNAVAILABLE,
// RESOURCE_EXHAUSTED, PERMISSION_DENIED) map to their standard HTTP equivalents;
// unrecognized values fall back to 502 Bad Gateway.
func MapGoogleRPCStatusToHTTP(code int, status string) int {
	if code >= 400 && code <= 599 {
		return code
	}
	switch code {
	case 1:
		return 499
	case 2:
		return 500
	case 3:
		return 400
	case 4:
		return 504
	case 5:
		return 404
	case 6:
		return 409
	case 7:
		return 403
	case 8:
		return 429
	case 9:
		return 400
	case 10:
		return 409
	case 11:
		return 400
	case 12:
		return 501
	case 13:
		return 500
	case 14:
		return 503
	case 15:
		return 500
	case 16:
		return 401
	}
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "CANCELLED":
		return 499
	case "INVALID_ARGUMENT", "FAILED_PRECONDITION", "OUT_OF_RANGE":
		return 400
	case "UNAUTHENTICATED":
		return 401
	case "PERMISSION_DENIED":
		return 403
	case "NOT_FOUND":
		return 404
	case "ALREADY_EXISTS", "ABORTED":
		return 409
	case "RESOURCE_EXHAUSTED":
		return 429
	case "UNKNOWN", "INTERNAL", "DATA_LOSS":
		return 500
	case "UNIMPLEMENTED":
		return 501
	case "UNAVAILABLE":
		return 503
	case "DEADLINE_EXCEEDED":
		return 504
	}
	return 502
}
