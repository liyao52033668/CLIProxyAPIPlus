package helps

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	log "github.com/sirupsen/logrus"
)

const (
	freebuffMaxRefDepth    = 16
	freebuffMaxStructDepth = 64
)

// freebuffGzipReadCloser closes both the gzip reader and the underlying body.
type freebuffGzipReadCloser struct {
	gz   *gzip.Reader
	body io.ReadCloser
}

func (r *freebuffGzipReadCloser) Read(p []byte) (int, error) { return r.gz.Read(p) }

func (r *freebuffGzipReadCloser) Close() error {
	errGzip := r.gz.Close()
	errBody := r.body.Close()
	if errGzip != nil {
		return errGzip
	}
	return errBody
}

// FreebuffReadBody reads up to limit bytes from r, appending a truncation
// marker when the stream exceeds limit.
func FreebuffReadBody(r io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(body)) > limit {
		body = append(body[:limit], []byte("...[truncated]")...)
	}
	return body, err
}

// FreebuffResponseReader transparently decodes a gzip-encoded upstream body
// when a custom transport did not already decompress it.
func FreebuffResponseReader(resp *http.Response) (io.ReadCloser, error) {
	if resp == nil || resp.Body == nil {
		return nil, nil
	}
	if !strings.Contains(strings.ToLower(resp.Header.Get("Content-Encoding")), "gzip") {
		return resp.Body, nil
	}
	br := bufio.NewReader(resp.Body)
	if _, err := br.Peek(1); err != nil {
		if err == io.EOF {
			return resp.Body, nil
		}
		return nil, err
	}
	reader, err := gzip.NewReader(br)
	if err != nil {
		return nil, err
	}
	return &freebuffGzipReadCloser{gz: reader, body: resp.Body}, nil
}

// FreebuffReadResponseBody reads an upstream response, decoding gzip if needed.
func FreebuffReadResponseBody(resp *http.Response, limit int64) ([]byte, error) {
	reader, err := FreebuffResponseReader(resp)
	if err != nil {
		return nil, err
	}
	if reader == nil {
		return nil, nil
	}
	if reader != resp.Body {
		defer func() {
			if errClose := reader.Close(); errClose != nil {
				log.Errorf("freebuff: response gzip reader close error: %v", errClose)
			}
		}()
	}
	return FreebuffReadBody(reader, limit)
}

// FreebuffModelShortName returns the lowercased model name after the last slash.
func FreebuffModelShortName(model string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndex(model, "/"); i >= 0 {
		return model[i+1:]
	}
	return model
}

// FreebuffNormalizeRequestPayloadMap applies the conservative request shaping
// the reference gateway performs before handing an OpenAI-shaped payload upstream:
//   - normalize overly rich tool parameter schemas ($ref, nullable unions, ...)
//   - clamp or strip reasoning_effort against the catalog's discrete levels
func FreebuffNormalizeRequestPayloadMap(payload map[string]any, model string) {
	if payload == nil {
		return
	}
	payload["model"] = model

	if tools, ok := payload["tools"].([]any); ok {
		freebuffNormalizeToolSchemas(tools)
		payload["tools"] = tools
	}

	if effort, ok := payload["reasoning_effort"].(string); ok {
		if clamped, supported := FreebuffClampEffort(model, effort); supported {
			if clamped != effort {
				log.Debugf("freebuff: reasoning_effort %q clamped to %q for %s", effort, clamped, model)
				payload["reasoning_effort"] = clamped
			}
		} else {
			log.Debugf("freebuff: model %s does not support reasoning_effort, stripping", model)
			delete(payload, "reasoning_effort")
		}
	}
}

// FreebuffNormalizeRequestPayload decodes, normalizes, and re-encodes an
// OpenAI-shaped payload for the given Freebuff model.
// The input slice is not modified; a fresh slice is returned.
func FreebuffNormalizeRequestPayload(input []byte, model string) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(input))
	decoder.UseNumber()
	var payload map[string]any
	if err := decoder.Decode(&payload); err != nil {
		return nil, err
	}

	FreebuffNormalizeRequestPayloadMap(payload, model)

	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(payload); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(buf.Bytes()), nil
}

// freebuffModelEffortLevels returns the discrete reasoning levels advertised by
// the compiled-in Freebuff catalog for the given model, or nil when the model
// does not support reasoning effort.
func freebuffModelEffortLevels(model string) []string {
	lower := strings.ToLower(strings.TrimSpace(model))
	short := FreebuffModelShortName(model)
	for _, entry := range registry.GetFreebuffCatalog() {
		if strings.ToLower(entry.ID) == lower || FreebuffModelShortName(entry.ID) == short {
			if entry.Thinking == nil {
				return nil
			}
			return entry.Thinking.Levels
		}
	}
	return nil
}

