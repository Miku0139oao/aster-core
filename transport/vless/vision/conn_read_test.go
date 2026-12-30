package vision

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/Miku0139oao/aster-core/common/buf"
	N "github.com/Miku0139oao/aster-core/common/net"

	"github.com/gofrs/uuid/v5"
)

func newVisionReadTestConn(r io.Reader) *Conn {
	vc := &Conn{
		ExtendedReader: N.NewExtendedReader(r),
	}
	vc.readProcess.Store(true)
	vc.readFilterUUID.Store(false)
	vc.readLastCommand.Store(uint32(commandPaddingContinue))
	return vc
}

func TestReadBufferRejectsEndlessEmptyPaddingFrames(t *testing.T) {
	frames := bytes.Repeat([]byte{commandPaddingContinue, 0, 0, 0, 0}, maxEmptyContinueFrames+1)
	vc := newVisionReadTestConn(bytes.NewReader(frames))
	buffer := buf.NewSize(64)
	defer buffer.Release()

	err := vc.ReadBuffer(buffer)
	if err == nil {
		t.Fatal("expected error after too many empty PaddingContinue frames")
	}
	if !strings.Contains(err.Error(), "empty padding frames") {
		t.Fatalf("unexpected error: %v", err)
	}
	if buffer.Len() != 0 {
		t.Fatalf("expected no payload, got %d bytes", buffer.Len())
	}
}

func TestReadBufferAllowsMaxEmptyPaddingFrames(t *testing.T) {
	frames := bytes.Repeat([]byte{commandPaddingContinue, 0, 0, 0, 0}, maxEmptyContinueFrames)
	frames = append(frames, commandPaddingContinue, 0, 3, 0, 0, 'a', 'b', 'c')
	vc := newVisionReadTestConn(bytes.NewReader(frames))
	buffer := buf.NewSize(16)
	defer buffer.Release()

	if err := vc.ReadBuffer(buffer); err != nil {
		t.Fatalf("ReadBuffer failed: %v", err)
	}
	if got := string(buffer.Bytes()); got != "abc" {
		t.Fatalf("unexpected payload %q", got)
	}
}

func TestReadBufferDrainsPaddingFramesWithoutRecursion(t *testing.T) {
	var raw bytes.Buffer
	for i := 0; i < maxEmptyContinueFrames; i++ {
		raw.Write([]byte{commandPaddingContinue, 0, 0, 0, 1})
		raw.WriteByte(0)
	}
	raw.Write([]byte{commandPaddingContinue, 0, 3, 0, 0})
	raw.WriteString("abc")
	vc := newVisionReadTestConn(&raw)
	buffer := buf.NewSize(16)
	defer buffer.Release()

	if err := vc.ReadBuffer(buffer); err != nil {
		t.Fatalf("ReadBuffer failed: %v", err)
	}
	if got := string(buffer.Bytes()); got != "abc" {
		t.Fatalf("unexpected payload %q", got)
	}
}

func TestReadBufferReadsFirstFrameWithUUID(t *testing.T) {
	var id uuid.UUID
	copy(id[:], bytes.Repeat([]byte{0x42}, uuid.Size))

	var raw bytes.Buffer
	raw.Write(id[:])
	raw.Write([]byte{commandPaddingContinue, 0, 0, 0, 1, 0xFF}) // empty payload, one padding byte
	raw.Write([]byte{commandPaddingContinue, 0, 5, 0, 2})       // "hello" plus two padding bytes
	raw.WriteString("hello")
	raw.WriteString("pp")

	vc := &Conn{
		ExtendedReader: N.NewExtendedReader(&raw),
		userUUID:       id,
	}
	vc.readProcess.Store(true)
	vc.readFilterUUID.Store(true)
	vc.readLastCommand.Store(uint32(commandPaddingContinue))

	buffer := buf.NewSize(32)
	defer buffer.Release()
	if err := vc.ReadBuffer(buffer); err != nil {
		t.Fatalf("ReadBuffer failed: %v", err)
	}
	if got := string(buffer.Bytes()); got != "hello" {
		t.Fatalf("unexpected payload %q", got)
	}
}

