package vision

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"

	"github.com/Miku0139oao/aster-core/common/buf"
	N "github.com/Miku0139oao/aster-core/common/net"

	"github.com/gofrs/uuid/v5"
	"github.com/stretchr/testify/require"
)

var testUserUUID = uuid.UUID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}

// scriptedReader serves data once and then keeps returning err. With
// errWithData, err already accompanies the last bytes.
type scriptedReader struct {
	data        []byte
	err         error
	errWithData bool
}

func (r *scriptedReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 && r.errWithData {
		return n, r.err
	}
	return n, nil
}

func (r *scriptedReader) ReadBuffer(buffer *buf.Buffer) error {
	_, err := buffer.ReadOnceFrom(r)
	return err
}

var errRepeatBudget = errors.New("read far past the expected limit")

// repeatingReader serves prefix and then block over and over. The budget only
// keeps a missing limit from running forever.
type repeatingReader struct {
	prefix   []byte
	block    []byte
	offset   int
	consumed int
	budget   int
}

func (r *repeatingReader) Read(p []byte) (int, error) {
	if r.consumed >= r.budget {
		return 0, errRepeatBudget
	}
	var n int
	if len(r.prefix) > 0 {
		n = copy(p, r.prefix)
		r.prefix = r.prefix[n:]
	} else {
		n = copy(p, r.block[r.offset:])
		r.offset = (r.offset + n) % len(r.block)
	}
	r.consumed += n
	return n, nil
}

func (r *repeatingReader) ReadBuffer(buffer *buf.Buffer) error {
	_, err := buffer.ReadOnceFrom(r)
	return err
}

type readerNetConn struct {
	net.Conn
	reader io.Reader
}

func (c readerNetConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

func newTestReadConn(source N.ExtendedReader) *Conn {
	vc := &Conn{
		ExtendedReader:  source,
		userUUID:        testUserUUID,
		packetsToFilter: 8,
	}
	vc.readProcess.Store(true)
	vc.readFilterUUID.Store(true)
	return vc
}

func paddingBlock(command byte, content string, paddingLen int) []byte {
	block := []byte{command}
	block = binary.BigEndian.AppendUint16(block, uint16(len(content)))
	block = binary.BigEndian.AppendUint16(block, uint16(paddingLen))
	block = append(block, content...)
	return append(block, make([]byte, paddingLen)...)
}

func paddingStream(parts ...[]byte) []byte {
	return append(testUserUUID.Bytes(), bytes.Join(parts, nil)...)
}

// readUntilError reads chunks of at most size bytes and returns everything
// that arrived, including bytes delivered together with the error.
func readUntilError(reader io.Reader, size int) ([]byte, error) {
	var received []byte
	chunk := make([]byte, size)
	for {
		n, err := reader.Read(chunk)
		received = append(received, chunk[:n]...)
		if err != nil {
			return received, err
		}
	}
}

func TestReadSkipsEmptyPadding(t *testing.T) {
	empty := paddingBlock(commandPaddingContinue, "", 0)
	paddingOnly := paddingBlock(commandPaddingContinue, "", 300)
	almostTooMany := bytes.Repeat(empty, maxConsecutiveEmptyBlocks-1)
	large := strings.Repeat("0123456789", 2000)

	tests := []struct {
		name        string
		stream      []byte
		want        string
		wantProcess bool
	}{
		{
			name:        "content without empty blocks",
			stream:      paddingStream(paddingBlock(commandPaddingContinue, "hello", 40), paddingBlock(commandPaddingContinue, large, 0)),
			want:        "hello" + large,
			wantProcess: true,
		},
		{
			name:        "empty blocks before content",
			stream:      paddingStream(empty, empty, empty, paddingBlock(commandPaddingContinue, "hello", 0)),
			want:        "hello",
			wantProcess: true,
		},
		{
			name:        "padding only blocks",
			stream:      paddingStream(paddingOnly, paddingOnly, paddingBlock(commandPaddingContinue, "hello", 7), paddingOnly, paddingBlock(commandPaddingContinue, " world", 0)),
			want:        "hello world",
			wantProcess: true,
		},
		{
			name:        "content restarts the count",
			stream:      paddingStream(almostTooMany, paddingBlock(commandPaddingContinue, "one", 0), almostTooMany, paddingBlock(commandPaddingContinue, "two", 0)),
			want:        "onetwo",
			wantProcess: true,
		},
		{
			name:   "padding end switches to the raw stream",
			stream: paddingStream(empty, paddingBlock(commandPaddingContinue, "hello ", 3), paddingBlock(commandPaddingEnd, "last ", 9), []byte("raw stream")),
			want:   "hello last raw stream",
		},
		{
			name:   "padding end without content",
			stream: paddingStream(empty, paddingBlock(commandPaddingEnd, "", 0), []byte("raw stream")),
			want:   "raw stream",
		},
	}
	for _, test := range tests {
		for _, size := range []int{1, 7, 64, 32 * 1024} {
			t.Run(test.name+"/"+strconv.Itoa(size), func(t *testing.T) {
				vc := newTestReadConn(&scriptedReader{data: test.stream, err: io.EOF})
				received, err := readUntilError(vc, size)
				require.ErrorIs(t, err, io.EOF)
				require.Equal(t, test.want, string(received))
				require.Equal(t, test.wantProcess, vc.readProcess.Load())
			})
		}
	}
}

func TestReadRejectsTooManyEmptyBlocks(t *testing.T) {
	for _, paddingLen := range []int{0, 32} {
		t.Run(strconv.Itoa(paddingLen), func(t *testing.T) {
			block := paddingBlock(commandPaddingContinue, "", paddingLen)
			limit := uuid.Size + maxConsecutiveEmptyBlocks*len(block)
			source := &repeatingReader{
				prefix: testUserUUID.Bytes(),
				block:  block,
				budget: 4 * limit,
			}
			vc := newTestReadConn(source)

			n, err := vc.Read(make([]byte, 4096))
			require.ErrorIs(t, err, ErrTooManyEmptyBlocks)
			require.Zero(t, n)
			require.LessOrEqual(t, source.consumed, limit)
		})
	}
}

func TestReadSwitchesToDirectAfterEmptyBlocks(t *testing.T) {
	vc := newTestReadConn(&scriptedReader{
		data: paddingStream(
			paddingBlock(commandPaddingContinue, "", 12),
			paddingBlock(commandPaddingContinue, "padded ", 0),
			paddingBlock(commandPaddingDirect, "last ", 5),
		),
		err: io.ErrUnexpectedEOF, // must not be reached once reads are direct
	})
	vc.input = bytes.NewReader([]byte("input "))
	vc.rawInput = bytes.NewBufferString("rawInput ")
	vc.netConn = readerNetConn{reader: strings.NewReader("direct")}

	received, err := readUntilError(vc, 4096)
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, "padded last input rawInput direct", string(received))
	require.True(t, vc.ReaderReplaceable())
}

