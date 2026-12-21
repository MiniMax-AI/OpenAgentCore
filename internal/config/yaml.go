package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const (
	maxYAMLBytes = 1 << 20 // 1 MiB
	maxYAMLDepth = 32
)

type yamlLine struct {
	indent int
	text   string
	lineNo int
}

// unmarshalYAMLStrict decodes a strict subset of YAML (mappings, sequences, comments,
// quoted/unquoted scalars, and single-line flow collections) into dst.
func unmarshalYAMLStrict(raw []byte, dst any) error {
	if len(raw) > maxYAMLBytes {
		return fmt.Errorf("yaml config exceeds %d bytes", maxYAMLBytes)
	}
	clean := bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))
	trimmed := strings.TrimSpace(string(clean))
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed)) {
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		dec.DisallowUnknownFields()
		if err := dec.Decode(dst); err != nil {
			return err
		}
		var trailing any
		if err := dec.Decode(&trailing); err != io.EOF {
			return fmt.Errorf("yaml line 1: unexpected trailing content after JSON object")
		}
		return nil
	}

	rawLines := strings.Split(strings.ReplaceAll(string(clean), "\r\n", "\n"), "\n")
	lines := make([]yamlLine, 0, len(rawLines))
	for i, l := range rawLines {
		stripped := stripYAMLComment(l)
		if strings.TrimSpace(stripped) == "" || strings.TrimSpace(stripped) == "---" {
			continue
		}
		indent := countLeadingSpaces(stripped)
		if strings.Contains(stripped[:indent], "\t") {
			return fmt.Errorf("yaml line %d: tabs are not allowed for indentation", i+1)
		}
		lines = append(lines, yamlLine{
			indent: indent,
			text:   strings.TrimSpace(stripped),
			lineNo: i + 1,
		})
	}
	if len(lines) == 0 {
		return nil
	}
	if strings.HasPrefix(lines[0].text, "{") {
		if len(lines) == 1 && strings.HasSuffix(lines[0].text, "}") {
			val, err := parseFlowMap(lines[0].text[1:len(lines[0].text)-1], lines[0].lineNo, 1)
			if err != nil {
				return err
			}
			jsonBytes, err := json.Marshal(val)
			if err != nil {
				return err
			}
			dec := json.NewDecoder(bytes.NewReader(jsonBytes))
			dec.UseNumber()
			dec.DisallowUnknownFields()
			return dec.Decode(dst)
		}
		return fmt.Errorf("yaml line %d: invalid root JSON/flow map", lines[0].lineNo)
	}
	val, next, err := parseYAMLBlock(lines, 0, lines[0].indent, 0)
	if err != nil {
		return err
	}
	if next != len(lines) {
		return fmt.Errorf("yaml line %d: unexpected trailing content", lines[next].lineNo)
	}
	jsonBytes, err := json.Marshal(val)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(jsonBytes))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

func countLeadingSpaces(s string) int {
	n := 0
	for n < len(s) && (s[n] == ' ' || s[n] == '\t') {
		n++
	}
	return n
}

func stripYAMLComment(s string) string {
	var quote byte
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote == '"' {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				quote = 0
			}
			continue
		}
		if quote == '\'' {
			if c == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return s[:i]
		}
	}
	return s
}

func parseYAMLBlock(lines []yamlLine, idx, indent, depth int) (any, int, error) {
	if idx >= len(lines) {
		return nil, idx, nil
	}
	if depth > maxYAMLDepth {
		return nil, idx, fmt.Errorf("yaml line %d: nesting depth exceeds %d", lines[idx].lineNo, maxYAMLDepth)
	}
	if isSequenceItem(lines[idx].text) {
		return parseYAMLSequence(lines, idx, indent, depth+1)
	}
	return parseYAMLMap(lines, idx, indent, depth+1)
}

func isSequenceItem(text string) bool {
	return text == "-" || strings.HasPrefix(text, "- ")
}

