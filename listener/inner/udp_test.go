package inner

import (
	"bytes"
	"net"
	"testing"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/stretchr/testify/require"
)

const (
	// oversizedPacketLen does not fit into the buffer that the tests read into.
	oversizedPacketLen = 20000
	readBufferLen      = 1500
)

type testReply struct {
	data []byte
	addr *net.UDPAddr
}

// replyTunnel answers every packet with a fixed list of replies.
type replyTunnel struct {
	replies []testReply
}

func (t replyTunnel) HandleTCPConn(conn net.Conn, _ *C.Metadata) { _ = conn.Close() }

func (t replyTunnel) HandleUDPPacket(packet C.UDPPacket, _ *C.Metadata) {
	defer packet.Drop()
	for _, reply := range t.replies {
		_, _ = packet.WriteBack(reply.data, reply.addr)
	}
}

func (t replyTunnel) NatTable() C.NatTable { return nil }

func testPayload(size int) []byte {
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	return payload
}

// requestReplies sends one packet through a tunnel that answers with replies.
func requestReplies(t *testing.T, replies ...testReply) net.PacketConn {
	t.Helper()
	conn, target, err := HandleUdp(replyTunnel{replies: replies}, "udp", "192.0.2.1:53", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	n, err := conn.WriteTo([]byte("request"), target)
	require.NoError(t, err)
	require.Equal(t, len("request"), n)
	return conn
}

func requireReply(t *testing.T, conn net.PacketConn, want []byte, addr *net.UDPAddr) {
	t.Helper()
	buffer := make([]byte, readBufferLen)
	n, from, err := conn.ReadFrom(buffer)
	require.NoError(t, err)
	require.Equal(t, len(want), n)
	require.True(t, bytes.Equal(want, buffer[:n]), "the payload differs")
	require.Equal(t, addr.String(), from.String())
}

func TestOversizedPacketIsTruncated(t *testing.T) {
	large := testReply{data: testPayload(oversizedPacketLen), addr: &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}}
	next := testReply{data: []byte("next"), addr: &net.UDPAddr{IP: net.IPv4(192, 0, 2, 2), Port: 5353}}

	conn := requestReplies(t, large, next)
	requireReply(t, conn, large.data[:readBufferLen], large.addr)
	requireReply(t, conn, next.data, next.addr)
}

func TestFittingPacketIsComplete(t *testing.T) {
	addr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}
	replies := []testReply{
		{data: []byte("first"), addr: addr},
		{data: testPayload(readBufferLen), addr: addr},
		{data: []byte("last"), addr: addr},
	}

	conn := requestReplies(t, replies...)
	for _, reply := range replies {
		requireReply(t, conn, reply.data, reply.addr)
	}
}
