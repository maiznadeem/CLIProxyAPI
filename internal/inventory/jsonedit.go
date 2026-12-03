package inventory

import (
	"errors"
	"strings"

	"github.com/MoeForge/moego/json"
)

// A small span-based JSON editor. Edits splice the original text, so key
// order, indentation, line endings and every untouched byte stay as they were.

var errBadJSON = errors.New("invalid json")

type jsonMember struct {
	key                      string
	start                    int // first byte of the key's opening quote
	keyEnd, valStart, valEnd int
}

type jsonScan struct {
	s string
}

func (p *jsonScan) ws(i int) int {
	for i < len(p.s) && (p.s[i] == ' ' || p.s[i] == '\t' || p.s[i] == '\n' || p.s[i] == '\r') {
		i++
	}
	return i
}

// str returns the end (exclusive) of the string starting at i.
func (p *jsonScan) str(i int) (int, error) {
	if i >= len(p.s) || p.s[i] != '"' {
		return 0, errBadJSON
	}
	for j := i + 1; j < len(p.s); j++ {
		switch p.s[j] {
		case '\\':
			j++
		case '"':
			return j + 1, nil
		}
	}
	return 0, errBadJSON
}

// value returns the end (exclusive) of the value starting at i.
func (p *jsonScan) value(i int) (int, error) {
	if i >= len(p.s) {
		return 0, errBadJSON
	}
	switch c := p.s[i]; c {
	case '"':
		return p.str(i)
	case '{', '[':
		depth := 0
		for j := i; j < len(p.s); j++ {
			switch p.s[j] {
			case '"':
				e, err := p.str(j)
				if err != nil {
					return 0, err
				}
				j = e - 1
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return j + 1, nil
				}
			}
		}
		return 0, errBadJSON
	default:
		j := i
		for j < len(p.s) && !strings.ContainsRune(" \t\r\n,}]", rune(p.s[j])) {
			j++
		}
		if j == i {
			return 0, errBadJSON
		}
		return j, nil
	}
}

// members lists the members of the object starting at i (which must be '{').
func (p *jsonScan) members(i int) ([]jsonMember, int, error) {
	if i >= len(p.s) || p.s[i] != '{' {
		return nil, 0, errBadJSON
	}
	var out []jsonMember
	j := p.ws(i + 1)
	if j < len(p.s) && p.s[j] == '}' {
		return out, j + 1, nil
	}
	for {
		ke, err := p.str(j)
		if err != nil {
			return nil, 0, err
		}
		var key string
		if err := json.Unmarshal([]byte(p.s[j:ke]), &key); err != nil {
			return nil, 0, errBadJSON
		}
		c := p.ws(ke)
		if c >= len(p.s) || p.s[c] != ':' {
			return nil, 0, errBadJSON
		}
		vs := p.ws(c + 1)
		ve, err := p.value(vs)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, jsonMember{key: key, start: j, keyEnd: ke, valStart: vs, valEnd: ve})
		j = p.ws(ve)
		if j >= len(p.s) {
			return nil, 0, errBadJSON
		}
		if p.s[j] == '}' {
			return out, j + 1, nil
		}
		if p.s[j] != ',' {
			return nil, 0, errBadJSON
		}
		j = p.ws(j + 1)
	}
}

// root returns the offset of the top-level value, skipping a BOM.
func (p *jsonScan) root() int {
	i := 0
	if strings.HasPrefix(p.s, bomMark) {
		i = len(bomMark)
	}
	return p.ws(i)
}

// find walks path through nested objects and returns the object holding the
// last key (its start offset) and the member, if present.
func (p *jsonScan) find(path []string) (objStart int, m *jsonMember, err error) {
	obj := p.root()
	for depth, key := range path {
		ms, _, err := p.members(obj)
		if err != nil {
			return 0, nil, err
		}
		var hit *jsonMember
		for k := range ms {
			if ms[k].key == key {
				hit = &ms[k]
			}
		}
		if depth == len(path)-1 {
			return obj, hit, nil
		}
		if hit == nil {
			return obj, nil, errMissingParent{depth}
		}
		if p.s[hit.valStart] != '{' {
			return 0, nil, errBadJSON
		}
		obj = hit.valStart
	}
	return 0, nil, errBadJSON
}

type errMissingParent struct{ depth int }

func (errMissingParent) Error() string { return "missing parent object" }

func (p *jsonScan) newline() string {
	if strings.Contains(p.s, "\r\n") {
		return "\r\n"
	}
	return "\n"
}

// lineIndent is the leading whitespace of the line holding offset i.
func (p *jsonScan) lineIndent(i int) string {
	ls := strings.LastIndexByte(p.s[:i], '\n') + 1
	e := ls
	for e < len(p.s) && (p.s[e] == ' ' || p.s[e] == '\t') {
		e++
	}
	return p.s[ls:e]
}

// jsonGet returns the raw text of the value at path, or "" when absent.
func jsonGet(doc string, path ...string) string {
	p := &jsonScan{s: doc}
	_, m, err := p.find(path)
	if err != nil || m == nil {
		return ""
	}
	return doc[m.valStart:m.valEnd]
}

