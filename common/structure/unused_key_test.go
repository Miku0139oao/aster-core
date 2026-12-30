package structure

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type unusedKey struct {
	path  string
	key   string
	known []string
}

type unusedKeyInner struct {
	Host string `test:"host,omitempty"`
	Port int    `test:"port,omitempty"`
}

type unusedKeyOuter struct {
	Name    string                    `test:"name"`
	Inner   unusedKeyInner            `test:"inner,omitempty"`
	Pointer *unusedKeyInner           `test:"pointer,omitempty"`
	List    []unusedKeyInner          `test:"list,omitempty"`
	Map     map[string]unusedKeyInner `test:"map,omitempty"`
	Any     map[string]any            `test:"any,omitempty"`
}

// decodeUnused decodes src into dst and returns the keys reported as unused.
func decodeUnused(t *testing.T, option Option, src map[string]any, dst any) []unusedKey {
	t.Helper()
	var unused []unusedKey
	option.TagName = "test"
	option.OnUnusedKey = func(path, key string, known []string) {
		unused = append(unused, unusedKey{path: path, key: key, known: known})
	}
	require.NoError(t, NewDecoder(option).Decode(src, dst))
	return unused
}

func nestedUnusedKeys() map[string]any {
	return map[string]any{
		"name":    "node",
		"zeta":    1,
		"alpha":   nil,
		"inner":   map[string]any{"host": "a", "hots": "b"},
		"pointer": map[string]any{"prot": 1},
		"list": []any{
			map[string]any{"port": 1},
			map[string]any{"port": 2, "extra": map[string]any{"deeper": true}},
		},
		"map": map[string]any{"a.b": map[string]any{"hots": "c"}},
		"any": map[string]any{"free": "form"},
	}
}

func TestOnUnusedKeyNested(t *testing.T) {
	outer := []string{"name", "inner", "pointer", "list", "map", "any"}
	inner := []string{"host", "port"}

	result := &unusedKeyOuter{}
	unused := decodeUnused(t, Option{}, nestedUnusedKeys(), result)
	assert.Equal(t, []unusedKey{
		{path: "inner", key: "hots", known: inner},
		{path: "pointer", key: "prot", known: inner},
		{path: "list[1]", key: "extra", known: inner},
		{path: "map[a.b]", key: "hots", known: inner},
		{path: "", key: "alpha", known: outer},
		{path: "", key: "zeta", known: outer},
	}, unused)
	assert.Equal(t, "a", result.Inner.Host)
	assert.Equal(t, 2, result.List[1].Port)
}

func TestOnUnusedKeyDoesNotChangeResult(t *testing.T) {
	want := &unusedKeyOuter{}
	require.NoError(t, NewDecoder(Option{TagName: "test"}).Decode(nestedUnusedKeys(), want))

	got := &unusedKeyOuter{}
	assert.NotEmpty(t, decodeUnused(t, Option{}, nestedUnusedKeys(), got))
	assert.Equal(t, want, got)

	assert.Equal(t, &unusedKeyOuter{
		Name:    "node",
		Inner:   unusedKeyInner{Host: "a"},
		Pointer: &unusedKeyInner{},
		List:    []unusedKeyInner{{Port: 1}, {Port: 2}},
		Map:     map[string]unusedKeyInner{"a.b": {}},
		Any:     map[string]any{"free": "form"},
	}, want)
}

func TestOnUnusedKeyWithoutUnusedKeys(t *testing.T) {
	unused := decodeUnused(t, Option{}, map[string]any{"name": "node", "INNER": map[string]any{"Host": "a"}}, &unusedKeyOuter{})
	assert.Empty(t, unused)
}

func TestOnUnusedKeySquash(t *testing.T) {
	src := map[string]any{"foo": 1, "bar": "text", "own": true, "extra": 1}
	want := []unusedKey{{path: "", key: "extra", known: []string{"own", "foo", "bar"}}}

	embedded := &struct {
		BazOptional
		Own bool `test:"own,omitempty"`
	}{}
	assert.Equal(t, want, decodeUnused(t, Option{}, src, embedded))
	assert.Equal(t, 1, embedded.Foo)

	named := &struct {
		Common BazOptional `test:",squash"`
		Own    bool        `test:"own,omitempty"`
	}{}
	assert.Equal(t, want, decodeUnused(t, Option{}, src, named))
	assert.Equal(t, 1, named.Common.Foo)
}

func TestOnUnusedKeyRemain(t *testing.T) {
	result := &struct {
		Inner  unusedKeyInner `test:"inner,omitempty"`
		Remain map[string]any `test:",remain"`
	}{}
	unused := decodeUnused(t, Option{}, map[string]any{
		"inner": map[string]any{"hots": "a"},
		"extra": 1,
	}, result)

	// Only the keys of the struct that has the remain field are collected.
	assert.Equal(t, []unusedKey{{path: "inner", key: "hots", known: []string{"host", "port"}}}, unused)
	assert.Equal(t, map[string]any{"extra": 1}, result.Remain)
}

func TestOnUnusedKeyReplacer(t *testing.T) {
	type options struct {
		SkipVerify bool `test:"skip-verify,omitempty"`
		WSOpts     struct {
			Path string `test:"path,omitempty"`
		} `test:"ws-opts,omitempty"`
	}
	src := map[string]any{
		"skip_verify": true,
		"skip_verfiy": true,
		"ws_opts":     map[string]any{"max_size": 1},
	}
	known := []string{"skip-verify", "ws-opts"}

	// The path uses the declared name, the key is what the user wrote.
	result := &options{}
	assert.Equal(t, []unusedKey{
		{path: "ws-opts", key: "max_size", known: []string{"path"}},
		{path: "", key: "skip_verfiy", known: known},
	}, decodeUnused(t, Option{KeyReplacer: DefaultKeyReplacer}, src, result))
	assert.True(t, result.SkipVerify)

	result = &options{}
	assert.Equal(t, []unusedKey{
		{path: "", key: "skip_verfiy", known: known},
		{path: "", key: "skip_verify", known: known},
		{path: "", key: "ws_opts", known: known},
	}, decodeUnused(t, Option{}, src, result))
	assert.False(t, result.SkipVerify)
}

func TestOnUnusedKeySkipsOtherKeyTypes(t *testing.T) {
	unused := decodeUnused(t, Option{}, map[string]any{
		"name":  "node",
		"inner": map[any]any{"host": "a", 1: "number", "hots": "b"},
	}, &unusedKeyOuter{})
	assert.Equal(t, []unusedKey{{path: "inner", key: "hots", known: []string{"host", "port"}}}, unused)
}
