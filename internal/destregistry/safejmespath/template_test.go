package safejmespath

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jmespath/go-jmespath"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testTemplate evaluates as the providers do: the data is parsed only when the
// template reads it, then searched with the other fields next to dataKey.
type testTemplate struct {
	*Template
	dataKey string
}

func newTestTemplate(expression, dataKey string) (*testTemplate, error) {
	compiled, err := Compile(expression, dataKey)
	if err != nil {
		return nil, err
	}
	return &testTemplate{compiled, dataKey}, nil
}

func (t *testTemplate) Search(fields map[string]any, data []byte) (any, error) {
	var parsed map[string]any
	if t.ReadsData {
		var err error
		if parsed, err = t.ParseData(data); err != nil {
			return nil, err
		}
	}
	input := parsed
	if t.dataKey != "" {
		input = make(map[string]any, len(fields)+1)
		for k, v := range fields {
			input[k] = v
		}
		if parsed != nil {
			input[t.dataKey] = parsed
		}
	}
	return t.JMESPath.Search(input)
}

// reference is the evaluation Template replaces: decode all of the data, then
// search.
func reference(expression, dataKey string, fields map[string]any, data []byte) (any, error) {
	compiled, err := jmespath.Compile(expression)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if len(data) > 0 {
		if err := json.Unmarshal(data, &m); err != nil {
			return nil, err
		}
	}
	if m == nil {
		m = map[string]any{}
	}
	if dataKey == "" {
		return compiled.Search(m)
	}
	input := map[string]any{dataKey: m}
	for k, v := range fields {
		input[k] = v
	}
	return compiled.Search(input)
}

// testFields are the input fields next to the data, as providers pass them.
var testFields = map[string]any{"metadata": map[string]any{"x": "mx"}, "time": map[string]any{"year": "2026"}}

// numberRange reports a number out of float64 range, which a full decode
// rejects even in a value nothing reads.
func numberRange(err error) bool {
	var typeErr *json.UnmarshalTypeError
	return errors.As(err, &typeErr) && typeErr.Type == reflect.TypeOf(float64(0)) && strings.HasPrefix(typeErr.Value, "number ")
}

// requireSame checks Template.Search against the reference. Two differences
// are intended: data a template does not read is not parsed, and a number
// out of float64 range in a value it does not read is not an error.
func requireSame(t *testing.T, expression, dataKey string, data []byte) {
	t.Helper()
	tmpl, err := newTestTemplate(expression, dataKey)
	require.NoError(t, err, expression)
	var fields map[string]any
	if dataKey != "" {
		fields = testFields
	}
	want, wantErr := reference(expression, dataKey, fields, data)
	got, gotErr := tmpl.Search(fields, data)
	msg := fmt.Sprintf("%s (%s) on %q", expression, dataKey, data)
	if wantErr != nil {
		if !tmpl.ReadsData || (numberRange(wantErr) && gotErr == nil) {
			return
		}
		require.Error(t, gotErr, msg)
		return
	}
	require.NoError(t, gotErr, msg)
	require.True(t, reflect.DeepEqual(want, got), "%s: want %#v, got %#v", msg, want, got)
}

var sparseTemplates = []string{
	`data.a`,
	`data.a.b.c`,
	`data.items[0]`,
	`data.items[-1]`,
	`data.items[1].id`,
	`data.items[-2].c.d`,
	`data.items[0][1]`,
	`data.m[0].b[-1]`,
	`data.items[5]`,
	`data.items[-100]`,
	`data.items[0].id`,
	`data.items[-3].id`,
	`join('-', [data.items[0].id, data.items[-1].id, data.items[2].id, data.items[-2].id])`,
	`join('-', [data.items[1].id, data.items[-4].id, data.items[3].id])`,
	`data.items[0] || data.items[-1]`,
	`data.a || data.b`,
	`not_null(data.x, data.y, 'z')`,
	`join('-', [data.a, data.b, metadata.x, time.year])`,
	`to_string(data)`,
	`data`,
	`to_string(data.a)`,
	`to_string(data.customer)`,
	`join('', [data.customer, data.customer.id])`,
	`data.customer.id`,
	`data."a b"`,
	`data."é"`,
	`data."\ufffd"`,
	`data.k`,
	`data.d.e`,
	`data[0]`,
	`'literal'`,
	`metadata.x`,
	`time.year`,
	"`1`",
	`data.n`,
	`to_string(data.n)`,
	`data.s`,
	`data.a.b || data.a[0]`,
	`join('/', [data.a[0], data.a[-1], data.a.b])`,
	`data.a[0].b || data.a.b.c`,
	`data.a[-1][-1]`,
	`data.a[0].x[-1] || data.a[-1]`,
	`join('-', [data.a[-1].x[-2], data.b])`,
	`data.a[0] || data.a[-9223372036854775807]`,
	`data.a[-9223372036854775808]`,
	`data.a[9223372036854775807]`,
	`data.a[0] || data.a[9223372036854775807]`,
	`data.a[1] || data.a[9223372036854775807].b`,
	`join('', [to_string(data.a[0].b.b.b.b), to_string(data.a[-1].b.b.b.b)])`,
}

