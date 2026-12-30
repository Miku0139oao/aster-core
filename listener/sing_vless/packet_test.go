package sing_vless

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"testing"

	"github.com/Miku0139oao/aster-core/transport/vless"

	"github.com/metacubex/sing/common/buf"
	"github.com/metacubex/sing/common/bufio"
	M "github.com/metacubex/sing/common/metadata"
	N "github.com/metacubex/sing/common/network"
	"github.com/stretchr/testify/require"
)

// oversizedPacketLen does not fit into the buffer used for one packet.
const oversizedPacketLen = 20000

var packetTestDestination = M.ParseSocksaddr("192.0.2.1:443")

// streamNetConn is the reading side of a connection that ends after a fixed
// stream of bytes.
type streamNetConn struct {
	net.Conn
	stream io.Reader
}

func (c *streamNetConn) Read(p []byte) (int, error) { return c.stream.Read(p) }
func (c *streamNetConn) Close() error               { return nil }

// framedConn needs headroom for a frame header in front of every buffer, like a
// WebSocket connection.
type framedConn struct {
	N.ExtendedConn
}

const framedConnHeaderLen = 4

func (c *framedConn) FrontHeadroom() int { return framedConnHeaderLen }

func (c *framedConn) WriteBuffer(buffer *buf.Buffer) error {
	length := buffer.Len()
	binary.BigEndian.PutUint32(buffer.ExtendHeader(framedConnHeaderLen), uint32(length))
	return c.ExtendedConn.WriteBuffer(buffer)
}

func packetTestPayload(size int) []byte {
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	return payload
}

// appendPacketFrame appends payload with its length prefix to stream.
func appendPacketFrame(stream, payload []byte) []byte {
	stream = binary.BigEndian.AppendUint16(stream, uint16(len(payload)))
	return append(stream, payload...)
}

func newPacketTestConn(stream []byte) *serverPacketConn {
	conn := &streamNetConn{stream: bytes.NewReader(stream)}
	return newServerPacketConn(bufio.NewExtendedConn(conn), packetTestDestination)
}

// packetReadResult is what one read returned, whichever method was used.
type packetReadResult struct {
	data []byte
	addr string
}

// packetReaders lists every way to read a packet, together with the number of
// bytes that fit into one read.
var packetReaders = []struct {
	name     string
	capacity int
	read     func(conn *serverPacketConn) (packetReadResult, error)
}{
	{
		name:     "WaitReadPacket",
		capacity: buf.UDPBufferSize,
		read: func(conn *serverPacketConn) (packetReadResult, error) {
			return waitReadTestPacket(conn, N.ReadWaitOptions{})
		},
	},
	{
		name:     "WaitReadPacket with headroom",
		capacity: buf.UDPBufferSize - 48,
		read: func(conn *serverPacketConn) (packetReadResult, error) {
			return waitReadTestPacket(conn, N.ReadWaitOptions{FrontHeadroom: 32, RearHeadroom: 16})
		},
	},
	{
		name:     "ReadPacket",
		capacity: buf.UDPBufferSize,
		read: func(conn *serverPacketConn) (packetReadResult, error) {
			buffer := buf.NewPacket()
			defer buffer.Release()
			destination, err := conn.ReadPacket(buffer)
			if err != nil {
				return packetReadResult{}, err
			}
			return packetReadResult{data: bytes.Clone(buffer.Bytes()), addr: destination.String()}, nil
		},
	},
	{
		name:     "ReadFrom",
		capacity: 1500,
		read: func(conn *serverPacketConn) (packetReadResult, error) {
			p := make([]byte, 1500)
			n, addr, err := conn.ReadFrom(p)
			if err != nil {
				return packetReadResult{}, err
			}
			return packetReadResult{data: p[:n], addr: addr.String()}, nil
		},
	},
}

