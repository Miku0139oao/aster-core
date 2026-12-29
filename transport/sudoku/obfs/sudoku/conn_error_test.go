package sudoku

import (
	"errors"
	"testing"
)

func TestConnReadReturnsDecodedPrefixOnMapMiss(t *testing.T) {
	table := NewTable("map-miss-seed", "prefer_ascii")
	const want = byte(0x42)

	// A valid group followed by a group of ASCII alias bytes (0xC0-0xFF) that
	// decodeHints rejects in the same decode window.
	wire := append([]byte(nil), table.EncodeTable[want][0][:]...)
	wire = append(wire, 0xC0, 0xC1, 0xC2, 0xC3)

	sc := NewConn(&mockConn{readBuf: wire}, table, 0, 0, false)
	buf := make([]byte, 16)
	n, err := sc.Read(buf)
	if !errors.Is(err, ErrInvalidSudokuMapMiss) {
		t.Fatalf("Read error = %v, want %v", err, ErrInvalidSudokuMapMiss)
	}
	if n != 1 || buf[0] != want {
		t.Fatalf("Read returned (%d, %x), want (1, %02x)", n, buf[:n], want)
	}
}