var sparsePayloads = []string{
	``,
	`null`,
	`{}`,
	`[]`,
	`[1]`,
	`"s"`,
	`1`,
	`true`,
	`{`,
	`{"a":`,
	`{"a":1}x`,
	`{"a":1}{"b":2}`,
	` {"a" : 1 } `,
	`{"a":{"b":{"c":"deep"}}}`,
	`{"a":{"b":1},"a":{"c":2}}`,
	`{"a":{"b":{"c":1}},"a":{"b":{"c":2}}}`,
	`{"a":{"b":1},"a":5}`,
	`{"a":5,"a":{"b":{"c":3}}}`,
	`{"a":{"b":1},"a":null}`,
	`{"a":1,"a":2,"a":3}`,
	`{"a":[1,2]}`,
	`{"a":[1,2],"b":"x"}`,
	`{"a":[{"b":"b0"},{"b":[1,2,3]}]}`,
	`{"a":{"b":[1]}}`,
	`{"m":[{"b":[1,2]},{"b":[3,4]}]}`,
	`{"a":[[1,2],[3,4,5]],"b":"x"}`,
	`{"a":[{"x":[1,2,3]},{"x":[4]},[7,8]]}`,
	`{"x":0,"a":[1],"a":[1]}`,
	`{"a":[{"b":{"b":{"b":{"b":1}}}}]}`,
	`{"a":[{"b":{"b":{"b":{"b":1}}}},{"b":{"b":{"b":{"b":2}}}}]}`,
	`{"a":[[[1]],[]],"b":2}`,
	`{"items":[]}`,
	`{"items":[{"id":"a"}]}`,
	`{"items":[{"id":"a"},{"id":"b"}]}`,
	`{"items":[{"id":"a"},{"id":"b"},{"id":"c"}]}`,
	`{"items":[{"id":"a","c":{"d":1}},{"id":"b","c":{"d":2}},{"id":"c","c":{"d":3}},{"id":"d"},{"id":"e","c":{"d":5}},{"id":"f"}]}`,
	`{"items":[[1,2,3],[4,5],[6]]}`,
	`{"items":{"id":"x"}}`,
	`{"items":"text"}`,
	`{"items":[{"id":1},{"id":2}],"items":[{"id":3}]}`,
	`{"customer":{"id":"c1","x":[1,2,{"y":null}]},"other":{"customer":{"id":"no"}}}`,
	`{"customer":"c","a":{"b":{"c":"d"}}}`,
	`{"customer":[1],"a":[1]}`,
	"{\"c\\u0075stomer\":{\"id\":\"esc\"}}",
	`{"a b":"space","é":"e","\u00e9":"e2","\ufffd":"repl"}`,
	"{\"\xff\":\"bad-key\",\"a\":\"\xff\"}",
	"{\"\\ud800\":\"lone\",\"a\":\"\\ud800\"}",
	"{\"a\":\"x\xc3\",\"b\":1}",
	`{"n":12345678901234567890,"s":1e5}`,
	`{"n":1.5e300,"s":-0}`,
	`{"n":0.1,"s":100000000000000000000000}`,
	`{"n":1e999,"s":1}`,
	`{"a":1e999,"n":2}`,
	`{"k":null,"d":null}`,
	`{"d":{"e":null}}`,
	`{"d":{"e":[]}}`,
	`{"x":null,"y":"","z":false}`,
	`{"x":0,"y":[],"z":{}}`,
	`{"x":[null],"y":{"a":1}}`,
	strings.Repeat(`{"a":`, 200) + `1` + strings.Repeat(`}`, 200),
	`{"z":` + strings.Repeat(`[`, 300) + strings.Repeat(`]`, 300) + `,"a":{"b":{"c":1}}}`,
	`{"a":{"b":{"c":1}}`,
	`{"a":{"b":{"c":1}}},`,
	`{"a":[1,2,],"b":1}`,
	`{'a':1}`,
	`{"a":1,}`,
	`{"a":01}`,
	"{\"a\":\"line\nbreak\"}",
}

