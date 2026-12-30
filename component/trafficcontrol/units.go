package trafficcontrol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// BitRate is a rate in bits per second. Configuration accepts an integer or a
// string with one of the decimal units bps, kbps, mbps and gbps. It always
// encodes as an integer.
type BitRate int64

// ByteSize is an amount of data in bytes. Configuration accepts an integer or a
// string with a decimal unit (B, KB, MB, GB, TB) or a binary unit (KiB, MiB,
// GiB, TiB). It always encodes as an integer.
type ByteSize int64

var errQuantityTooLarge = errors.New("the value is too large")

// ParseBitRate parses the string form of a BitRate. The prefix is
// case-insensitive, but the b must be lower case: MBps and MB/s mean bytes per
// second and are rejected instead of being read as an eight times lower rate.
func ParseBitRate(value string) (BitRate, error) {
	number, unit, err := splitQuantity(value)
	if err != nil {
		return 0, fmt.Errorf("invalid rate %q: %w", value, err)
	}
	var multiplier int64
	switch unit {
	case "", "bps":
		multiplier = 1
	case "kbps", "Kbps":
		multiplier = 1_000
	case "mbps", "Mbps":
		multiplier = 1_000_000
	case "gbps", "Gbps":
		multiplier = 1_000_000_000
	default:
		if bits := bitUnitForByteRate(unit); bits != "" {
			return 0, fmt.Errorf("invalid rate %q: %s is bytes per second, use %s, which is bits per second (1 byte is 8 bits)", value, unit, bits)
		}
		return 0, fmt.Errorf("invalid rate %q: unknown unit %q, use bps, kbps, mbps or gbps with a lower-case bps", value, unit)
	}
	result, err := scaleQuantity(number, multiplier)
	if err != nil {
		return 0, fmt.Errorf("invalid rate %q: %w", value, err)
	}
	return BitRate(result), nil
}

// ParseByteSize parses the string form of a ByteSize. Units are case-sensitive.
func ParseByteSize(value string) (ByteSize, error) {
	number, unit, err := splitQuantity(value)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q: %w", value, err)
	}
	var multiplier int64
	switch unit {
	case "", "B":
		multiplier = 1
	case "KB":
		multiplier = 1_000
	case "MB":
		multiplier = 1_000_000
	case "GB":
		multiplier = 1_000_000_000
	case "TB":
		multiplier = 1_000_000_000_000
	case "KiB":
		multiplier = 1 << 10
	case "MiB":
		multiplier = 1 << 20
	case "GiB":
		multiplier = 1 << 30
	case "TiB":
		multiplier = 1 << 40
	default:
		return 0, fmt.Errorf("invalid size %q: unknown unit %q, use B, KB, MB, GB, TB, KiB, MiB, GiB or TiB (case-sensitive)", value, unit)
	}
	result, err := scaleQuantity(number, multiplier)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q: %w", value, err)
	}
	return ByteSize(result), nil
}

// UnmarshalYAML accepts an integer or a string with a unit.
func (r *BitRate) UnmarshalYAML(node *yaml.Node) error {
	return unmarshalQuantityYAML(r, node, ParseBitRate)
}

// UnmarshalJSON accepts an integer or a string with a unit.
func (r *BitRate) UnmarshalJSON(data []byte) error {
	return unmarshalQuantityJSON(r, data, ParseBitRate)
}

// UnmarshalYAML accepts an integer or a string with a unit.
func (s *ByteSize) UnmarshalYAML(node *yaml.Node) error {
	return unmarshalQuantityYAML(s, node, ParseByteSize)
}

// UnmarshalJSON accepts an integer or a string with a unit.
func (s *ByteSize) UnmarshalJSON(data []byte) error {
	return unmarshalQuantityJSON(s, data, ParseByteSize)
}

// splitQuantity separates the leading whole number of value from its unit. The
// unit is empty for a plain number.
func splitQuantity(value string) (number int64, unit string, err error) {
	value = strings.TrimSpace(value)
	digits := 0
	for digits < len(value) && value[digits] >= '0' && value[digits] <= '9' {
		digits++
	}
	if digits == 0 {
		return 0, "", errors.New("it must start with a whole number without a sign")
	}
	unit = strings.TrimSpace(value[digits:])
	if strings.HasPrefix(unit, ".") {
		return 0, "", errors.New("decimals are not supported, use a smaller unit")
	}
	number, err = strconv.ParseInt(value[:digits], 10, 64)
	if err != nil {
		// Only digits are passed in, so the number can only be out of range.
		return 0, "", errQuantityTooLarge
	}
	return number, unit, nil
}

// scaleQuantity multiplies a non-negative number and reports an overflow.
func scaleQuantity(number, multiplier int64) (int64, error) {
	if number > math.MaxInt64/multiplier {
		return 0, errQuantityTooLarge
	}
	return number * multiplier, nil
}

// bitUnitForByteRate returns the bit rate unit with the same prefix as a unit
// that counts bytes per second, such as MBps, MB/s or MiB/s. It returns an empty
// string for every other unit.
func bitUnitForByteRate(unit string) string {
	prefix, ok := strings.CutSuffix(unit, "Bps")
	if !ok {
		prefix, ok = strings.CutSuffix(unit, "B/s")
	}
	if !ok {
		return ""
	}
	switch strings.ToLower(strings.TrimSuffix(prefix, "i")) {
	case "":
		return "bps"
	case "k":
		return "kbps"
	case "m":
		return "mbps"
	case "g":
		return "gbps"
	default:
		return ""
	}
}

func unmarshalQuantityYAML[T BitRate | ByteSize](target *T, node *yaml.Node, parse func(string) (T, error)) error {
	switch node.ShortTag() {
	case "!!str":
		value, err := parse(node.Value)
		if err != nil {
			return yamlLineError(node, err)
		}
		*target = value
	case "!!float":
		// Exponent notation such as 1e6 resolves to a float. It is accepted as
		// long as it stands for a whole number.
		var value float64
		if err := node.Decode(&value); err != nil {
			return yamlLineError(node, err)
		}
		if value != math.Trunc(value) || value < math.MinInt64 || value >= math.MaxInt64 {
			return yamlLineError(node, fmt.Errorf("%s is not a whole number in the supported range", node.Value))
		}
		*target = T(value)
	default:
		var value int64
		if err := node.Decode(&value); err != nil {
			return yamlLineError(node, err)
		}
		*target = T(value)
	}
	return nil
}

// yamlLineError adds the position of node to err. The decoder collects a
// yaml.TypeError and continues with the next field, so one pass reports every
// invalid value.
func yamlLineError(node *yaml.Node, err error) error {
	var typeError *yaml.TypeError
	if errors.As(err, &typeError) {
		return typeError
	}
	return &yaml.TypeError{Errors: []string{fmt.Sprintf("line %d: %v", node.Line, err)}}
}

func unmarshalQuantityJSON[T BitRate | ByteSize](target *T, data []byte, parse func(string) (T, error)) error {
	data = bytes.TrimSpace(data)
	if bytes.Equal(data, []byte("null")) {
		return nil
	}
	if len(data) > 0 && data[0] == '"' {
		var text string
		if err := json.Unmarshal(data, &text); err != nil {
			return err
		}
		value, err := parse(text)
		if err != nil {
			return err
		}
		*target = value
		return nil
	}
	var value int64
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*target = T(value)
	return nil
}
