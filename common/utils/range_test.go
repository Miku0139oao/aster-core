package utils

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnsignedRangeBounds(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		input   string
		parse   func(string) (Range[uint16], error)
		wantErr bool
	}{
		{"max uint16", "65535", NewUnsignedRange[uint16], false},
		{"range at max uint16", "0-65535", NewUnsignedRange[uint16], false},
		{"max+1 single", "65536", NewUnsignedRange[uint16], true},
		{"max+1 range", "65536-65535", NewUnsignedRange[uint16], true},
		{"max+1 second bound", "1-65536", NewUnsignedRange[uint16], true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := tc.parse(tc.input)
			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.input, r.String())
		})
	}

	if _, err := NewUnsignedRange[uint8]("63"); err != nil {
		t.Fatalf("NewUnsignedRange[uint8](63): %v", err)
	}
	for _, s := range []string{"256", "300"} {
		if _, err := NewUnsignedRange[uint8](s); err == nil {
			t.Fatalf("NewUnsignedRange[uint8](%q) = nil error, want out of range", s)
		}
	}
	if _, err := NewUnsignedRange[uint32]("4294967295"); err != nil {
		t.Fatalf("NewUnsignedRange[uint32](4294967295): %v", err)
	}
	if _, err := NewUnsignedRange[uint32]("4294967296"); err == nil {
		t.Fatal("NewUnsignedRange[uint32](4294967296) = nil error, want out of range")
	}
}

func TestSignedRangeBounds(t *testing.T) {
	t.Parallel()

	if _, err := NewSignedRange[int16]("32767"); err != nil {
		t.Fatalf("NewSignedRange[int16](32767): %v", err)
	}
	if _, err := NewSignedRange[int16]("32768"); err == nil {
		t.Fatal("NewSignedRange[int16](32768) = nil error, want out of range")
	}
}

func TestParseSignedBounds(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		input   string
		parse   func(string) (int64, error)
		want    int64
		wantErr bool
	}{
		{"int8 max", "127", func(s string) (int64, error) { v, err := parseSigned[int8](s); return int64(v), err }, 127, false},
		{"int8 overflow", "128", func(s string) (int64, error) { v, err := parseSigned[int8](s); return int64(v), err }, 0, true},
		{"int8 min", "-128", func(s string) (int64, error) { v, err := parseSigned[int8](s); return int64(v), err }, -128, false},
		{"int8 underflow", "-129", func(s string) (int64, error) { v, err := parseSigned[int8](s); return int64(v), err }, 0, true},
		{"int64 max", "9223372036854775807", parseSigned[int64], 9223372036854775807, false},
		{"int64 overflow", "9223372036854775808", parseSigned[int64], 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.parse(tc.input)
			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