// Every array of up to eight elements, every combination of indexes read
// from it: positive indexes read a sparse slice, negative ones the whole
// array; both must answer like a full decode.
func TestTemplate_ArrayIndexes(t *testing.T) {
	indexes := []int{-9, -8, -5, -3, -2, -1, 0, 1, 2, 4, 7, 8}
	r := rand.New(rand.NewSource(1))
	for n := 0; n <= 8; n++ {
		var elems []string
		for i := 0; i < n; i++ {
			elems = append(elems, fmt.Sprintf(`{"v":%d,"pad":[1,2]}`, i))
		}
		data := []byte(`{"a":[` + strings.Join(elems, ",") + `]}`)
		for round := 0; round < 200; round++ {
			var parts []string
			for k := 0; k < 1+r.Intn(4); k++ {
				i := indexes[r.Intn(len(indexes))]
				if r.Intn(2) == 0 {
					parts = append(parts, fmt.Sprintf(`to_string(data.a[%d].v)`, i))
				} else {
					parts = append(parts, fmt.Sprintf(`to_string(data.a[%d])`, i))
				}
			}
			expression := "join(',', [" + strings.Join(parts, ", ") + "])"
			requireSame(t, expression, "data", data)
		}
	}
}

// A positive index beyond the array must not size the sparse slice to the
// index, and one inside it only as far as the element it reads.
func TestTemplate_PositiveIndexAllocatesNothingForTheIndexValue(t *testing.T) {
	if raceEnabled {
		t.Skip("race detector changes allocations")
	}
	data := []byte(`{"a":[` + strings.Repeat(`1,`, 20000) + `1]}`)
	for _, expression := range []string{
		`data.a[9223372036854775807] || data.a[0]`,
		`data.a[9223372036854775807] || data.a[1]`,
		`data.a[9223372036854775807]`,
	} {
		requireSame(t, expression, "data", data)
		tmpl, err := newTestTemplate(expression, "data")
		require.NoError(t, err)
		var searchErr error
		bytesPerOp := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := tmpl.Search(nil, data); err != nil {
					searchErr = err
				}
			}
		}).AllocedBytesPerOp()
		require.NoError(t, searchErr)
		limit := int64(len(data) / 8)
		t.Logf("%s: %d bytes/op for a %d byte payload (%.2fx), limit %d", expression, bytesPerOp, len(data), float64(bytesPerOp)/float64(len(data)), limit)
		assert.Less(t, bytesPerOp, limit, expression)
	}

	// An index inside a large array is read as far as it goes.
	for _, expression := range []string{`data.a[19999]`, `data.a[20000]`, `data.a[20001]`, `data.a[0] || data.a[19999]`} {
		requireSame(t, expression, "data", data)
	}
}

func TestTemplate_ReadsOnlyWhatTheTemplateNeeds(t *testing.T) {
	// The data is never parsed when no path starts in it.
	tmpl, err := newTestTemplate(`join('', [time.year, metadata.x])`, "data")
	require.NoError(t, err)
	got, err := tmpl.Search(map[string]any{"metadata": map[string]any{"x": "m"}, "time": map[string]any{"year": "2026"}}, []byte(`not json`))
	require.NoError(t, err)
	assert.Equal(t, "2026m", got)

	// A path on the data does read it.
	tmpl, err = newTestTemplate(`data.a`, "data")
	require.NoError(t, err)
	_, err = tmpl.Search(nil, []byte(`not json`))
	assert.Error(t, err)
}

func TestTemplate_RootDataMode(t *testing.T) {
	tmpl, err := newTestTemplate(`join('-', [a.b, metadata.k])`, "")
	require.NoError(t, err)
	got, err := tmpl.Search(nil, []byte(`{"a":{"b":"x","c":1},"metadata":{"k":"y"}}`))
	require.NoError(t, err)
	assert.Equal(t, "x-y", got)
}

// Templates that decode the whole data on purpose: the template is the data
// itself, or reads a negative index. Nothing else does.
var wholeData = map[string][]string{
	"data": {`data`, `to_string(data)`},
	"":     {},
}

func readsNegativeIndex(expression string) bool { return strings.Contains(expression, "[-") }

// Every accepted form reads the data sparsely, or is one of wholeData: a new
// form that silently decodes everything fails here.
func TestTemplate_OnlyDesignedFormsDecodeWholeData(t *testing.T) {
	for key, designed := range wholeData {
		for _, expression := range designed {
			require.Contains(t, sparseTemplates, expression)
		}
		for _, expression := range sparseTemplates {
			tmpl, err := newTestTemplate(expression, key)
			require.NoError(t, err, expression)
			want := slices.Contains(designed, expression) || readsNegativeIndex(expression)
			assert.Equal(t, want, tmpl.paths.terminal,
				"%s (%q): decodes the whole data = %v", expression, key, tmpl.paths.terminal)
		}
	}
}

// Each sparseTemplates entry against each payload, with the data under a key
// and as the input itself; seeds run in a plain go test.
func FuzzTemplate(f *testing.F) {
	for _, expression := range sparseTemplates {
		for _, data := range sparsePayloads {
			f.Add(expression, []byte(data), false)
			f.Add(expression, []byte(data), true)
		}
	}
	f.Fuzz(func(t *testing.T, expression string, data []byte, root bool) {
		key := "data"
		if root {
			key = ""
		}
		if _, err := newTestTemplate(expression, key); err != nil {
			t.Skip()
		}
		requireSame(t, expression, key, data)
	})
}