func waitReadTestPacket(conn *serverPacketConn, options N.ReadWaitOptions) (packetReadResult, error) {
	conn.InitializeReadWaiter(options)
	buffer, destination, err := conn.WaitReadPacket()
	if err != nil {
		return packetReadResult{}, err
	}
	defer buffer.Release()
	return packetReadResult{data: bytes.Clone(buffer.Bytes()), addr: destination.String()}, nil
}

func requirePacket(t *testing.T, want []byte, got packetReadResult, err error) {
	t.Helper()
	require.NoError(t, err)
	require.Equal(t, len(want), len(got.data))
	require.True(t, bytes.Equal(want, got.data), "the payload differs")
	require.Equal(t, packetTestDestination.String(), got.addr)
}

func TestOversizedPacketIsTruncated(t *testing.T) {
	large := packetTestPayload(oversizedPacketLen)
	next := []byte("next")
	stream := appendPacketFrame(appendPacketFrame(nil, large), next)

	for _, reader := range packetReaders {
		t.Run(reader.name, func(t *testing.T) {
			require.Less(t, reader.capacity, oversizedPacketLen)
			conn := newPacketTestConn(stream)
			got, err := reader.read(conn)
			requirePacket(t, large[:reader.capacity], got, err)
			got, err = reader.read(conn)
			requirePacket(t, next, got, err)
			_, err = reader.read(conn)
			require.ErrorIs(t, err, io.EOF)
		})
	}
}

func TestFittingPacketIsComplete(t *testing.T) {
	for _, reader := range packetReaders {
		t.Run(reader.name, func(t *testing.T) {
			packets := [][]byte{
				[]byte("first"),
				packetTestPayload(reader.capacity),
				{},
				[]byte("last"),
			}
			var stream []byte
			for _, packet := range packets {
				stream = appendPacketFrame(stream, packet)
			}
			conn := newPacketTestConn(stream)
			for _, packet := range packets {
				got, err := reader.read(conn)
				requirePacket(t, packet, got, err)
			}
		})
	}
}

func TestIncompletePacketFails(t *testing.T) {
	stream := appendPacketFrame(nil, packetTestPayload(oversizedPacketLen))
	for _, reader := range packetReaders {
		t.Run(reader.name, func(t *testing.T) {
			// The connection ends within the part that is kept, then within the
			// part that is dropped.
			for _, received := range []int{100, oversizedPacketLen - 1} {
				_, err := reader.read(newPacketTestConn(stream[:2+received]))
				require.Error(t, err, "%d bytes received", received)
			}
		})
	}
}

// TestServerPacketConnRepliesOverFraming ensures that WriteTo leaves room for
// the headers of every layer below it. The response header is only needed for the
// first reply.
func TestServerPacketConnRepliesOverFraming(t *testing.T) {
	const replies = 2
	reply := []byte("reply")
	responseHeader := []byte{vless.Version, 0}

	t.Run("plain", func(t *testing.T) {
		capture := &captureNetConn{}
		conn := newServerPacketConn(&serverConn{ExtendedConn: bufio.NewExtendedConn(capture)}, packetTestDestination)
		want := bytes.Clone(responseHeader)
		for range replies {
			n, err := conn.WriteTo(reply, nil)
			require.NoError(t, err)
			require.Equal(t, len(reply), n)
			want = appendPacketFrame(want, reply)
		}
		require.Equal(t, want, capture.data)
	})

	t.Run("framed", func(t *testing.T) {
		capture := &captureNetConn{}
		framed := &framedConn{ExtendedConn: bufio.NewExtendedConn(capture)}
		conn := newServerPacketConn(&serverConn{ExtendedConn: framed}, packetTestDestination)
		var want []byte
		for i := range replies {
			n, err := conn.WriteTo(reply, nil)
			require.NoError(t, err)
			require.Equal(t, len(reply), n)
			var frame []byte
			if i == 0 {
				frame = append(frame, responseHeader...)
			}
			frame = appendPacketFrame(frame, reply)
			want = binary.BigEndian.AppendUint32(want, uint32(len(frame)))
			want = append(want, frame...)
		}
		require.Equal(t, want, capture.data)
	})
}
