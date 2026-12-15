package dns

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/resolver"

	D "github.com/miekg/dns"
)

type testDNSService struct {
	once    atomic.Bool
	started chan struct{}
	release chan struct{}
	answer  net.IP
}

var _ resolver.Service = (*testDNSService)(nil)

func (s *testDNSService) ServeMsg(_ context.Context, msg *D.Msg) (*D.Msg, error) {
	if s.release != nil && s.once.CompareAndSwap(false, true) {
		if s.started != nil {
			select {
			case s.started <- struct{}{}:
			default:
			}
		}
		<-s.release
	}
	resp := new(D.Msg)
	resp.SetReply(msg)
	if s.answer != nil && len(msg.Question) > 0 && msg.Question[0].Qtype == D.TypeA {
		resp.Answer = append(resp.Answer, &D.A{
			Hdr: D.RR_Header{Name: msg.Question[0].Name, Rrtype: D.TypeA, Class: D.ClassINET, Ttl: 60},
			A:   s.answer,
		})
	}
	return resp, nil
}

type testDNSPacketWriter struct {
	msg *D.Msg
}

func (w *testDNSPacketWriter) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 53}
}

func (w *testDNSPacketWriter) RemoteAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5353}
}

func (w *testDNSPacketWriter) WriteMsg(m *D.Msg) error {
	w.msg = m
	return nil
}

func (w *testDNSPacketWriter) Write([]byte) (int, error) { return 0, nil }
func (w *testDNSPacketWriter) Close() error              { return nil }
func (w *testDNSPacketWriter) TsigStatus() error         { return nil }
func (w *testDNSPacketWriter) TsigTimersOnly(bool)       {}
func (w *testDNSPacketWriter) Hijack()                   {}

// testListenConfig binds the requested servers on loopback ephemeral ports
// instead of the configured address so tests never race on fixed ports.
type testListenConfig struct {
	mu      sync.Mutex
	lastUDP string
	lastTCP string
}

func (l *testListenConfig) Listen(ctx context.Context, network, _ string) (net.Listener, error) {
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, network, "127.0.0.1:0")
	if err == nil {
		l.mu.Lock()
		l.lastTCP = listener.Addr().String()
		l.mu.Unlock()
	}
	return listener, err
}

func (l *testListenConfig) ListenPacket(ctx context.Context, network, _ string) (net.PacketConn, error) {
	var lc net.ListenConfig
	pc, err := lc.ListenPacket(ctx, network, "127.0.0.1:0")
	if err == nil {
		l.mu.Lock()
		l.lastUDP = pc.LocalAddr().String()
		l.mu.Unlock()
	}
	return pc, err
}

func (l *testListenConfig) addresses() (udp, tcp string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lastUDP, l.lastTCP
}

// TestReCreateServerSameAddressReloadRace swaps the resolver service on an
// unchanged listen address while ServeDNS handlers are running and while a
// request is blocked inside the old service. Run with -race.
func TestReCreateServerSameAddressReloadRace(t *testing.T) {
	const addr = "127.0.0.1:5300"
	lc := &testListenConfig{}

	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()

	started := make(chan struct{}, 1)
	svc1 := &testDNSService{started: started, release: release}
	svc2 := &testDNSService{}

	ReCreateServer(addr, lc, svc1)
	t.Cleanup(func() { ReCreateServer("", nil, nil) })

	serverMux.Lock()
	handler := server.UDPHandler()
	serverMux.Unlock()

	query := new(D.Msg)
	query.SetQuestion("race.example.", D.TypeA)

	blockedDone := make(chan struct{})
	go func() {
		defer close(blockedDone)
		handler.ServeDNS(&testDNSPacketWriter{}, query)
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked query did not reach the first service")
	}

	stop := make(chan struct{})
	var stopOnce sync.Once
	stopLoop := func() { stopOnce.Do(func() { close(stop) }) }
	defer stopLoop()

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := &testDNSPacketWriter{}
			for {
				select {
				case <-stop:
					return
				default:
					handler.ServeDNS(w, query)
				}
			}
		}()
	}

	// Swap the service on the unchanged address while handlers load it.
	for i := 0; i < 2000; i++ {
		if i%2 == 0 {
			ReCreateServer(addr, lc, svc2)
		} else {
			ReCreateServer(addr, lc, svc1)
		}
	}

	stopLoop()
	wg.Wait()
	unblock()
	select {
	case <-blockedDone:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked query did not finish after unblock")
	}
}

// TestReCreateServerRapidAddressChanges performs two consecutive reloads with
// different addresses and checks that only the second listener survives.
func TestReCreateServerRapidAddressChanges(t *testing.T) {
	const addr1 = "127.0.0.1:5301"
	const addr2 = "127.0.0.1:5302"
	lc := &testListenConfig{}

	svc1 := &testDNSService{answer: net.IPv4(192, 0, 2, 1).To4()}
	svc2 := &testDNSService{answer: net.IPv4(192, 0, 2, 2).To4()}

	ReCreateServer(addr1, lc, svc1)
	t.Cleanup(func() { ReCreateServer("", nil, nil) })
	udpAddr1, tcpAddr1 := lc.addresses()
	ReCreateServer(addr2, lc, svc2)
	udpAddr2, tcpAddr2 := lc.addresses()

	serverMux.Lock()
	udpServer, tcpServer := server.udpServer, server.tcpServer
	serverMux.Unlock()
	if udpServer == nil || tcpServer == nil {
		t.Fatal("second ReCreateServer did not leave UDP and TCP listeners")
	}
	if udpServer.Addr != addr2 || tcpServer.Addr != addr2 {
		t.Fatalf("listeners point at %q/%q, want %q", udpServer.Addr, tcpServer.Addr, addr2)
	}

	expectAnswer := func(network, addr string, want net.IP) {
		t.Helper()
		client := &D.Client{Net: network, Timeout: 5 * time.Second}
		q := new(D.Msg)
		q.SetQuestion("final.example.", D.TypeA)
		resp, _, err := client.Exchange(q, addr)
		if err != nil {
			t.Fatalf("%s query to %s failed: %v", network, addr, err)
		}
		if len(resp.Answer) != 1 {
			t.Fatalf("%s answer count = %d, want 1", network, len(resp.Answer))
		}
		a, ok := resp.Answer[0].(*D.A)
		if !ok || !a.A.Equal(want) {
			t.Fatalf("%s answer = %v, want %v", network, resp.Answer, want)
		}
	}
	expectAnswer("udp", udpAddr2, svc2.answer)
	expectAnswer("tcp", tcpAddr2, svc2.answer)

	// The listeners from the first reload must not survive.
	if conn, err := net.DialTimeout("tcp", tcpAddr1, time.Second); err == nil {
		_ = conn.Close()
		t.Fatalf("old listener on %s survived the address change", tcpAddr1)
	}
	if pc, err := net.ListenPacket("udp", udpAddr1); err != nil {
		t.Fatalf("old UDP listener on %s survived the address change: %v", udpAddr1, err)
	} else {
		_ = pc.Close()
	}

	ReCreateServer("", nil, nil)
	if conn, err := net.DialTimeout("tcp", tcpAddr2, time.Second); err == nil {
		_ = conn.Close()
		t.Fatalf("listener on %s survived ReCreateServer disable", tcpAddr2)
	}
	serverMux.Lock()
	udpServer, tcpServer = server.udpServer, server.tcpServer
	serverMux.Unlock()
	if udpServer != nil || tcpServer != nil {
		t.Fatalf("listener state not cleared: udp=%v tcp=%v", udpServer, tcpServer)
	}
}
