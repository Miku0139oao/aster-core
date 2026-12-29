package outbound

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/dialer"
	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const directLoopbackTestTimeout = 5 * time.Second

func listenDirectLoopbackUDP(t *testing.T) (net.PacketConn, netip.AddrPort) {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = pc.Close() })
	require.NoError(t, pc.SetDeadline(time.Now().Add(directLoopbackTestTimeout)))
	return pc, netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), directTestPort(t, pc.LocalAddr()))
}

func TestDirectUDPLoopback(t *testing.T) {
	t.Run("session relays without sharing the client port", func(t *testing.T) {
		_, client := listenDirectLoopbackUDP(t)
		remote, remoteAddr := listenDirectLoopbackUDP(t)
		direct := NewDirect()
		buf := make([]byte, 64)

		for range 32 {
			pc, err := direct.ListenPacketContext(context.Background(), &C.Metadata{
				NetWork: C.UDP,
				SrcIP:   client.Addr(),
				SrcPort: client.Port(),
				DstIP:   remoteAddr.Addr(),
				DstPort: remoteAddr.Port(),
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = pc.Close() })
			require.NoError(t, pc.SetDeadline(time.Now().Add(directLoopbackTestTimeout)))

			raw, ok := pc.LocalAddr().(interface{ RawAddr() net.Addr })
			require.True(t, ok, "unexpected address type %T", pc.LocalAddr())
			assert.NotEqual(t, client.Port(), directTestPort(t, raw.RawAddr()))

			_, err = pc.WriteTo([]byte("request"), net.UDPAddrFromAddrPort(remoteAddr))
			require.NoError(t, err)
			n, from, err := remote.ReadFrom(buf)
			require.NoError(t, err)
			require.Equal(t, "request", string(buf[:n]))

			_, err = remote.WriteTo([]byte("response"), from)
			require.NoError(t, err)
			n, _, err = pc.ReadFrom(buf)
			require.NoError(t, err)
			require.Equal(t, "response", string(buf[:n]))
		}
	})

	t.Run("packets for the client do not reach the session socket", func(t *testing.T) {
		sender, target := listenDirectLoopbackUDP(t)
		packetDialer := dialer.NewDialer()
		listen := func() (net.PacketConn, error) {
			return packetDialer.ListenPacket(context.Background(), "udp", "", target)
		}

		conflict, err := listen()
		require.NoError(t, err)
		t.Cleanup(func() { _ = conflict.Close() })
		clientPort := directTestPort(t, conflict.LocalAddr())

		calls := 0
		pc, err := listenAvoidingPort(clientPort, func() (net.PacketConn, error) {
			calls++
			if calls == 1 {
				return conflict, nil
			}
			return listen()
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = pc.Close() })
		sessionPort := directTestPort(t, pc.LocalAddr())
		require.NotEqual(t, clientPort, sessionPort)

		// Loopback keeps the order, so the session socket would read the packet
		// for the client first if it received it at all.
		_, err = sender.WriteTo([]byte("client"), net.UDPAddrFromAddrPort(netip.AddrPortFrom(target.Addr(), clientPort)))
		require.NoError(t, err)
		_, err = sender.WriteTo([]byte("session"), net.UDPAddrFromAddrPort(netip.AddrPortFrom(target.Addr(), sessionPort)))
		require.NoError(t, err)

		buf := make([]byte, 64)
		require.NoError(t, pc.SetReadDeadline(time.Now().Add(directLoopbackTestTimeout)))
		n, _, err := pc.ReadFrom(buf)
		require.NoError(t, err)
		assert.Equal(t, "session", string(buf[:n]))
	})
}
