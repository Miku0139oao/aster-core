package vless

import (
	"bytes"
	"io"
	"math"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestReadAddonsRejectsInvalidLength(t *testing.T) {
	for _, length := range []uint64{4, 1 << 20, math.MaxInt64, math.MaxUint64} {
		t.Run(strconv.FormatUint(length, 10), func(t *testing.T) {
			for _, field := range []uint64{1, 2} {
				data := appendUvarint(nil, field<<3|2)
				data = appendUvarint(data, length)
				data = append(data, "abc"...) // shorter than every declared length

				addons, err := ReadAddons(data)
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				require.Nil(t, addons)
			}
		})
	}

	addons, err := ReadAddons(WriteAddons(&Addons{Flow: XRV, Seed: []byte{1, 2, 3}}))
	require.NoError(t, err)
	require.Equal(t, XRV, addons.Flow)
	require.Equal(t, []byte{1, 2, 3}, addons.Seed)

	addons, err = ReadAddons([]byte{1<<3 | 2, 0}) // an empty field at the end of the data
	require.NoError(t, err)
	require.Empty(t, addons.Flow)
}

func TestAddons(t *testing.T) {
	tests := []struct {
		flow string
		seed []byte
	}{
		{XRV, nil},
		{XRS, []byte{1, 2, 3}},
		{"", []byte{1, 2, 3}},
		{"", nil},
	}

	for i, test := range tests {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Run("proto->handwritten", func(t *testing.T) {
				addons := new(Addons)
				addons.Flow = test.flow
				addons.Seed = test.seed

				addonsBytes, err := proto.Marshal(addons)
				if err != nil {
					t.Errorf("error marshalling addons: %v", err)
					return
				}
				addons, err = ReadAddons(addonsBytes)
				if err != nil {
					t.Errorf("error reading addons: %v", err)
					return
				}

				if addons.Flow != test.flow {
					t.Errorf("got %v; want %v", addons.Flow, test.flow)
					return
				}
				if !bytes.Equal(addons.Seed, test.seed) {
					t.Errorf("got %v; want %v", addons.Seed, test.seed)
					return
				}
			})

			t.Run("handwritten->proto", func(t *testing.T) {
				addons := new(Addons)
				addons.Flow = test.flow
				addons.Seed = test.seed

				addonsBytes := WriteAddons(addons)
				err := proto.Unmarshal(addonsBytes, addons)
				if err != nil {
					t.Errorf("error reading addons: %v", err)
					return
				}

				if addons.Flow != test.flow {
					t.Errorf("got %v; want %v", addons.Flow, test.flow)
					return
				}
				if !bytes.Equal(addons.Seed, test.seed) {
					t.Errorf("got %v; want %v", addons.Seed, test.seed)
					return
				}
			})

			t.Run("handwritten->handwritten", func(t *testing.T) {
				addons := new(Addons)
				addons.Flow = test.flow
				addons.Seed = test.seed

				addonsBytes := WriteAddons(addons)
				addons, err := ReadAddons(addonsBytes)
				if err != nil {
					t.Errorf("error reading addons: %v", err)
					return
				}

				if addons.Flow != test.flow {
					t.Errorf("got %v; want %v", addons.Flow, test.flow)
					return
				}
				if !bytes.Equal(addons.Seed, test.seed) {
					t.Errorf("got %v; want %v", addons.Seed, test.seed)
					return
				}
			})
		})
	}
}
