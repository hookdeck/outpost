package safejmespath

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"

	"github.com/jmespath/go-jmespath"
)

// node is a trie of the paths a template reads from the data.
type node struct {
	// terminal: a path ends here, so the whole value is needed (and any
	// deeper path under it is covered).
	terminal bool
	fields   map[string]*node
	indexes  map[int]*node
}

func (n *node) insert(steps []pathStep) {
	for _, s := range steps {
		if n.terminal {
			return
		}
		var child *node
		if s.isIndex {
			if n.indexes == nil {
				n.indexes = map[int]*node{}
			}
			if child = n.indexes[s.index]; child == nil {
				child = &node{}
				n.indexes[s.index] = child
			}
		} else {
			if n.fields == nil {
				n.fields = map[string]*node{}
			}
			if child = n.fields[s.field]; child == nil {
				child = &node{}
				n.fields[s.field] = child
			}
		}
		n = child
	}
	n.terminal, n.fields, n.indexes = true, nil, nil
}

// Template is a compiled, accepted template.
type Template struct {
	*jmespath.JMESPath
	// ReadsData reports whether the template reads anything from the data.
	ReadsData bool
	// paths is what the template reads from the data. A terminal root means the
	// data is decoded whole: the template reads all of it, or a negative index
	// into it.
	paths *node
}

// Compile is Check followed by jmespath.Compile. dataKey is the field of the
// input that holds the event data, or "" when the input is the data itself.
func Compile(expression, dataKey string) (*Template, error) {
	c, err := check(expression)
	if err != nil {
		return nil, err
	}
	compiled, err := jmespath.Compile(expression)
	if err != nil {
		return nil, err
	}
	paths := &node{}
	for _, p := range c.paths {
		if dataKey != "" {
			if p[0].isIndex || p[0].field != dataKey {
				continue
			}
			p = p[1:]
		}
		// A negative index counts from the end of the array, which is only
		// known after reading all of it: the data is decoded whole.
		if hasNegativeIndex(p) {
			paths = &node{terminal: true}
			break
		}
		paths.insert(p)
	}
	// Indexes on the root read nothing: the data is an object.
	readsData := paths.terminal || len(paths.fields) > 0
	return &Template{JMESPath: compiled, ReadsData: readsData, paths: paths}, nil
}

func hasNegativeIndex(steps []pathStep) bool {
	for _, s := range steps {
		if s.isIndex && s.index < 0 {
			return true
		}
	}
	return false
}

var errNotObject = errors.New("data is not a JSON object")

// ParseData decodes the event data (raw JSON) as encoding/json would, but only
// the values the template reads; the rest is skipped. The data must be a JSON
// object or null, and empty data reads as an empty object.
func (t *Template) ParseData(data []byte) (map[string]any, error) {
	if len(data) == 0 {
		return map[string]any{}, nil
	}
	if t.paths.terminal {
		var m map[string]any
		if err := json.Unmarshal(data, &m); err != nil {
			return nil, err
		}
		if m == nil {
			m = map[string]any{}
		}
		return m, nil
	}

	x := &extractor{d: newDecoder(data)}
	var m map[string]any
	switch x.d.PeekKind() {
	case '{':
		var err error
		if m, err = x.object(t.paths); err != nil {
			return nil, err
		}
	case 'n':
		if err := x.d.SkipValue(); err != nil {
			return nil, err
		}
		m = map[string]any{}
	default:
		// A syntax error is reported as such, anything else is a value of
		// the wrong type.
		if _, err := x.d.ReadToken(); err != nil {
			return nil, err
		}
		return nil, errNotObject
	}
	// A second value, or garbage, after the first is an error.
	if _, err := x.d.ReadToken(); err != io.EOF {
		if err == nil {
			err = errors.New("unexpected data after the top-level value")
		}
		return nil, err
	}
	return m, nil
}

// newDecoder reads like encoding/json does: names may repeat (the last one
// wins) and invalid UTF-8 is accepted. The buffer is read in place, not copied.
func newDecoder(data []byte) *jsontext.Decoder {
	return jsontext.NewDecoder(bytes.NewBuffer(data), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
}

// extractor decodes the values of a trie in one pass over the data.
type extractor struct {
	d *jsontext.Decoder
}

// value reads the value at the current position. ok is false when the value
// isn't the type the trie reads (an object for fields, an array for indexes);
// the caller leaves it out, which evaluates like a missing field.
func (x *extractor) value(n *node) (v any, ok bool, err error) {
	if n.terminal {
		raw, err := x.d.ReadValue()
		if err != nil {
			return nil, false, err
		}
		// The value is decoded as encoding/json would decode it in place.
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, false, err
		}
		return v, true, nil
	}
	switch x.d.PeekKind() {
	case '{':
		if len(n.fields) > 0 {
			m, err := x.object(n)
			return m, err == nil, err
		}
	case '[':
		if len(n.indexes) > 0 {
			s, err := x.array(n)
			return s, err == nil, err
		}
	}
	return nil, false, x.d.SkipValue()
}

func (x *extractor) object(n *node) (map[string]any, error) {
	if _, err := x.d.ReadToken(); err != nil {
		return nil, err
	}
	m := map[string]any{}
	for x.d.PeekKind() != '}' {
		tok, err := x.d.ReadToken()
		if err != nil {
			return nil, err
		}
		key := tok.String()
		child := n.fields[key]
		if child == nil {
			if err := x.d.SkipValue(); err != nil {
				return nil, err
			}
			continue
		}
		v, ok, err := x.value(child)
		if err != nil {
			return nil, err
		}
		// A repeated name replaces the earlier value, whatever it was.
		if ok {
			m[key] = v
		} else {
			delete(m, key)
		}
	}
	_, err := x.d.ReadToken()
	return m, err
}

// array builds a sparse slice: elements nothing reads stay nil. It grows only
// to the last element that is read, never to an index the data does not reach.
func (x *extractor) array(n *node) ([]any, error) {
	if _, err := x.d.ReadToken(); err != nil {
		return nil, err
	}
	var out []any
	for pos := 0; x.d.PeekKind() != ']'; pos++ {
		child := n.indexes[pos]
		if child == nil {
			if err := x.d.SkipValue(); err != nil {
				return nil, err
			}
			continue
		}
		v, ok, err := x.value(child)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if pos >= len(out) {
			out = append(out, make([]any, pos+1-len(out))...)
		}
		out[pos] = v
	}
	_, err := x.d.ReadToken()
	return out, err
}
