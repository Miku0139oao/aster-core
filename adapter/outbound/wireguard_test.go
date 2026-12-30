package outbound

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	N "github.com/Miku0139oao/aster-core/common/net"
	"github.com/Miku0139oao/aster-core/component/wgbind"
	C "github.com/Miku0139oao/aster-core/constant"

	amneziav3 "github.com/metacubex/amneziawg-go/device"
	amnezia "github.com/metacubex/amneziawg-go/device_v1"
	M "github.com/metacubex/sing/common/metadata"
	"github.com/metacubex/wireguard-go/device"
)

const (
	wgTestTimeout  = 20 * time.Second
	wgTestEchoPort = 7000
)

var (
	wgTestServerIP = netip.MustParseAddr("172.16.0.1")
	wgTestClientIP = netip.MustParseAddr("172.16.0.2") // the address of validWireGuardOption
)

// wgTestServerDialer hands out a socket opened by the test, so its port is
// known before the server device starts. After an error it reopens that port.
type wgTestServerDialer struct {
	prepared atomic.Pointer[net.UDPConn]
	address  netip.AddrPort
}

func (d *wgTestServerDialer) DialContext(context.Context, string, M.Socksaddr) (net.Conn, error) {
	return nil, errors.New("the server only listens")
}

func (d *wgTestServerDialer) ListenPacket(context.Context, M.Socksaddr) (net.PacketConn, error) {
	if socket := d.prepared.Swap(nil); socket != nil {
		return socket, nil
	}
	socket, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(d.address))
	if err != nil {
		return nil, err
	}
	return socket, nil
}

// wgTestProxyDialer returns what a dialer-proxy returns: a connection bound to
// the server address on top of a packet connection that is not connected.
type wgTestProxyDialer struct {
	dials atomic.Int32
}

func (d *wgTestProxyDialer) DialContext(_ context.Context, _, address string) (net.Conn, error) {
	remote, err := net.ResolveUDPAddr("udp4", address)
	if err != nil {
		return nil, err
	}
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	d.dials.Add(1)
	return N.NewBindPacketConn(pc, remote), nil
}

func (d *wgTestProxyDialer) ListenPacket(context.Context, string, string, netip.AddrPort) (net.PacketConn, error) {
	return nil, errors.New("a single peer is dialed")
}

func newWGTestKey(t *testing.T) *ecdh.PrivateKey {
	t.Helper()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// startWGTestServer runs a device that accepts clientKey and echoes datagrams
// sent to wgTestEchoPort inside the tunnel. It returns the endpoint to dial.
func startWGTestServer(t *testing.T, serverKey *ecdh.PrivateKey, clientKey *ecdh.PublicKey, amneziaOption *AmneziaWGOption) netip.AddrPort {
	t.Helper()
	socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = socket.Close() })
	address := socket.LocalAddr().(*net.UDPAddr).AddrPort()

	stack, err := newIPStack(IPStackOption{Mode: ipStackMips}, []netip.Prefix{netip.PrefixFrom(wgTestServerIP, 32)}, 1408)
	if err != nil {
		t.Fatal(err)
	}
	tunDevice, err := newWireguardDevice(stack)
	if err != nil {
		_ = stack.Close()
		t.Fatal(err)
	}

	serverDialer := &wgTestServerDialer{address: address}
	serverDialer.prepared.Store(socket)
	bind := wgbind.New(context.Background(), wgSingErrorHandler{"wg-test-server"}, serverDialer, false, netip.AddrPort{}, [3]uint8{})

	conf := "private_key=" + hex.EncodeToString(serverKey.Bytes()) + "\n"
	logger := device.NewLogger(device.LogLevelSilent, "")
	var server wireguardGoDevice
	if amneziaOption == nil {
		server = device.NewDevice(tunDevice, bind, logger, 1)
	} else {
		bind.SetParseReserved(false)
		conf += fmt.Sprintf("s1=%d\ns2=%d\nh1=%s\nh2=%s\nh3=%s\nh4=%s\n",
			amneziaOption.S1, amneziaOption.S2, amneziaOption.H1, amneziaOption.H2, amneziaOption.H3, amneziaOption.H4)
		if amneziaOption.Version == 3 {
			server = amneziav3.NewDevice(tunDevice, bind, logger, 1)
		} else {
			server = amnezia.NewDevice(tunDevice, bind, logger, 1)
		}
	}
	t.Cleanup(server.Close)
	conf += "public_key=" + hex.EncodeToString(clientKey.Bytes()) + "\n"
	conf += "allowed_ip=" + netip.PrefixFrom(wgTestClientIP, 32).String() + "\n"
	if err = server.IpcSet(conf); err != nil {
		t.Fatal(err)
	}
	if err = tunDevice.Start(); err != nil {
		t.Fatal(err)
	}

	echo, err := tunDevice.ListenUDP(context.Background(), "udp", netip.AddrPortFrom(wgTestServerIP, wgTestEchoPort))
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		buffer := make([]byte, 2048)
		for {
			n, from, err := echo.ReadFrom(buffer)
			if err != nil {
				return // the device was closed
			}
			_, _ = echo.WriteTo(buffer[:n], from)
		}
	}()
	return address
}

