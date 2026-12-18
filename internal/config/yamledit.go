package config

import (
	"bytes"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	"quick2api/internal/models"
)

// SetFields returns src with the given top-level keys set, rewriting only the
// lines each key spans: comments, blank lines and order elsewhere stay as the
// user wrote them (a full yaml.v3 round trip drops every blank line). A key
// absent from src is appended only when its value differs from the default: a
// key the file does not mention already reads as that default, and an older
// release decodes config.yaml strictly (KnownFields), so a save must not
// introduce a key an admin never changed. Values are int, bool, string or
// []string.
func SetFields(src []byte, values map[string]any) ([]byte, error) {
	file, err := splitConfig(src)
	if err != nil {
		return nil, err
	}
	lines := file.lines
	spans := map[string]keySpan{}
	for _, sp := range file.spans() {
		spans[sp.key] = sp
	}

	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	type replacement struct {
		keySpan
		lines []string
	}
	var replacements []replacement
	var appended []string
	defaults := Default()
	for _, key := range keys {
		sp, ok := spans[key]
		if !ok && reflect.DeepEqual(values[key], defaults.Get(key)) {
			// The file does not mention the key, so it already reads as this
			// value; adding a line could break an older release.
			continue
		}
		rendered, err := renderField(key, values[key])
		if err != nil {
			return nil, err
		}
		if !ok {
			appended = append(appended, rendered...)
			continue
		}
		if sp.comment != "" && len(rendered) == 1 {
			rendered[0] += " " + sp.comment
		}
		replacements = append(replacements, replacement{keySpan: sp, lines: rendered})
	}
	// Apply from the bottom so earlier line numbers stay valid.
	sort.Slice(replacements, func(i, j int) bool { return replacements[i].start > replacements[j].start })
	for _, r := range replacements {
		tail := append([]string(nil), lines[r.end+1:]...)
		lines = append(append(lines[:r.start], r.lines...), tail...)
	}
	lines = append(lines, appended...)
	return file.join(lines, file.trailingEOL || len(appended) > 0 || file.empty), nil
}

// RemoveKeys returns src without the given top-level keys. Each goes with
// the comment lines right above it and one blank line beside it, so no gap
// of two is left; the rest of the file stays as written. The first key keeps
// its comment: that block may be the file's own header.
func RemoveKeys(src []byte, keys []string) ([]byte, error) {
	file, err := splitConfig(src)
	if err != nil {
		return nil, err
	}
	drop := make(map[string]bool, len(keys))
	for _, key := range keys {
		drop[key] = true
	}
	lines := file.lines
	blank := func(i int) bool { return strings.TrimSpace(lines[i]) == "" }
	gone := make([]bool, len(lines))
	prevEnd := -1
	for n, sp := range file.spans() {
		if drop[sp.key] {
			first := sp.start
			for n > 0 && first-1 > prevEnd && strings.HasPrefix(strings.TrimSpace(lines[first-1]), "#") {
				first--
			}
			for i := first; i <= sp.end; i++ {
				gone[i] = true
			}
			switch {
			case sp.end+1 < len(lines) && blank(sp.end+1) && (first == 0 || blank(first-1)):
				gone[sp.end+1] = true
			case sp.end+1 == len(lines) && first > 0 && blank(first-1):
				gone[first-1] = true
			}
		}
		prevEnd = sp.end
	}
	kept := make([]string, 0, len(lines))
	for i, line := range lines {
		if !gone[i] {
			kept = append(kept, line)
		}
	}
	return file.join(kept, file.trailingEOL), nil
}

// FileKeys reports the top-level keys src sets.
func FileKeys(src []byte) map[string]bool {
	out := map[string]bool{}
	file, err := splitConfig(src)
	if err != nil {
		return out
	}
	for _, sp := range file.spans() {
		out[sp.key] = true
	}
	return out
}

// configLines is config.yaml split into lines for editing in place, with
// what writing it back needs.
type configLines struct {
	lines       []string
	eol         string // "\r\n" when the file uses it
	trailingEOL bool
	empty       bool
	mapping     *yaml.Node // nil for a file with no keys
}

func splitConfig(src []byte) (*configLines, error) {
	file := &configLines{eol: "\n"}
	if bytes.Contains(src, []byte("\r\n")) {
		file.eol = "\r\n"
	}
	text := strings.ReplaceAll(string(src), "\r\n", "\n")
	file.trailingEOL = strings.HasSuffix(text, "\n")
	file.empty = text == ""
	if !file.empty {
		file.lines = strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return nil, err
	}
	if doc.Kind == yaml.DocumentNode && len(doc.Content) > 0 {
		file.mapping = doc.Content[0]
		if file.mapping.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("config must be a mapping of keys, got YAML kind %d", file.mapping.Kind)
		}
	}
	return file, nil
}

// keySpan is the lines a top-level key takes, 0-based and inclusive: its
// own line through the end of its value.
type keySpan struct {
	key        string
	start, end int
	comment    string // the value's line comment, or else the key's
}

// spans lists the top-level keys in file order.
func (f *configLines) spans() []keySpan {
	if f.mapping == nil {
		return nil
	}
	content := f.mapping.Content
	spans := make([]keySpan, 0, len(content)/2)
	for i := 0; i+1 < len(content); i += 2 {
		key, value := content[i], content[i+1]
		start := key.Line - 1
		end := len(f.lines) - 1
		if i+2 < len(content) {
			end = content[i+2].Line - 2
		}
		// Blank lines and column-1 comments before the next key belong to
		// it, not to this value.
		for end > start {
			if strings.TrimSpace(f.lines[end]) == "" || strings.HasPrefix(f.lines[end], "#") {
				end--
				continue
			}
			break
		}
		comment := value.LineComment
		if comment == "" {
			comment = key.LineComment
		}
		spans = append(spans, keySpan{key: key.Value, start: start, end: end, comment: comment})
	}
	return spans
}

// join writes lines back with the file's line ending.
func (f *configLines) join(lines []string, trailingEOL bool) []byte {
	out := strings.Join(lines, "\n")
	if trailingEOL {
		out += "\n"
	}
	return []byte(strings.ReplaceAll(out, "\n", f.eol))
}

// renderField renders one top-level key as YAML lines.
func renderField(key string, value any) ([]string, error) {
	switch v := value.(type) {
	case int, bool, string:
	case []string:
		if len(v) == 0 {
			return []string{key + ": []"}, nil
		}
	case []models.Route:
		if len(v) == 0 {
			return []string{key + ": []"}, nil
		}
	default:
		return nil, fmt.Errorf("%s: unsupported value type %T", key, value)
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(map[string]any{key: value}); err != nil {
		return nil, err
	}
	_ = enc.Close()
	return strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n"), nil
}
