package sudoku

import (
	"bytes"
	"testing"

	sudokuobfs "github.com/Miku0139oao/aster-core/transport/sudoku/obfs/sudoku"
)

func TestKIPClientHelloTableHintRoundTrip(t *testing.T) {
	hello := &KIPClientHello{
		Features:     KIPFeatAll,
		TableHint:    0x12345678,
		HasTableHint: true,
	}
	decoded, err := DecodeKIPClientHelloPayload(hello.EncodePayload())
	if err != nil {
		t.Fatalf("decode client hello: %v", err)
	}
	if !decoded.HasTableHint {
		t.Fatalf("expected decoded hello to carry table hint")
	}
	if decoded.TableHint != hello.TableHint {
		t.Fatalf("decoded table hint = %08x, want %08x", decoded.TableHint, hello.TableHint)
	}
}

func TestResolveClientHelloTableAllowsDirectionalASCIIRotation(t *testing.T) {
	tables, err := NewClientTablesWithCustomPatterns("seed", "up_ascii_down_entropy", "", []string{"xpxvvpvv", "vxpvxvvp"})
	if err != nil {
		t.Fatalf("build tables: %v", err)
	}
	if len(tables) != 2 {
		t.Fatalf("expected 2 tables, got %d", len(tables))
	}

	selected, err := ResolveClientHelloTable(tables[0], tables, &KIPClientHello{
		TableHint:    tables[1].Hint(),
		HasTableHint: true,
	})
	if err != nil {
		t.Fatalf("resolve client hello table: %v", err)
	}
	if selected != tables[1] {
		t.Fatalf("resolved table mismatch")
	}
}

func TestResolveClientHelloTableRejectsEntropyMismatch(t *testing.T) {
	a, err := sudokuobfs.NewTableWithCustom("seed", "prefer_entropy", "xpxvvpvv")
	if err != nil {
		t.Fatalf("table a: %v", err)
	}
	b, err := sudokuobfs.NewTableWithCustom("seed", "prefer_entropy", "vxpvxvvp")
	if err != nil {
		t.Fatalf("table b: %v", err)
	}

	if _, err := ResolveClientHelloTable(a, []*sudokuobfs.Table{a, b}, &KIPClientHello{
		TableHint:    b.Hint(),
		HasTableHint: true,
	}); err == nil {
		t.Fatalf("expected entropy-table mismatch to fail")
	}
}

func TestWriteKIPMessageIsOneWrite(t *testing.T) {
	var w countingWriter
	if err := WriteKIPMessage(&w, KIPTypeOpenTCP, []byte{1, 2, 3}); err != nil {
		t.Fatalf("write: %v", err)
	}
	if w.writes != 1 {
		t.Fatalf("KIP message took %d writes, want 1", w.writes)
	}
	msg, err := ReadKIPMessage(bytes.NewReader(w.Bytes()))
	if err != nil || msg.Type != KIPTypeOpenTCP || !bytes.Equal(msg.Payload, []byte{1, 2, 3}) {
		t.Fatalf("round trip: %+v, %v", msg, err)
	}
}

func TestWriteKIPMessagePayloadLengthBound(t *testing.T) {
	if kipMaxPayload != 65535 {
		t.Fatalf("kipMaxPayload = %d, want 65535 (uint16 header length)", kipMaxPayload)
	}

	var w countingWriter
	if err := WriteKIPMessage(&w, KIPTypeOpenTCP, make([]byte, kipMaxPayload)); err != nil {
		t.Fatalf("write max payload: %v", err)
	}
	msg, err := ReadKIPMessage(bytes.NewReader(w.Bytes()))
	if err != nil {
		t.Fatalf("read max payload: %v", err)
	}
	if msg.Type != KIPTypeOpenTCP || len(msg.Payload) != kipMaxPayload {
		t.Fatalf("max payload round trip: type=%d len=%d, want type=%d len=%d", msg.Type, len(msg.Payload), KIPTypeOpenTCP, kipMaxPayload)
	}

	var rejected countingWriter
	if err := WriteKIPMessage(&rejected, KIPTypeOpenTCP, make([]byte, kipMaxPayload+1)); err == nil {
		t.Fatal("payload whose length does not fit the uint16 header must be rejected")
	}
	if rejected.writes != 0 || rejected.Len() != 0 {
		t.Fatal("oversized payload was partially written")
	}
}
