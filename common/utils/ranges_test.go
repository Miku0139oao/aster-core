package utils

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMergeRanges(t *testing.T) {
	t.Parallel()
	for _, testRange := range []struct {
		ranges   IntRanges[uint16]
		expected IntRanges[uint16]
	}{
		{
			ranges: IntRanges[uint16]{
				NewRange[uint16](0, 1),
				NewRange[uint16](1, 2),
			},
			expected: IntRanges[uint16]{
				NewRange[uint16](0, 2),
			},
		},
		{
			ranges: IntRanges[uint16]{
				NewRange[uint16](0, 3),
				NewRange[uint16](5, 7),
				NewRange[uint16](8, 9),
				NewRange[uint16](10, 10),
			},
			expected: IntRanges[uint16]{
				NewRange[uint16](0, 3),
				NewRange[uint16](5, 10),
			},
		},
		{
			ranges: IntRanges[uint16]{
				NewRange[uint16](1, 3),
				NewRange[uint16](2, 6),
				NewRange[uint16](8, 10),
				NewRange[uint16](15, 18),
			},
			expected: IntRanges[uint16]{
				NewRange[uint16](1, 6),
				NewRange[uint16](8, 10),
				NewRange[uint16](15, 18),
			},
		},
		{
			ranges: IntRanges[uint16]{
				NewRange[uint16](1, 3),
				NewRange[uint16](2, 7),
				NewRange[uint16](2, 6),
			},
			expected: IntRanges[uint16]{
				NewRange[uint16](1, 7),
			},
		},
		{
			ranges: IntRanges[uint16]{
				NewRange[uint16](1, 3),
				NewRange[uint16](2, 6),
				NewRange[uint16](2, 7),
			},
			expected: IntRanges[uint16]{
				NewRange[uint16](1, 7),
			},
		},
		{
			ranges: IntRanges[uint16]{
				NewRange[uint16](1, 3),
				NewRange[uint16](2, 65535),
				NewRange[uint16](2, 7),
				NewRange[uint16](3, 16),
			},
			expected: IntRanges[uint16]{
				NewRange[uint16](1, 65535),
			},
		},
	} {
		assert.Equal(t, testRange.expected, testRange.ranges.Merge())
	}
}

func TestUnsignedRangesBounds(t *testing.T) {
	t.Parallel()

	ranges, err := NewUnsignedRanges[uint16]("0-65535")
	assert.NoError(t, err)
	assert.True(t, ranges.Check(0))
	assert.True(t, ranges.Check(65535))

	ranges, err = NewUnsignedRanges[uint16]("65535")
	assert.NoError(t, err)
	assert.True(t, ranges.Check(65535))
	assert.False(t, ranges.Check(0))

	// Values wider than the target type must be rejected instead of wrapping.
	_, err = NewUnsignedRanges[uint16]("65536")
	assert.Error(t, err)
	_, err = NewUnsignedRanges[uint16]("65536-65535")
	assert.Error(t, err)
	_, err = NewUnsignedRanges[uint16]("1-65536")
	assert.Error(t, err)
	_, err = NewUnsignedRanges[uint8]("256")
	assert.Error(t, err)
	_, err = NewUnsignedRanges[uint8]("300")
	assert.Error(t, err)
	_, err = NewUnsignedRanges[uint32]("4294967296")
	assert.Error(t, err)

	// Boundary values remain valid.
	_, err = NewUnsignedRanges[uint8]("0-63")
	assert.NoError(t, err)
	_, err = NewUnsignedRanges[uint32]("4294967295")
	assert.NoError(t, err)
}

func TestSignedRangesBounds(t *testing.T) {
	t.Parallel()

	_, err := NewSignedRanges[int8]("127")
	assert.NoError(t, err)
	_, err = NewSignedRanges[int8]("128")
	assert.Error(t, err)
	_, err = NewSignedRanges[int16]("32768")
	assert.Error(t, err)
	_, err = NewSignedRanges[int64]("9223372036854775808")
	assert.Error(t, err)
}