// jsonSet sets path to the raw JSON value, creating missing parent objects.
func jsonSet(doc string, path []string, raw string) (string, error) {
	if strings.TrimSpace(doc) == "" {
		doc = "{}\n"
	}
	p := &jsonScan{s: doc}
	obj, m, err := p.find(path)
	var mp errMissingParent
	if errors.As(err, &mp) {
		// Create the missing parent, then retry.
		doc, err = jsonSet(doc, path[:mp.depth+1], "{}")
		if err != nil {
			return "", err
		}
		return jsonSet(doc, path, raw)
	}
	if err != nil {
		return "", err
	}
	if m != nil {
		return doc[:m.valStart] + raw + doc[m.valEnd:], nil
	}
	key, _ := json.Marshal(path[len(path)-1])
	ms, end, err := p.members(obj)
	if err != nil {
		return "", err
	}
	if len(ms) > 0 {
		last := ms[len(ms)-1]
		lead := doc[strings.LastIndexAny(doc[:last.start], ",{")+1 : last.start]
		sep := doc[last.keyEnd:last.valStart]
		ins := "," + lead + string(key) + sep + raw
		return doc[:last.valEnd] + ins + doc[last.valEnd:], nil
	}
	// Empty object: open it onto its own lines.
	nl, ind := p.newline(), p.lineIndent(obj)
	body := "{" + nl + ind + "  " + string(key) + ": " + raw + nl + ind + "}"
	return doc[:obj] + body + doc[end:], nil
}

// jsonDelete removes the member at path; a missing member is not an error.
func jsonDelete(doc string, path []string) (string, error) {
	p := &jsonScan{s: doc}
	obj, m, err := p.find(path)
	if _, ok := err.(errMissingParent); ok {
		return doc, nil
	}
	if err != nil {
		return "", err
	}
	if m == nil {
		return doc, nil
	}
	ms, end, err := p.members(obj)
	if err != nil {
		return "", err
	}
	idx := 0
	for k := range ms {
		if ms[k].start == m.start {
			idx = k
		}
	}
	switch {
	case len(ms) == 1:
		return doc[:obj] + "{}" + doc[end:], nil
	case idx > 0:
		return doc[:ms[idx-1].valEnd] + doc[m.valEnd:], nil
	default:
		return doc[:m.start] + doc[ms[1].start:], nil
	}
}

// maskJSON replaces secret-looking string values with "[redacted]" for
// display. A string is masked when it sits under an env or headers object,
// when its key (or, inside an array, the array's key) matches the secret
// pattern, or when the value itself reads like a credential or a URL carrying
// credentials. "off" and "" are left alone.
func maskJSON(doc string) string {
	p := &jsonScan{s: doc}
	var b strings.Builder
	last := 0
	var walk func(i int, key string, hidden bool) int
	walk = func(i int, key string, hidden bool) int {
		end, err := p.value(i)
		if err != nil {
			return len(doc)
		}
		switch doc[i] {
		case '{':
			ms, _, err := p.members(i)
			if err != nil {
				return end
			}
			for _, m := range ms {
				walk(m.valStart, m.key, hidden || secretParents[strings.ToLower(key)])
			}
		case '[':
			j := p.ws(i + 1)
			for j < end-1 {
				e := walk(j, key, hidden)
				j = p.ws(e)
				if j < len(doc) && doc[j] == ',' {
					j = p.ws(j + 1)
				} else {
					break
				}
			}
		case '"':
			var v string
			if json.Unmarshal([]byte(doc[i:end]), &v) == nil && v != "" && (hidden || secretValue(key, v)) {
				b.WriteString(doc[last:i])
				b.WriteString(`"` + redacted + `"`)
				last = end
			}
		}
		return end
	}
	walk(p.root(), "", false)
	b.WriteString(doc[last:])
	return b.String()
}

var secretParents = map[string]bool{"env": true, "environment": true, "headers": true, "http_headers": true, "env_http_headers": true}

func secretValue(key, v string) bool {
	if v == "" || v == "off" || v == "on" {
		return false
	}
	if secretRe.MatchString(key) || looksOpaque(v) {
		return true
	}
	if strings.Contains(v, "://") {
		_, changed := sanitizeURL(v)
		return changed
	}
	if k, val, ok := strings.Cut(v, "="); ok && (secretRe.MatchString(k) || looksOpaque(val)) {
		return true
	}
	return false
}

// maskText masks secret-looking words in free text such as CLI output.
func maskText(s string) string {
	return wordRe.ReplaceAllStringFunc(s, func(w string) string {
		if strings.Contains(w, "://") {
			c, _ := sanitizeURL(w)
			return c
		}
		if k, v, ok := strings.Cut(w, "="); ok && (secretRe.MatchString(k) || looksOpaque(v)) {
			return k + "=" + redacted
		}
		if looksOpaque(w) {
			return redacted
		}
		return w
	})
}
