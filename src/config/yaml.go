package config

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ExpandPath expands a leading "~" or "~/" to the current user's home directory.
func ExpandPath(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home dir: %w", err)
		}
		if p == "~" {
			return home, nil
		}
		return filepath.Join(home, p[2:]), nil
	}
	return p, nil
}

func clampPartSizeMiB(mib int64) int64 {
	if mib <= 0 {
		return 16
	}
	if mib < 5 {
		return 5
	}
	if mib > 5120 {
		return 5120
	}
	return mib
}

type yamlLine struct {
	num    int
	indent int
	text   string
}

// ParseYAML parses a clean subset of YAML (nested maps, sequences of maps/scalars,
// quoted/unquoted strings, booleans, int64s, and '#' comments) into map[string]any.
func ParseYAML(data []byte) (map[string]any, error) {
	rawLines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	lines := make([]yamlLine, 0, len(rawLines))
	for idx, raw := range rawLines {
		lineNum := idx + 1
		stripped, err := stripYAMLComment(raw, lineNum)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(stripped) == "" {
			continue
		}
		indent := 0
		for i := 0; i < len(stripped); i++ {
			if stripped[i] == ' ' {
				indent++
			} else if stripped[i] == '\t' {
				return nil, fmt.Errorf("yaml line %d: tabs are not allowed for indentation", lineNum)
			} else {
				break
			}
		}
		text := strings.TrimSpace(stripped[indent:])
		if text == "---" || text == "..." {
			continue
		}
		lines = append(lines, yamlLine{num: lineNum, indent: indent, text: text})
	}

	if len(lines) == 0 {
		return map[string]any{}, nil
	}
	if strings.HasPrefix(lines[0].text, "- ") || lines[0].text == "-" {
		return nil, fmt.Errorf("yaml line %d: top-level document must be a mapping", lines[0].num)
	}
	val, next, err := parseYAMLMapping(lines, 0, lines[0].indent)
	if err != nil {
		return nil, err
	}
	if next < len(lines) {
		return nil, fmt.Errorf("yaml line %d: unexpected indentation %d", lines[next].num, lines[next].indent)
	}
	return val, nil
}

func parseYAMLBlock(lines []yamlLine, idx, minIndent int) (any, int, error) {
	if idx >= len(lines) || lines[idx].indent < minIndent {
		return map[string]any{}, idx, nil
	}
	indent := lines[idx].indent
	if lines[idx].text == "-" || strings.HasPrefix(lines[idx].text, "- ") {
		return parseYAMLSequence(lines, idx, indent)
	}
	return parseYAMLMapping(lines, idx, indent)
}

func parseYAMLMapping(lines []yamlLine, idx, baseIndent int) (map[string]any, int, error) {
	out := make(map[string]any)
	for idx < len(lines) {
		ln := lines[idx]
		if ln.indent < baseIndent {
			break
		}
		if ln.indent > baseIndent {
			return nil, idx, fmt.Errorf("yaml line %d: unexpected indentation %d (expected %d)", ln.num, ln.indent, baseIndent)
		}
		if ln.text == "-" || strings.HasPrefix(ln.text, "- ") {
			break
		}
		key, valPart, ok, err := splitKeyValue(ln.text, ln.num)
		if err != nil {
			return nil, idx, err
		}
		if !ok {
			return nil, idx, fmt.Errorf("yaml line %d: expected key: value mapping", ln.num)
		}
		idx++
		if valPart == "" {
			if idx < len(lines) && lines[idx].indent > baseIndent {
				child, nextIdx, err := parseYAMLBlock(lines, idx, baseIndent+1)
				if err != nil {
					return nil, nextIdx, err
				}
				out[key] = child
				idx = nextIdx
			} else {
				out[key] = map[string]any{}
			}
		} else {
			scalar, err := parseYAMLScalar(valPart, ln.num)
			if err != nil {
				return nil, idx, err
			}
			out[key] = scalar
		}
	}
	return out, idx, nil
}