func freebuffEffortRank(effort string) (int, bool) {
	switch effort {
	case "none":
		return 0, true
	case "minimal":
		return 1, true
	case "low":
		return 2, true
	case "medium":
		return 3, true
	case "high":
		return 4, true
	case "xhigh":
		return 5, true
	case "max":
		return 6, true
	default:
		return 0, false
	}
}

// FreebuffClampEffort clamps a requested effort to the model's discrete ladder.
// The second result is false when the model advertises no reasoning support, in
// which case the caller strips the field.
func FreebuffClampEffort(model, requested string) (string, bool) {
	levels := freebuffModelEffortLevels(model)
	if len(levels) == 0 {
		return "", false
	}
	requested = strings.ToLower(strings.TrimSpace(requested))
	for _, level := range levels {
		if level == requested {
			return level, true
		}
	}
	reqRank, known := freebuffEffortRank(requested)
	if !known {
		return levels[0], true
	}
	bestLevel := levels[0]
	bestDist := -1
	bestRank := -1
	for _, level := range levels {
		rank, ok := freebuffEffortRank(strings.ToLower(strings.TrimSpace(level)))
		if !ok {
			continue
		}
		dist := rank - reqRank
		if dist < 0 {
			dist = -dist
		}
		if bestDist < 0 || dist < bestDist || (dist == bestDist && rank > bestRank) {
			bestLevel = level
			bestDist = dist
			bestRank = rank
		}
	}
	return bestLevel, true
}

// freebuffNormalizeToolSchemas rewrites tool parameter schemas into a
// conservative JSON Schema subset: it resolves local $ref pointers and
// simplifies nullable anyOf/oneOf constructs that the upstream validator rejects.
func freebuffNormalizeToolSchemas(tools []any) {
	for _, rawTool := range tools {
		tool, ok := rawTool.(map[string]any)
		if !ok {
			continue
		}
		function, ok := tool["function"].(map[string]any)
		if !ok {
			continue
		}
		params, ok := function["parameters"].(map[string]any)
		if ok {
			function["parameters"] = freebuffNormalizeSchemaMap(
				params,
				freebuffExtractDefinitions(params),
				map[string]bool{},
				freebuffMaxRefDepth,
				freebuffMaxStructDepth,
			)
		}
	}
}

func freebuffExtractDefinitions(schema map[string]any) map[string]any {
	merged := map[string]any{}
	for _, key := range []string{"definitions", "$defs"} {
		if defs, ok := schema[key].(map[string]any); ok {
			for name, def := range defs {
				merged[name] = def
			}
		}
	}
	if len(merged) == 0 {
		return nil
	}
	return merged
}

func freebuffMergeDefinitions(parent, local map[string]any) map[string]any {
	if len(parent) == 0 {
		return local
	}
	if len(local) == 0 {
		return parent
	}
	merged := make(map[string]any, len(parent)+len(local))
	for key, value := range parent {
		merged[key] = value
	}
	for key, value := range local {
		merged[key] = value
	}
	return merged
}

func freebuffDeepCopyValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return freebuffDeepCopyMap(typed)
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = freebuffDeepCopyValue(item)
		}
		return out
	default:
		return value
	}
}

func freebuffDeepCopyMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for key, value := range src {
		dst[key] = freebuffDeepCopyValue(value)
	}
	return dst
}

func freebuffNormalizeSchemaValue(value any, defs map[string]any, visited map[string]bool, refDepth, structDepth int) any {
	switch typed := value.(type) {
	case map[string]any:
		return freebuffNormalizeSchemaMap(typed, defs, visited, refDepth, structDepth)
	case []any:
		if structDepth <= 0 {
			return freebuffDeepCopyValue(typed)
		}
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = freebuffNormalizeSchemaValue(item, defs, visited, refDepth, structDepth-1)
		}
		return out
	default:
		return value
	}
}

