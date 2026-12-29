package inbound

import (
	"testing"

	"github.com/Miku0139oao/aster-core/common/structure"

	"github.com/stretchr/testify/require"
)

func TestNewSudokuRejectsInvalidProtocolConfig(t *testing.T) {
	base := BaseOption{NameStr: "sudoku", Listen: "127.0.0.1", Port: "0"}
	negative := -1
	paddingMin, paddingMax := 50, 10
	invalid := []struct {
		name    string
		options SudokuOption
	}{
		{
			name:    "invalid aead method",
			options: SudokuOption{BaseOption: base, Key: "k", AEADMethod: "aes-256-gcm"},
		},
		{
			name:    "padding max below min",
			options: SudokuOption{BaseOption: base, Key: "k", PaddingMin: &paddingMin, PaddingMax: &paddingMax},
		},
		{
			name:    "negative handshake timeout",
			options: SudokuOption{BaseOption: base, Key: "k", HandshakeTimeoutSecond: &negative},
		},
		{
			name:    "invalid http mask mode",
			options: SudokuOption{BaseOption: base, Key: "k", HTTPMaskMode: "bogus"},
		},
		{
			name:    "invalid nested http mask mode",
			options: SudokuOption{BaseOption: base, Key: "k", HTTPMaskOptions: &SudokuHTTPMaskOptions{Mode: "bogus"}},
		},
		{
			name:    "invalid table type",
			options: SudokuOption{BaseOption: base, Key: "k", TableType: "bogus"},
		},
	}
	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewSudoku(&tt.options)
			require.Error(t, err)
		})
	}
}

func TestSudokuHTTPMaskNestedDisableOnlyOverridesWhenSet(t *testing.T) {
	decoder := structure.NewDecoder(structure.Option{TagName: "inbound", WeaklyTypedInput: true, KeyReplacer: structure.DefaultKeyReplacer})

	var omitted SudokuOption
	require.NoError(t, decoder.Decode(map[string]any{
		"name":              "sudoku",
		"listen":            "127.0.0.1",
		"port":              "0",
		"key":               "k",
		"disable-http-mask": true,
		"httpmask":          map[string]any{"mode": "legacy"},
	}, &omitted))
	require.NotNil(t, omitted.HTTPMaskOptions)
	require.Nil(t, omitted.HTTPMaskOptions.Disable)
	in, err := NewSudoku(&omitted)
	require.NoError(t, err)
	require.True(t, in.serverConf.DisableHTTPMask)
	require.Equal(t, "legacy", in.serverConf.HTTPMaskMode)

	disable := false
	var explicit SudokuOption
	require.NoError(t, decoder.Decode(map[string]any{
		"name":              "sudoku",
		"listen":            "127.0.0.1",
		"port":              "0",
		"key":               "k",
		"disable-http-mask": true,
		"httpmask":          map[string]any{"disable": disable},
	}, &explicit))
	require.NotNil(t, explicit.HTTPMaskOptions)
	require.NotNil(t, explicit.HTTPMaskOptions.Disable)
	require.False(t, *explicit.HTTPMaskOptions.Disable)
	in, err = NewSudoku(&explicit)
	require.NoError(t, err)
	require.False(t, in.serverConf.DisableHTTPMask)
}
