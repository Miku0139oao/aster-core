package shadowquic

import (
	"bytes"
	"errors"
	"math"
	"testing"
)

func encodeBrutalNegotiationFrame(flags byte, rx uint64) []byte {
	var buf [brutalNegotiationHeaderLen + brutalNegotiationMinPayloadLen]byte
	writeBrutalNegotiationFrame(buf[:], flags, rx)
	return buf[:]
}

func TestBrutalNegotiationRoundTrip(t *testing.T) {
	for _, rx := range []uint64{0, 1, 1 << 20, brutalNegotiationMaxRx} {
		var buf bytes.Buffer
		if err := WriteBrutalNegotiationRequest(&buf, rx); err != nil {
			t.Fatalf("WriteBrutalNegotiationRequest(%d): %v", rx, err)
		}
		data := buf.Bytes()
		if len(data) != 9+brutalNegotiationHeaderLen+brutalNegotiationMinPayloadLen {
			t.Fatalf("request length = %d, want %d", len(data), 9+brutalNegotiationHeaderLen+brutalNegotiationMinPayloadLen)
		}
		if data[0] != CommandExtension {
			t.Fatalf("request command = %#x, want %#x", data[0], CommandExtension)
		}
		got, err := ReadBrutalNegotiationRequest(bytes.NewReader(data[9:]))
		if err != nil {
			t.Fatalf("ReadBrutalNegotiationRequest(%d): %v", rx, err)
		}
		if got != rx {
			t.Fatalf("request rx = %d, want %d", got, rx)
		}
	}
	for _, auto := range []bool{false, true} {
		var buf bytes.Buffer
		if err := WriteBrutalNegotiationResponse(&buf, brutalNegotiationMaxRx, auto); err != nil {
			t.Fatalf("WriteBrutalNegotiationResponse(%v): %v", auto, err)
		}
		rx, gotAuto, err := ReadBrutalNegotiationResponse(&buf)
		if err != nil {
			t.Fatalf("ReadBrutalNegotiationResponse(%v): %v", auto, err)
		}
		if rx != brutalNegotiationMaxRx || gotAuto != auto {
			t.Fatalf("response = (%d, %v), want (%d, %v)", rx, gotAuto, brutalNegotiationMaxRx, auto)
		}
	}
}

func TestReadBrutalNegotiationRejectsOutOfRangeRx(t *testing.T) {
	for _, rx := range []uint64{brutalNegotiationMaxRx + 1, math.MaxUint64} {
		if _, err := ReadBrutalNegotiationRequest(bytes.NewReader(encodeBrutalNegotiationFrame(0, rx))); !errors.Is(err, errBrutalNegotiationRxRange) {
			t.Fatalf("ReadBrutalNegotiationRequest(rx=%d) err = %v, want %v", rx, err, errBrutalNegotiationRxRange)
		}
		if _, _, err := ReadBrutalNegotiationResponse(bytes.NewReader(encodeBrutalNegotiationFrame(brutalNegotiationFlagRxAuto, rx))); !errors.Is(err, errBrutalNegotiationRxRange) {
			t.Fatalf("ReadBrutalNegotiationResponse(rx=%d) err = %v, want %v", rx, err, errBrutalNegotiationRxRange)
		}
	}
}

func TestConfigureBrutalCongestionRejectsOutOfRangeRx(t *testing.T) {
	s := &Server{option: &ServerOption{}}
	for _, rx := range []uint64{brutalNegotiationMaxRx + 1, math.MaxUint64} {
		rxAuto, err := s.configureBrutalCongestion(nil, rx)
		if !errors.Is(err, errBrutalNegotiationRxRange) {
			t.Fatalf("configureBrutalCongestion(rx=%d) err = %v, want %v", rx, err, errBrutalNegotiationRxRange)
		}
		if rxAuto {
			t.Fatalf("configureBrutalCongestion(rx=%d) rxAuto = true, want false", rx)
		}
	}
}