func freebuffNormalizeSchemaMap(node map[string]any, defs map[string]any, visited map[string]bool, refDepth, structDepth int) map[string]any {
	if structDepth <= 0 {
		return freebuffDeepCopyMap(node)
	}
	defs = freebuffMergeDefinitions(defs, freebuffExtractDefinitions(node))
	if refStr, hasRef := node["$ref"].(string); hasRef {
		if name, isLocal := freebuffLocalRefName(refStr); isLocal {
			if def, found := freebuffLookupDef(defs, name); found && !visited[name] && refDepth > 0 {
				if defMap, ok := def.(map[string]any); ok {
					merged := freebuffDeepCopyMap(defMap)
					for key, value := range node {
						if key == "$ref" || key == "definitions" || key == "$defs" {
							continue
						}
						merged[key] = freebuffDeepCopyValue(value)
					}
					visited[name] = true
					resolved := freebuffNormalizeSchemaMap(merged, defs, visited, refDepth-1, structDepth-1)
					delete(visited, name)
					return resolved
				}
			}
			// Cyclic, unresolvable, or ref-depth-exhausted local $ref: drop $ref
			// so removing definitions/$defs never leaves a dangling reference.
			stripped := make(map[string]any, len(node))
			for key, value := range node {
				if key == "$ref" || key == "definitions" || key == "$defs" || key == "nullable" {
					continue
				}
				stripped[key] = freebuffNormalizeSchemaValue(value, defs, visited, refDepth, structDepth-1)
			}
			return freebuffFinalizeSchemaMap(stripped)
		}
	}

	normalized := make(map[string]any, len(node))
	for key, value := range node {
		if key == "definitions" || key == "$defs" || key == "nullable" {
			continue
		}
		normalized[key] = freebuffNormalizeSchemaValue(value, defs, visited, refDepth, structDepth-1)
	}
	return freebuffFinalizeSchemaMap(normalized)
}

func freebuffFinalizeSchemaMap(normalized map[string]any) map[string]any {
	normalized = freebuffSimplifyNullableCombinator(normalized, "anyOf")
	normalized = freebuffSimplifyNullableCombinator(normalized, "oneOf")
	freebuffNormalizeTypeField(normalized)
	freebuffNormalizeEnumField(normalized)
	if value, ok := normalized["const"]; ok && value == nil {
		delete(normalized, "const")
	}
	return normalized
}

func freebuffLocalRefName(ref string) (string, bool) {
	switch {
	case strings.HasPrefix(ref, "#/definitions/"):
		return strings.TrimPrefix(ref, "#/definitions/"), true
	case strings.HasPrefix(ref, "#/$defs/"):
		return strings.TrimPrefix(ref, "#/$defs/"), true
	default:
		return "", false
	}
}

func freebuffLookupDef(defs map[string]any, name string) (any, bool) {
	if name == "" || len(defs) == 0 {
		return nil, false
	}
	if def, ok := defs[name]; ok {
		return def, true
	}
	unescaped := strings.NewReplacer("~1", "/", "~0", "~").Replace(name)
	if unescaped != name {
		if def, ok := defs[unescaped]; ok {
			return def, true
		}
	}
	return nil, false
}

func freebuffSimplifyNullableCombinator(schema map[string]any, key string) map[string]any {
	options, ok := schema[key].([]any)
	if !ok {
		return schema
	}
	filtered := make([]any, 0, len(options))
	for _, option := range options {
		if optionMap, ok := option.(map[string]any); ok && freebuffIsNullSchema(optionMap) {
			continue
		}
		filtered = append(filtered, option)
	}
	if len(filtered) == 0 {
		delete(schema, key)
		return schema
	}
	if len(filtered) == 1 {
		if optionMap, ok := filtered[0].(map[string]any); ok {
			merged := make(map[string]any, len(schema)+len(optionMap))
			for existingKey, existingValue := range schema {
				if existingKey == key {
					continue
				}
				merged[existingKey] = existingValue
			}
			for optionKey, optionValue := range optionMap {
				merged[optionKey] = optionValue
			}
			return merged
		}
	}
	schema[key] = filtered
	return schema
}

func freebuffNormalizeTypeField(schema map[string]any) {
	rawType, ok := schema["type"]
	if !ok {
		return
	}
	if _, ok := rawType.(string); ok {
		return
	}
	types, ok := rawType.([]any)
	if !ok {
		return
	}
	nonNull := make([]string, 0, len(types))
	for _, entry := range types {
		name, ok := entry.(string)
		if !ok || name == "null" || strings.TrimSpace(name) == "" {
			continue
		}
		nonNull = append(nonNull, name)
	}
	if len(nonNull) == 0 {
		delete(schema, "type")
		return
	}
	schema["type"] = nonNull[0]
}

func freebuffNormalizeEnumField(schema map[string]any) {
	values, ok := schema["enum"].([]any)
	if !ok {
		return
	}
	filtered := make([]any, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, entry := range values {
		if entry == nil {
			continue
		}
		encoded, errMarshal := json.Marshal(entry)
		if errMarshal != nil {
			continue
		}
		key := string(encoded)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		filtered = append(filtered, entry)
	}
	if len(filtered) == 0 {
		delete(schema, "enum")
		return
	}
	schema["enum"] = filtered
}

func freebuffIsNullSchema(schema map[string]any) bool {
	if typeName, ok := schema["type"].(string); ok && typeName == "null" {
		return true
	}
	if value, ok := schema["const"]; ok && value == nil {
		return true
	}
	if values, ok := schema["enum"].([]any); ok && len(values) == 1 && values[0] == nil {
		return true
	}
	return false
}
