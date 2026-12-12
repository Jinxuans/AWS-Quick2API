package config

import (
	"bytes"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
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
	eol := "\n"
	if bytes.Contains(src, []byte("\r\n")) {
		eol = "\r\n"
	}
	text := strings.ReplaceAll(string(src), "\r\n", "\n")
	trailingEOL := strings.HasSuffix(text, "\n")
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if text == "" {
		lines = nil
	}

	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return nil, err
	}
	var mapping *yaml.Node
	if doc.Kind == yaml.DocumentNode && len(doc.Content) > 0 {
		mapping = doc.Content[0]
		if mapping.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("config must be a mapping of keys, got YAML kind %d", mapping.Kind)
		}
	}

	type span struct {
		start, end int // 0-based, inclusive
		comment    string
	}
	spans := map[string]span{}
	if mapping != nil {
		for i := 0; i+1 < len(mapping.Content); i += 2 {
			key, value := mapping.Content[i], mapping.Content[i+1]
			start := key.Line - 1
			end := len(lines) - 1
			if i+2 < len(mapping.Content) {
				end = mapping.Content[i+2].Line - 2
			}
			// Blank lines and column-1 comments before the next key belong
			// to it, not to this value.
			for end > start {
				trimmed := strings.TrimSpace(lines[end])
				if trimmed == "" || strings.HasPrefix(lines[end], "#") {
					end--
					continue
				}
				break
			}
			comment := value.LineComment
			if comment == "" {
				comment = key.LineComment
			}
			spans[key.Value] = span{start: start, end: end, comment: comment}
		}
	}

	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	type replacement struct {
		span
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
		replacements = append(replacements, replacement{span: sp, lines: rendered})
	}
	// Apply from the bottom so earlier line numbers stay valid.
	sort.Slice(replacements, func(i, j int) bool { return replacements[i].start > replacements[j].start })
	for _, r := range replacements {
		tail := append([]string(nil), lines[r.end+1:]...)
		lines = append(append(lines[:r.start], r.lines...), tail...)
	}
	lines = append(lines, appended...)

	out := strings.Join(lines, "\n")
	if trailingEOL || len(appended) > 0 || text == "" {
		out += "\n"
	}
	return []byte(strings.ReplaceAll(out, "\n", eol)), nil
}

// KeyComments maps each top-level key in src to its head comment, "#"
// markers stripped; a key without one maps to "".
func KeyComments(src []byte) map[string]string {
	out := map[string]string{}
	var doc yaml.Node
	if yaml.Unmarshal(src, &doc) != nil || doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return out
	}
	mapping := doc.Content[0]
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		key := mapping.Content[i]
		comment := key.HeadComment
		if i == 0 && comment == "" {
			// The first key's comment block may be attached to the document.
			comment = doc.HeadComment
		}
		var lines []string
		for _, line := range strings.Split(comment, "\n") {
			if line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "#")); line != "" {
				lines = append(lines, line)
			}
		}
		out[key.Value] = strings.Join(lines, "\n")
	}
	return out
}

// renderField renders one top-level key as YAML lines.
func renderField(key string, value any) ([]string, error) {
	switch v := value.(type) {
	case int, bool, string:
	case []string:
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