func parseYAMLSequence(lines []yamlLine, idx, baseIndent int) ([]any, int, error) {
	var out []any
	for idx < len(lines) {
		ln := lines[idx]
		if ln.indent < baseIndent {
			break
		}
		if ln.indent > baseIndent {
			return nil, idx, fmt.Errorf("yaml line %d: unexpected sequence indentation %d (expected %d)", ln.num, ln.indent, baseIndent)
		}
		if ln.text != "-" && !strings.HasPrefix(ln.text, "- ") {
			break
		}
		rest := ""
		if len(ln.text) > 2 {
			rest = strings.TrimSpace(ln.text[2:])
		}
		idx++
		if rest == "" {
			if idx < len(lines) && lines[idx].indent > baseIndent {
				child, nextIdx, err := parseYAMLBlock(lines, idx, baseIndent+1)
				if err != nil {
					return nil, nextIdx, err
				}
				out = append(out, child)
				idx = nextIdx
			} else {
				out = append(out, nil)
			}
			continue
		}

		// Check if "- key: val" starts an inline mapping item.
		key, valPart, isKV, err := splitKeyValue(rest, ln.num)
		if err != nil {
			return nil, idx, err
		}
		if !isKV {
			scalar, err := parseYAMLScalar(rest, ln.num)
			if err != nil {
				return nil, idx, err
			}
			out = append(out, scalar)
			continue
		}

		item := make(map[string]any)
		// Determine expected indent for sibling keys of this list item (typically baseIndent + 2).
		itemIndent := baseIndent + 2
		if idx < len(lines) && lines[idx].indent > baseIndent {
			itemIndent = lines[idx].indent
		}
		if valPart == "" {
			if idx < len(lines) && lines[idx].indent > itemIndent {
				child, nextIdx, err := parseYAMLBlock(lines, idx, itemIndent+1)
				if err != nil {
					return nil, nextIdx, err
				}
				item[key] = child
				idx = nextIdx
			} else {
				item[key] = map[string]any{}
			}
		} else {
			scalar, err := parseYAMLScalar(valPart, ln.num)
			if err != nil {
				return nil, idx, err
			}
			item[key] = scalar
		}

		if idx < len(lines) && lines[idx].indent >= itemIndent && !(lines[idx].indent == baseIndent && (lines[idx].text == "-" || strings.HasPrefix(lines[idx].text, "- "))) {
			more, nextIdx, err := parseYAMLMapping(lines, idx, itemIndent)
			if err != nil {
				return nil, nextIdx, err
			}
			maps.Copy(item, more)
			idx = nextIdx
		}
		out = append(out, item)
	}
	return out, idx, nil
}

func stripYAMLComment(line string, lineNum int) (string, error) {
	inSingle := false
	inDouble := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if inDouble {
			if c == '\\' {
				i++
				continue
			}
			if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				if i+1 < len(line) && line[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '#':
			if i == 0 || line[i-1] == ' ' || line[i-1] == '\t' {
				return strings.TrimRight(line[:i], " \t"), nil
			}
		}
	}
	if inDouble || inSingle {
		return "", fmt.Errorf("yaml line %d: unclosed quoted string", lineNum)
	}
	return strings.TrimRight(line, " \t"), nil
}

func splitKeyValue(text string, lineNum int) (string, string, bool, error) {
	inSingle := false
	inDouble := false
	colonIdx := -1
	for i := 0; i < len(text); i++ {
		c := text[i]
		if inDouble {
			if c == '\\' {
				i++
				continue
			}
			if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				if i+1 < len(text) && text[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		if c == '"' {
			inDouble = true
		} else if c == '\'' {
			inSingle = true
		} else if c == ':' && (i+1 == len(text) || text[i+1] == ' ') {
			colonIdx = i
			break
		}
	}
	if colonIdx <= 0 {
		return "", "", false, nil
	}
	rawKey := strings.TrimSpace(text[:colonIdx])
	keyVal, err := parseYAMLScalar(rawKey, lineNum)
	if err != nil {
		return "", "", false, err
	}
	keyStr := fmt.Sprintf("%v", keyVal)
	valPart := strings.TrimSpace(text[colonIdx+1:])
	return keyStr, valPart, true, nil
}

func parseYAMLScalar(raw string, lineNum int) (any, error) {
	if raw == "[]" {
		return []any{}, nil
	}
	if raw == "{}" {
		return map[string]any{}, nil
	}
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		s, err := strconv.Unquote(raw)
		if err != nil {
			return nil, fmt.Errorf("yaml line %d: invalid double-quoted string: %w", lineNum, err)
		}
		return s, nil
	}
	if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' {
		inner := raw[1 : len(raw)-1]
		return strings.ReplaceAll(inner, "''", "'"), nil
	}
	switch strings.ToLower(raw) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	case "null", "~":
		return "", nil
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return n, nil
	}
	return raw, nil
}

// Helper extractors for strongly-typed config loaders.

func getMap(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	if sub, ok := m[key].(map[string]any); ok {
		return sub
	}
	return nil
}

func getString(m map[string]any, key string, def string) string {
	if m == nil {
		return def
	}
	v, ok := m[key]
	if !ok || v == nil {
		return def
	}
	switch t := v.(type) {
	case string:
		return t
	default:
		return fmt.Sprintf("%v", t)
	}
}

type yamlCollector struct {
	err error
}

func (yc *yamlCollector) boolVal(m map[string]any, key string, def bool) bool {
	if yc.err != nil || m == nil {
		return def
	}
	v, ok := m[key]
	if !ok || v == nil {
		return def
	}
	b, ok := v.(bool)
	if !ok {
		yc.err = fmt.Errorf("config key %q must be unquoted boolean true/false, got %T (%v)", key, v, v)
		return def
	}
	return b
}

func (yc *yamlCollector) int64Val(m map[string]any, key string, def int64) int64 {
	if yc.err != nil || m == nil {
		return def
	}
	v, ok := m[key]
	if !ok || v == nil {
		return def
	}
	switch t := v.(type) {
	case int64:
		return t
	case int:
		return int64(t)
	default:
		yc.err = fmt.Errorf("config key %q must be an integer, got %T (%v)", key, v, v)
		return def
	}
}

func (yc *yamlCollector) intVal(m map[string]any, key string, def int) int {
	return int(yc.int64Val(m, key, int64(def)))
}