func parseYAMLSequence(lines []yamlLine, idx, indent, depth int) ([]any, int, error) {
	if depth > maxYAMLDepth {
		return nil, idx, fmt.Errorf("yaml line %d: nesting depth exceeds %d", lines[idx].lineNo, maxYAMLDepth)
	}
	var out []any
	for idx < len(lines) {
		ln := lines[idx]
		if ln.indent < indent {
			break
		}
		if ln.indent > indent {
			return nil, idx, fmt.Errorf("yaml line %d: unexpected indentation inside sequence", ln.lineNo)
		}
		if !isSequenceItem(ln.text) {
			break
		}
		afterDash := ""
		if len(ln.text) > 1 {
			afterDash = strings.TrimSpace(ln.text[2:])
		}
		if afterDash == "" {
			idx++
			if idx < len(lines) && lines[idx].indent > indent {
				child, next, err := parseYAMLBlock(lines, idx, lines[idx].indent, depth+1)
				if err != nil {
					return nil, next, err
				}
				out = append(out, child)
				idx = next
			} else {
				out = append(out, nil)
			}
			continue
		}
		// Sequence item starts a map inline (`- use: http`), optionally continuing at itemIndent.
		if k, vStr, ok, kErr := splitYAMLKeyValue(afterDash); kErr != nil {
			return nil, idx, fmt.Errorf("yaml line %d: %w", ln.lineNo, kErr)
		} else if ok {
			itemIndent := indent + 2
			m := map[string]any{}
			if vStr == "" {
				idx++
				if idx < len(lines) && (lines[idx].indent > itemIndent || (lines[idx].indent == itemIndent && isSequenceItem(lines[idx].text))) {
					child, next, err := parseYAMLBlock(lines, idx, lines[idx].indent, depth+1)
					if err != nil {
						return nil, next, err
					}
					m[k] = child
					idx = next
				} else {
					m[k] = nil
				}
			} else {
				val, err := parseYAMLScalarOrFlow(vStr, ln.lineNo, depth+1)
				if err != nil {
					return nil, idx, err
				}
				if err := setYAMLMapValue(m, k, val, ln.lineNo); err != nil {
					return nil, idx, err
				}
				idx++
			}
			if idx < len(lines) && lines[idx].indent > indent && !isSequenceItem(lines[idx].text) {
				next, err := parseYAMLMapInto(lines, idx, lines[idx].indent, depth+1, m)
				if err != nil {
					return nil, next, err
				}
				idx = next
			}
			out = append(out, m)
			continue
		}
		val, err := parseYAMLScalarOrFlow(afterDash, ln.lineNo, depth+1)
		if err != nil {
			return nil, idx, err
		}
		out = append(out, val)
		idx++
	}
	return out, idx, nil
}

func parseYAMLMap(lines []yamlLine, idx, indent, depth int) (map[string]any, int, error) {
	out := make(map[string]any)
	next, err := parseYAMLMapInto(lines, idx, indent, depth, out)
	return out, next, err
}

func parseYAMLMapInto(lines []yamlLine, idx, indent, depth int, out map[string]any) (int, error) {
	if depth > maxYAMLDepth {
		return idx, fmt.Errorf("yaml line %d: nesting depth exceeds %d", lines[idx].lineNo, maxYAMLDepth)
	}
	for idx < len(lines) {
		ln := lines[idx]
		if ln.indent < indent {
			break
		}
		if ln.indent > indent {
			return idx, fmt.Errorf("yaml line %d: unexpected indentation", ln.lineNo)
		}
		if isSequenceItem(ln.text) {
			break
		}
		k, vStr, ok, kErr := splitYAMLKeyValue(ln.text)
		if kErr != nil {
			return idx, fmt.Errorf("yaml line %d: %w", ln.lineNo, kErr)
		}
		if !ok || k == "" {
			return idx, fmt.Errorf("yaml line %d: expected key: value mapping entry, got %q", ln.lineNo, ln.text)
		}
		if _, exists := out[k]; exists {
			return idx, fmt.Errorf("yaml line %d: duplicate key %q", ln.lineNo, k)
		}
		if vStr == "" {
			idx++
			if idx < len(lines) && (lines[idx].indent > indent || (lines[idx].indent == indent && isSequenceItem(lines[idx].text))) {
				child, next, err := parseYAMLBlock(lines, idx, lines[idx].indent, depth+1)
				if err != nil {
					return next, err
				}
				out[k] = child
				idx = next
			} else {
				out[k] = nil
			}
			continue
		}
		val, err := parseYAMLScalarOrFlow(vStr, ln.lineNo, depth+1)
		if err != nil {
			return idx, err
		}
		out[k] = val
		idx++
	}
	return idx, nil
}

func setYAMLMapValue(out map[string]any, key string, value any, lineNo int) error {
	if _, exists := out[key]; exists {
		return fmt.Errorf("yaml line %d: duplicate key %q", lineNo, key)
	}
	out[key] = value
	return nil
}