// checkWGTestEcho sends count datagrams at once and waits for all of them to
// come back. Both devices start in the background and drop packets until they
// are up, so whatever is missing after a round is sent again.
func checkWGTestEcho(t *testing.T, pc net.PacketConn, count int) {
	t.Helper()
	destination := net.UDPAddrFromAddrPort(netip.AddrPortFrom(wgTestServerIP, wgTestEchoPort))
	missing := make(map[string]struct{}, count)
	for i := range count {
		missing[fmt.Sprintf("datagram-%d", i)] = struct{}{}
	}
	deadline := time.Now().Add(wgTestTimeout)
	buffer := make([]byte, 2048)
	for len(missing) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d datagrams did not come back within %v", len(missing), count, wgTestTimeout)
		}
		for payload := range missing {
			if _, err := pc.WriteTo([]byte(payload), destination); err != nil {
				t.Fatalf("write: %v", err)
			}
		}
		if err := pc.SetReadDeadline(time.Now().Add(500 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		for len(missing) > 0 {
			n, _, err := pc.ReadFrom(buffer)
			if err != nil {
				var netErr net.Error
				if errors.As(err, &netErr) && netErr.Timeout() {
					break
				}
				t.Fatalf("read: %v", err)
			}
			delete(missing, string(buffer[:n]))
		}
	}
}

func TestWireGuardHandshake(t *testing.T) {
	newAmneziaOption := func(version int) *AmneziaWGOption {
		return &AmneziaWGOption{
			Version: version,
			JC:      4,
			JMin:    40,
			JMax:    70,
			S1:      15,
			S2:      20,
			H1:      "1001",
			H2:      "1002",
			H3:      "1003",
			H4:      "1004",
		}
	}
	testCases := []struct {
		name    string
		amnezia *AmneziaWGOption
		proxied bool
	}{
		{name: "wireguard"},
		{name: "amneziawg v1", amnezia: newAmneziaOption(0)},
		{name: "amneziawg v3", amnezia: newAmneziaOption(3)},
		{name: "wireguard behind a dialer-proxy", proxied: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			serverKey, clientKey := newWGTestKey(t), newWGTestKey(t)
			address := startWGTestServer(t, serverKey, clientKey.PublicKey(), tc.amnezia)

			option := validWireGuardOption()
			option.Server = address.Addr().String()
			option.Port = int(address.Port())
			option.PrivateKey = base64.StdEncoding.EncodeToString(clientKey.Bytes())
			option.PublicKey = base64.StdEncoding.EncodeToString(serverKey.PublicKey().Bytes())
			option.UDP = true
			option.IPStack = IPStackOption{Mode: ipStackMips}
			option.AmneziaWGOption = tc.amnezia
			proxyDialer := new(wgTestProxyDialer)
			if tc.proxied {
				option.DialerForAPI = proxyDialer
			}

			proxy, err := NewWireGuard(option)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = proxy.Close() })
			ctx, cancel := context.WithTimeout(context.Background(), wgTestTimeout)
			defer cancel()
			pc, err := proxy.ListenPacketContext(ctx, &C.Metadata{
				NetWork: C.UDP,
				DstIP:   wgTestServerIP,
				DstPort: wgTestEchoPort,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer pc.Close()

			// Two full batches in each direction, after the handshake.
			checkWGTestEcho(t, pc, 1)
			checkWGTestEcho(t, pc, 64)
			if tc.proxied && proxyDialer.dials.Load() == 0 {
				t.Fatal("the configured dialer was not used")
			}
		})
	}
}
