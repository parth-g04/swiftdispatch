// Package yamlite parses the small YAML subset used by scenarios/*.yaml:
// block maps, block lists (of scalars or maps), flow lists of scalars
// ([1, 2, 3]), quoted/unquoted scalars and # comments. It decodes into Go
// structs through encoding/json tags, so no third-party YAML library is
// needed.
package yamlite

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

type line struct {
	indent int
	text   string
	num    int
}

// Unmarshal parses YAML into v (a pointer to a struct with json tags).
func Unmarshal(data []byte, v any) error {
	val, err := Parse(data)
	if err != nil {
		return err
	}
	b, err := json.Marshal(val)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// Parse returns map[string]any / []any / string / float64 / bool / nil.
func Parse(data []byte) (any, error) {
	var lines []line
	for i, raw := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		if strings.Contains(raw, "\t") && strings.TrimLeft(raw, " \t") != strings.TrimLeft(raw, " ") {
			return nil, fmt.Errorf("yaml line %d: tabs are not allowed for indentation", i+1)
		}
		text := stripComment(raw)
		if strings.TrimSpace(text) == "" || strings.TrimSpace(text) == "---" {
			continue
		}
		ind := len(text) - len(strings.TrimLeft(text, " "))
		lines = append(lines, line{indent: ind, text: strings.TrimSpace(text), num: i + 1})
	}
	if len(lines) == 0 {
		return map[string]any{}, nil
	}
	p := &parser{lines: lines}
	v, err := p.block(lines[0].indent)
	if err != nil {
		return nil, err
	}
	if p.i < len(p.lines) {
		return nil, fmt.Errorf("yaml line %d: unexpected indentation", p.lines[p.i].num)
	}
	return v, nil
}

func stripComment(s string) string {
	inS, inD := false, false
	for i, c := range s {
		switch c {
		case '\'':
			if !inD {
				inS = !inS
			}
		case '"':
			if !inS {
				inD = !inD
			}
		case '#':
			if !inS && !inD && (i == 0 || s[i-1] == ' ') {
				return strings.TrimRight(s[:i], " ")
			}
		}
	}
	return strings.TrimRight(s, " ")
}

type parser struct {
	lines []line
	i     int
}

func (p *parser) block(indent int) (any, error) {
	if p.i >= len(p.lines) {
		return nil, nil
	}
	if isListItem(p.lines[p.i].text) {
		return p.list(indent)
	}
	return p.mapping(indent)
}

func isListItem(t string) bool { return t == "-" || strings.HasPrefix(t, "- ") }

// splitKey finds "key: value" or "key:" outside quotes.
func splitKey(t string) (key, rest string, ok bool) {
	inS, inD := false, false
	for i := 0; i < len(t); i++ {
		switch t[i] {
		case '\'':
			if !inD {
				inS = !inS
			}
		case '"':
			if !inS {
				inD = !inD
			}
		case ':':
			if !inS && !inD && (i == len(t)-1 || t[i+1] == ' ') {
				return unquote(strings.TrimSpace(t[:i])), strings.TrimSpace(t[i+1:]), true
			}
		}
	}
	return "", "", false
}

func (p *parser) mapping(indent int) (any, error) {
	out := map[string]any{}
	for p.i < len(p.lines) {
		ln := p.lines[p.i]
		if ln.indent < indent {
			break
		}
		if ln.indent > indent {
			return nil, fmt.Errorf("yaml line %d: unexpected indentation", ln.num)
		}
		if isListItem(ln.text) {
			return nil, fmt.Errorf("yaml line %d: list item inside a map", ln.num)
		}
		key, rest, ok := splitKey(ln.text)
		if !ok {
			return nil, fmt.Errorf("yaml line %d: expected 'key: value'", ln.num)
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("yaml line %d: duplicate key %q", ln.num, key)
		}
		p.i++
		if rest != "" {
			v, err := scalarOrFlow(rest)
			if err != nil {
				return nil, fmt.Errorf("yaml line %d: %w", ln.num, err)
			}
			out[key] = v
			continue
		}
		// nested block (or null)
		if p.i < len(p.lines) && (p.lines[p.i].indent > indent || p.lines[p.i].indent == indent && isListItem(p.lines[p.i].text)) {
			v, err := p.block(p.lines[p.i].indent)
			if err != nil {
				return nil, err
			}
			out[key] = v
		} else {
			out[key] = nil
		}
	}
	return out, nil
}

func (p *parser) list(indent int) (any, error) {
	out := []any{}
	for p.i < len(p.lines) {
		ln := p.lines[p.i]
		if ln.indent < indent || !isListItem(ln.text) || ln.indent > indent {
			if ln.indent > indent {
				return nil, fmt.Errorf("yaml line %d: unexpected indentation", ln.num)
			}
			break
		}
		content := strings.TrimSpace(strings.TrimPrefix(ln.text, "-"))
		if content == "" {
			p.i++
			if p.i < len(p.lines) && p.lines[p.i].indent > indent {
				v, err := p.block(p.lines[p.i].indent)
				if err != nil {
					return nil, err
				}
				out = append(out, v)
			} else {
				out = append(out, nil)
			}
			continue
		}
		if _, _, isMap := splitKey(content); isMap && !strings.HasPrefix(content, "[") && !strings.HasPrefix(content, "\"") {
			// "- key: v" starts a map whose keys sit at indent+2
			childIndent := ln.indent + (len(ln.text) - len(strings.TrimLeft(strings.TrimPrefix(ln.text, "-"), " ")))
			p.lines[p.i] = line{indent: childIndent, text: content, num: ln.num}
			v, err := p.mapping(childIndent)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
			continue
		}
		v, err := scalarOrFlow(content)
		if err != nil {
			return nil, fmt.Errorf("yaml line %d: %w", ln.num, err)
		}
		out = append(out, v)
		p.i++
	}
	return out, nil
}

func scalarOrFlow(s string) (any, error) {
	if strings.HasPrefix(s, "[") {
		if !strings.HasSuffix(s, "]") {
			return nil, fmt.Errorf("unterminated flow list %q", s)
		}
		inner := strings.TrimSpace(s[1 : len(s)-1])
		out := []any{}
		if inner == "" {
			return out, nil
		}
		for _, part := range strings.Split(inner, ",") {
			out = append(out, scalar(strings.TrimSpace(part)))
		}
		return out, nil
	}
	if strings.HasPrefix(s, "{") {
		return nil, fmt.Errorf("flow maps are not supported: %q", s)
	}
	return scalar(s), nil
}

func unquote(s string) string {
	if len(s) >= 2 && (s[0] == '"' && s[len(s)-1] == '"' || s[0] == '\'' && s[len(s)-1] == '\'') {
		if s[0] == '"' {
			if u, err := strconv.Unquote(s); err == nil {
				return u
			}
		}
		return s[1 : len(s)-1]
	}
	return s
}

func scalar(s string) any {
	switch s {
	case "true", "True", "TRUE":
		return true
	case "false", "False", "FALSE":
		return false
	case "null", "~", "Null", "NULL":
		return nil
	}
	if len(s) > 0 && (s[0] == '"' || s[0] == '\'') {
		return unquote(s)
	}
	if f, err := strconv.ParseFloat(strings.ReplaceAll(s, "_", ""), 64); err == nil {
		return f
	}
	return s
}