func splitYAMLKeyValue(text string) (string, string, bool, error) {
	var quote byte
	escaped := false
	for i := 0; i < len(text); i++ {
		c := text[i]
		if quote == '"' {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				quote = 0
			}
			continue
		}
		if quote == '\'' {
			if c == '\'' {
				if i+1 < len(text) && text[i+1] == '\'' {
					i++
					continue
				}
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == ':' && (i+1 == len(text) || text[i+1] == ' ') {
			k, err := unquoteYAMLKey(strings.TrimSpace(text[:i]))
			if err != nil {
				return "", "", false, err
			}
			v := ""
			if i+1 < len(text) {
				v = strings.TrimSpace(text[i+1:])
			}
			return k, v, true, nil
		}
	}
	if quote != 0 {
		return "", "", false, fmt.Errorf("unterminated quoted string")
	}
	return "", "", false, nil
}

func unquoteYAMLKey(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	if s[0] == '"' {
		uq, err := strconv.Unquote(s)
		if err != nil {
			return "", fmt.Errorf("invalid double-quoted key %s: %w", s, err)
		}
		return uq, nil
	}
	if s[0] == '\'' {
		if len(s) < 2 || s[len(s)-1] != '\'' {
			return "", fmt.Errorf("unterminated single-quoted key %s", s)
		}
		return parseSingleQuotedYAML(s, 0)
	}
	return s, nil
}

func parseYAMLScalarOrFlow(raw string, lineNo, depth int) (any, error) {
	if depth > maxYAMLDepth {
		return nil, fmt.Errorf("yaml line %d: nesting depth exceeds %d", lineNo, maxYAMLDepth)
	}
	s := strings.TrimSpace(raw)
	if s == "" || s == "null" || s == "~" {
		return nil, nil
	}
	if strings.HasPrefix(s, "{") {
		if !strings.HasSuffix(s, "}") {
			return nil, fmt.Errorf("yaml line %d: unterminated flow map", lineNo)
		}
		return parseFlowMap(s[1:len(s)-1], lineNo, depth+1)
	}
	if strings.HasPrefix(s, "[") {
		if !strings.HasSuffix(s, "]") {
			return nil, fmt.Errorf("yaml line %d: unterminated flow array", lineNo)
		}
		return parseFlowArray(s[1:len(s)-1], lineNo, depth+1)
	}
	if s[0] == '"' {
		uq, err := strconv.Unquote(s)
		if err != nil {
			return nil, fmt.Errorf("yaml line %d: invalid double-quoted string: %w", lineNo, err)
		}
		return uq, nil
	}
	if s[0] == '\'' {
		if len(s) < 2 || s[len(s)-1] != '\'' {
			return nil, fmt.Errorf("yaml line %d: unterminated single-quoted string", lineNo)
		}
		return parseSingleQuotedYAML(s, lineNo)
	}
	switch strings.ToLower(s) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	if iv, err := strconv.ParseInt(s, 10, 64); err == nil {
		return iv, nil
	}
	// Only coerce floats when explicit decimal/exponent notation is present so large numeric IDs/keys stay exact strings.
	if strings.ContainsAny(s, ".eE") {
		if fv, err := strconv.ParseFloat(s, 64); err == nil {
			return fv, nil
		}
	}
	return s, nil
}

func parseSingleQuotedYAML(s string, lineNo int) (string, error) {
	var b strings.Builder
	for i := 1; i < len(s)-1; i++ {
		if s[i] == '\'' {
			if i+1 < len(s)-1 && s[i+1] == '\'' {
				b.WriteByte('\'')
				i++
				continue
			}
			return "", fmt.Errorf("yaml line %d: unexpected trailing characters after single-quoted string", lineNo)
		}
		b.WriteByte(s[i])
	}
	return b.String(), nil
}

func splitFlowItems(inner string) ([]string, error) {
	inner = strings.TrimSpace(inner)
	if inner == "" {
		return nil, nil
	}
	var parts []string
	var quote byte
	escaped := false
	depthBrace, depthBracket := 0, 0
	start := 0
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if quote == '"' {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				quote = 0
			}
			continue
		}
		if quote == '\'' {
			if c == '\'' {
				if i+1 < len(inner) && inner[i+1] == '\'' {
					i++
					continue
				}
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '{':
			depthBrace++
		case '}':
			depthBrace--
			if depthBrace < 0 {
				return nil, fmt.Errorf("unexpected closing brace in flow collection")
			}
		case '[':
			depthBracket++
		case ']':
			depthBracket--
			if depthBracket < 0 {
				return nil, fmt.Errorf("unexpected closing bracket in flow collection")
			}
		case ',':
			if depthBrace == 0 && depthBracket == 0 {
				p := strings.TrimSpace(inner[start:i])
				if p == "" {
					return nil, fmt.Errorf("empty element in flow collection")
				}
				parts = append(parts, p)
				start = i + 1
			}
		}
	}
	if quote != 0 || depthBrace != 0 || depthBracket != 0 {
		return nil, fmt.Errorf("unterminated flow collection")
	}
	if tail := strings.TrimSpace(inner[start:]); tail != "" {
		parts = append(parts, tail)
	}
	return parts, nil
}

func parseFlowArray(inner string, lineNo, depth int) ([]any, error) {
	items, err := splitFlowItems(inner)
	if err != nil {
		return nil, fmt.Errorf("yaml line %d: %w", lineNo, err)
	}
	out := make([]any, 0, len(items))
	for _, it := range items {
		v, err := parseYAMLScalarOrFlow(it, lineNo, depth+1)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func parseFlowMap(inner string, lineNo, depth int) (map[string]any, error) {
	items, err := splitFlowItems(inner)
	if err != nil {
		return nil, fmt.Errorf("yaml line %d: %w", lineNo, err)
	}
	out := make(map[string]any, len(items))
	for _, it := range items {
		k, vStr, ok, kErr := splitYAMLKeyValue(it)
		if kErr != nil {
			return nil, fmt.Errorf("yaml line %d: %w", lineNo, kErr)
		}
		if !ok || k == "" {
			return nil, fmt.Errorf("yaml line %d: invalid flow map entry %q", lineNo, it)
		}
		v, err := parseYAMLScalarOrFlow(vStr, lineNo, depth+1)
		if err != nil {
			return nil, err
		}
		if err := setYAMLMapValue(out, k, v, lineNo); err != nil {
			return nil, err
		}
	}
	return out, nil
}
