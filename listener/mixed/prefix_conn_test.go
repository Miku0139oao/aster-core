package mixed

import (
	"net"
	"testing"

	N "github.com/Miku0139oao/aster-core/common/net"

	"github.com/metacubex/sing/common"
	"github.com/metacubex/sing/common/network"
	"github.com/stretchr/testify/require"
)

func TestPrefixConnUnwrapsToUnderlyingConn(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	client, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer client.Close()
	_, err = client.Write([]byte("y"))
	require.NoError(t, err)
	server := <-accepted
	defer server.Close()

	prefixed := &prefixConn{Conn: server, head: 'x'}
	// Until the buffered head byte is consumed, reads must stay on prefixConn.
	require.False(t, prefixed.ReaderReplaceable())
	require.True(t, prefixed.WriterReplaceable())

	buffered := N.NewBufferedConn(prefixed)
	buf := make([]byte, 1)
	n, err := buffered.Read(buf)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, byte('x'), buf[0])
	// The peeked byte still buffered above prefixConn keeps the reader attached.
	require.False(t, buffered.ReaderReplaceable())
	n, err = buffered.Read(buf)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, byte('y'), buf[0])
	require.True(t, buffered.ReaderReplaceable())

	// sing's Cast chain must reach the underlying TCP conn so CloseWrite is found.
	_, ok := common.Cast[network.WriteCloser](buffered)
	require.True(t, ok)
	_, ok = network.UnwrapReader(buffered).(*net.TCPConn)
	require.True(t, ok)
	_, ok = network.UnwrapWriter(buffered).(*net.TCPConn)
	require.True(t, ok)
}