type splitReadErrorReader struct {
	data    []byte
	off     int
	readErr error
}

func (r *splitReadErrorReader) Read(p []byte) (int, error) {
	if r.off < len(r.data) {
		n := copy(p, r.data[r.off:])
		r.off += n
		if r.readErr != nil {
			return n, r.readErr
		}
		return n, nil
	}
	if r.readErr != nil {
		return 0, r.readErr
	}
	return 0, io.EOF
}

func TestReadBufferSplitReadKeepsReadError(t *testing.T) {
	timeoutErr := errors.New("read deadline exceeded")
	vc := &Conn{
		ExtendedReader:       N.NewExtendedReader(&splitReadErrorReader{readErr: timeoutErr}),
		readRemainingContent: 5000,
	}
	buffer := buf.NewSize(4096)
	defer buffer.Release()

	err := vc.ReadBuffer(buffer)
	if !errors.Is(err, timeoutErr) {
		t.Fatalf("expected original read error, got %v", err)
	}
	if vc.readRemainingBuffer != nil {
		t.Fatal("empty side buffer was not released")
	}
}

func TestReadBufferSplitReadKeepsOuterErrorWithData(t *testing.T) {
	readErr := errors.New("connection reset")
	vc := &Conn{
		ExtendedReader:       N.NewExtendedReader(&splitReadErrorReader{data: []byte("0123456789"), readErr: readErr}),
		readRemainingContent: 10,
	}

	// The error waits until the caller has received everything that came with it.
	for _, want := range []struct {
		data string
		err  error
	}{{data: "0123"}, {data: "4567"}, {data: "89", err: readErr}} {
		buffer := buf.NewSize(4)
		err := vc.ReadBuffer(buffer)
		got := string(buffer.Bytes())
		buffer.Release()
		if !errors.Is(err, want.err) {
			t.Fatalf("read of %q returned error %v, want %v", want.data, err, want.err)
		}
		if got != want.data {
			t.Fatalf("payload %q, want %q", got, want.data)
		}
	}
}

func TestReadBufferSplitReadReportsShortBuffer(t *testing.T) {
	full := buf.NewSize(4)
	defer full.Release()
	if _, err := full.Write([]byte("abcd")); err != nil {
		t.Fatal(err)
	}
	vc := &Conn{
		ExtendedReader:       N.NewExtendedReader(bytes.NewReader([]byte("0123456789"))),
		readRemainingContent: 10,
	}

	err := vc.ReadBuffer(full)
	if !errors.Is(err, io.ErrShortBuffer) {
		t.Fatalf("expected io.ErrShortBuffer, got %v", err)
	}
	if vc.readRemainingBuffer == nil {
		t.Fatal("unread side buffer was dropped")
	}
}

func TestReadBufferSplitReadReturnsRemainderOnNextCall(t *testing.T) {
	vc := &Conn{
		ExtendedReader:       N.NewExtendedReader(bytes.NewReader([]byte("0123456789"))),
		readRemainingContent: 10,
	}

	var got []byte
	for i := 0; i < 3; i++ {
		buffer := buf.NewSize(4)
		if err := vc.ReadBuffer(buffer); err != nil {
			buffer.Release()
			t.Fatalf("call %d failed: %v", i, err)
		}
		got = append(got, buffer.Bytes()...)
		buffer.Release()
	}
	if string(got) != "0123456789" {
		t.Fatalf("unexpected payload %q", got)
	}
	if vc.readRemainingBuffer != nil {
		t.Fatal("side buffer was not released after draining")
	}
	if vc.readRemainingContent != 0 {
		t.Fatalf("remaining content not consumed: %d", vc.readRemainingContent)
	}
}