func TestReadDirectInSmallChunks(t *testing.T) {
	const input = "input data "
	for _, inline := range []bool{false, true} {
		for _, rawInput := range []string{"", "rawInput data "} {
			// Sizes 1 and len(input) end input right at the end of a chunk.
			for _, size := range []int{1, 4, len(input) - 1, len(input), len(input) + 1, 4096} {
				name := "inline=" + strconv.FormatBool(inline) + "/rawInput=" + strconv.Itoa(len(rawInput)) + "/" + strconv.Itoa(size)
				t.Run(name, func(t *testing.T) {
					vc := newTestReadConn(&scriptedReader{
						data: paddingStream(paddingBlock(commandPaddingDirect, "last ", 5)),
						err:  io.ErrUnexpectedEOF, // must not be reached once reads are direct
					})
					vc.input = bytes.NewReader([]byte(input))
					vc.inputInline = inline
					vc.rawInput = bytes.NewBufferString(rawInput)
					vc.rawInputInline = inline
					vc.netConn = readerNetConn{reader: strings.NewReader("direct")}

					received, err := readUntilError(vc, size)
					require.ErrorIs(t, err, io.EOF)
					require.Equal(t, "last "+input+rawInput+"direct", string(received))
					require.True(t, vc.ReaderReplaceable())
				})
			}
		}
	}
}

func TestReadBufferDefersRawInputWhenInputFillsBuffer(t *testing.T) {
	vc := newTestReadConn(&scriptedReader{err: io.ErrUnexpectedEOF})
	vc.readFilterUUID.Store(false)
	vc.readLastCommand.Store(uint32(commandPaddingDirect))
	vc.input = bytes.NewReader([]byte("input"))
	vc.rawInput = bytes.NewBufferString("raw")
	vc.netConn = readerNetConn{reader: strings.NewReader("direct")}

	buffer := buf.With(make([]byte, len("input")))
	require.NoError(t, vc.ReadBuffer(buffer))
	require.Equal(t, "input", string(buffer.Bytes()))
	require.False(t, vc.ReaderReplaceable()) // rawInput is still pending

	// A buffer that has no room to begin with is still the caller's error.
	require.ErrorIs(t, vc.ReadBuffer(buffer), io.ErrShortBuffer)
	require.Equal(t, "input", string(buffer.Bytes()))

	buffer.Reset()
	require.NoError(t, vc.ReadBuffer(buffer))
	require.Equal(t, "raw", string(buffer.Bytes()))
	require.True(t, vc.ReaderReplaceable())
}

func TestReadKeepsDataReturnedWithError(t *testing.T) {
	errSource := errors.New("source failed")
	const content = "content that arrives together with the error"
	for _, size := range []int{1, 5, 4096} { // smaller and larger than the content
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			vc := newTestReadConn(&scriptedReader{
				data:        paddingStream(paddingBlock(commandPaddingContinue, content, 0)),
				err:         errSource,
				errWithData: true,
			})

			received, err := readUntilError(vc, size)
			require.ErrorIs(t, err, errSource)
			require.Equal(t, content, string(received))

			n, err := vc.Read(make([]byte, size))
			require.Zero(t, n)
			require.ErrorIs(t, err, errSource)
		})
	}
}

func TestReadBufferDoesNotAllocate(t *testing.T) {
	stream := append(paddingBlock(commandPaddingContinue, "", 0), paddingBlock(commandPaddingContinue, "content", 0)...)
	source := &scriptedReader{err: io.EOF}
	vc := newTestReadConn(source)
	vc.readFilterUUID.Store(false)
	buffer := buf.NewSize(1024)
	defer buffer.Release()

	var err error
	allocs := testing.AllocsPerRun(100, func() {
		source.data = stream
		buffer.Reset()
		if readErr := vc.ReadBuffer(buffer); readErr != nil {
			err = readErr
		}
	})
	require.NoError(t, err)
	require.Equal(t, "content", string(buffer.Bytes()))
	require.Zero(t, allocs)
}
