package trojan

import (
	"bufio"
	"io"
	"net"
	"os"
	"testing"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/transport/shadowsocks/core"
	"github.com/Miku0139oao/aster-core/transport/trojan"

	"github.com/metacubex/http"
	"github.com/stretchr/testify/require"
)

func TestPlainGetReturnsBadRequest(t *testing.T) {
	tunnel := &echoTunnel{}
	conn := dialTestServer(t, startTestServer(t, LC.TrojanServer{AllowInsecure: true, WsPath: testWsPath}, tunnel))
	require.NoError(t, conn.SetDeadline(time.Now().Add(testWaitLimit)))
	_, err := io.WriteString(conn, "GET "+testWsPath+" HTTP/1.1\r\nHost: localhost\r\n\r\n")
	require.NoError(t, err)
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusBadRequest, response.StatusCode)
	require.Zero(t, tunnel.relayed.Load())

	// The rejected request leaves the connection usable for an upgrade.
	stream := openTestWebsocket(t, conn)
	writeTestRequest(t, stream, trojan.CommandTCP)
	requireEcho(t, conn, stream, "upgraded")
	require.EqualValues(t, 1, tunnel.relayed.Load())
}

// peekingTunnel starts like the real tunnel, which reads with a short deadline
// before it relays anything, and echoes afterwards.
type peekingTunnel struct {
	echoTunnel
	peeked chan error
}

func (p *peekingTunnel) HandleTCPConn(conn net.Conn, metadata *C.Metadata) {
	_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	_, err := conn.Read(make([]byte, 1))
	_ = conn.SetReadDeadline(time.Time{})
	p.peeked <- err
	p.echoTunnel.HandleTCPConn(conn, metadata)
}

// recordConn keeps what is written instead of sending it. Reads are passed on.
type recordConn struct {
	net.Conn
	written []byte
}

func (c *recordConn) Write(p []byte) (int, error) {
	c.written = append(c.written, p...)
	return len(p), nil
}

func TestShadowsocksOptionSurvivesReadDeadline(t *testing.T) {
	const message = "a record that arrives in two parts"
	for _, tc := range []struct {
		name string
		late int // bytes of the record that arrive after the deadline
	}{
		{"payload", 5},
		{"length", len(message) + 16 + 16 + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tunnel := &peekingTunnel{peeked: make(chan error, 1)}
			conn := dialTestServer(t, startTestServer(t, LC.TrojanServer{
				TrojanSSOption: LC.TrojanSSOption{Enabled: true, Method: testCipher, Password: testPassword},
			}, tunnel))
			require.NoError(t, conn.SetDeadline(time.Now().Add(testWaitLimit)))

			cipher, err := core.PickCipher(testCipher, nil, testPassword)
			require.NoError(t, err)
			recorder := &recordConn{Conn: conn}
			stream := cipher.StreamConn(recorder)
			writeTestRequest(t, stream, trojan.CommandTCP)
			_, err = stream.Write([]byte(message))
			require.NoError(t, err)

			split := len(recorder.written) - tc.late
			_, err = conn.Write(recorder.written[:split])
			require.NoError(t, err)
			select {
			case err = <-tunnel.peeked:
				require.ErrorIs(t, err, os.ErrDeadlineExceeded)
			case <-time.After(testWaitLimit):
				t.Fatal("the request did not reach the tunnel")
			}
			_, err = conn.Write(recorder.written[split:])
			require.NoError(t, err)

			reply := make([]byte, len(message))
			_, err = io.ReadFull(stream, reply)
			require.NoError(t, err)
			require.Equal(t, message, string(reply))
		})
	}
}
