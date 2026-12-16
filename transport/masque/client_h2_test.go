package masque

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/metacubex/quic-go/quicvarint"
)

func newTestH2DatagramStream(body []byte) *h2DatagramStream {
	return &h2DatagramStream{
		responseBody: io.NopCloser(bytes.NewReader(body)),
	}
}

func appendCapsule(dst []byte, capsuleType, payloadLen uint64, payload []byte) []byte {
	dst = quicvarint.Append(dst, capsuleType)
	dst = quicvarint.Append(dst, payloadLen)
	return append(dst, payload...)
}

func TestH2ReceiveDatagramRejectsOversizedDatagramCapsule(t *testing.T) {
	tests := []struct {
		name       string
		payloadLen uint64
	}{
		{"huge_1TiB", 1 << 40},
		{"max_varint", 0x3fffffffffffffff},
		{"just_over_65535", maxDatagramCapsulePayload + 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := quicvarint.Append(nil, h2DatagramCapsuleType)
			body = quicvarint.Append(body, tc.payloadLen)
			if tc.payloadLen == maxDatagramCapsulePayload+1 {
				body = append(body, make([]byte, tc.payloadLen)...)
			}
			s := newTestH2DatagramStream(body)
			payload, err := s.ReceiveDatagram(context.Background())
			if err == nil {
				t.Fatalf("expected error for payload length %d, got %d bytes", tc.payloadLen, len(payload))
			}
			if payload != nil {
				t.Fatalf("expected nil payload on error, got %d bytes", len(payload))
			}
		})
	}
}

func TestH2ReceiveDatagramDrainsUnknownCapsules(t *testing.T) {
	t.Run("huge_declared_length_no_body", func(t *testing.T) {
		body := appendCapsule(nil, 5, 1<<40, nil)
		s := newTestH2DatagramStream(body)
		payload, err := s.ReceiveDatagram(context.Background())
		if err == nil {
			t.Fatalf("expected EOF error while draining truncated unknown capsule, got payload %x", payload)
		}
	})

	t.Run("unknown_then_datagram", func(t *testing.T) {
		var body []byte
		body = appendCapsule(body, 5, uint64(len("skipped")), []byte("skipped"))
		body = appendCapsule(body, h2DatagramCapsuleType, uint64(len("hello")), []byte("hello"))
		s := newTestH2DatagramStream(body)
		payload, err := s.ReceiveDatagram(context.Background())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(payload) != "hello" {
			t.Fatalf("got payload %q, want %q", payload, "hello")
		}
	})
}

func TestH2SendDatagramFramingAndReusesBuffer(t *testing.T) {
	pr, pw := io.Pipe()
	s := &h2DatagramStream{
		requestBody:  pw,
		responseBody: io.NopCloser(bytes.NewReader(nil)),
	}

	gotCh := make(chan []byte, 1)
	errCh := make(chan error, 1)
	go func() {
		got, err := io.ReadAll(pr)
		if err != nil {
			errCh <- err
			return
		}
		gotCh <- got
	}()

	first := []byte("packet-one")
	second := []byte("packet-two-longer")
	if err := s.SendDatagram(first); err != nil {
		t.Fatal(err)
	}
	if err := s.SendDatagram(second); err != nil {
		t.Fatal(err)
	}
	if err := pw.Close(); err != nil {
		t.Fatal(err)
	}

	var got []byte
	select {
	case err := <-errCh:
		t.Fatal(err)
	case got = <-gotCh:
	}
	want := appendCapsule(nil, h2DatagramCapsuleType, uint64(len(first)), first)
	want = appendCapsule(want, h2DatagramCapsuleType, uint64(len(second)), second)
	if !bytes.Equal(got, want) {
		t.Fatalf("sent capsules = %x, want %x", got, want)
	}
}

func TestH2ReceiveDatagramValidCapsule(t *testing.T) {
	big := bytes.Repeat([]byte{0xab}, maxDatagramCapsulePayload)
	tests := []struct {
		name    string
		payload []byte
	}{
		{"small", []byte("ip-packet-bytes")},
		{"empty", []byte{}},
		{"max_65535", big},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := appendCapsule(nil, h2DatagramCapsuleType, uint64(len(tc.payload)), tc.payload)
			// Append a trailing capsule to prove the read is framed correctly.
			body = appendCapsule(body, h2DatagramCapsuleType, 4, []byte("next"))
			s := newTestH2DatagramStream(body)

			payload, err := s.ReceiveDatagram(context.Background())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !bytes.Equal(payload, tc.payload) {
				t.Fatalf("payload mismatch: got %d bytes, want %d bytes", len(payload), len(tc.payload))
			}

			next, err := s.ReceiveDatagram(context.Background())
			if err != nil {
				t.Fatalf("second read failed: %v", err)
			}
			if string(next) != "next" {
				t.Fatalf("second payload = %q, want %q", next, "next")
			}
		})
	}
}
