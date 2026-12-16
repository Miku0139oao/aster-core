package tunnel

import (
	"context"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/resolver"
	C "github.com/Miku0139oao/aster-core/constant"
)

type precheckTestMapper struct {
	mu     sync.RWMutex
	fakes  map[netip.Addr]string
	calls  atomic.Int64
	fakeIP bool
}

func (m *precheckTestMapper) FakeIPEnabled() bool  { return true }
func (m *precheckTestMapper) MappingEnabled() bool { return true }
func (m *precheckTestMapper) IsFakeIP(ip netip.Addr) bool {
	if m.fakeIP {
		return ip.Is4() && ip.As4()[0] == 198 && ip.As4()[1] == 18
	}
	m.mu.RLock()
	_, ok := m.fakes[ip]
	m.mu.RUnlock()
	return ok
}
func (*precheckTestMapper) IsFakeBroadcastIP(netip.Addr) bool { return false }
func (m *precheckTestMapper) IsExistFakeIP(ip netip.Addr) bool {
	m.mu.RLock()
	_, ok := m.fakes[ip]
	m.mu.RUnlock()
	return ok
}

func (m *precheckTestMapper) FindHostByIP(ip netip.Addr) (string, bool) {
	m.calls.Add(1)
	m.mu.RLock()
	host, ok := m.fakes[ip]
	m.mu.RUnlock()
	return host, ok
}
func (*precheckTestMapper) FlushFakeIP() error                { return nil }
func (*precheckTestMapper) InsertHostByIP(netip.Addr, string) {}
func (*precheckTestMapper) StoreFakePoolState()               {}

type precheckUDPConn struct {
	writes    atomic.Int64
	closeOnce sync.Once
	closed    chan struct{}
}

func newPrecheckUDPConn() *precheckUDPConn {
	return &precheckUDPConn{closed: make(chan struct{})}
}

func (p *precheckUDPConn) WriteTo(b []byte, _ net.Addr) (int, error) {
	p.writes.Add(1)
	return len(b), nil
}

func (p *precheckUDPConn) Close() error {
	p.closeOnce.Do(func() { close(p.closed) })
	return nil
}
func (p *precheckUDPConn) LocalAddr() net.Addr                    { return &net.UDPAddr{} }
func (p *precheckUDPConn) SetDeadline(time.Time) error            { return nil }
func (p *precheckUDPConn) SetReadDeadline(time.Time) error        { return nil }
func (p *precheckUDPConn) SetWriteDeadline(time.Time) error       { return nil }
func (p *precheckUDPConn) ReadFrom([]byte) (int, net.Addr, error) { return 0, nil, net.ErrClosed }
func (p *precheckUDPConn) WaitReadFrom() ([]byte, func(), net.Addr, error) {
	<-p.closed
	return nil, nil, nil, net.ErrClosed
}
func (p *precheckUDPConn) ResolveUDP(context.Context, *C.Metadata) error { return nil }
func (p *precheckUDPConn) Chains() C.Chain                               { return C.Chain{"DIRECT"} }
func (p *precheckUDPConn) ProviderChains() C.Chain                       { return nil }
func (p *precheckUDPConn) AppendToChains(C.ProxyAdapter)                 {}
func (p *precheckUDPConn) RemoteDestination() string                     { return "" }

// resolveDirectUDPAdapter resolves the metadata's destination like a real
// outbound does, so the sender can cache the destination mapping.
type resolveDirectUDPAdapter struct {
	benchmarkAdapter
	pc        *precheckUDPConn
	resolved  netip.Addr
	listenCnt atomic.Int64
}

func (a *resolveDirectUDPAdapter) ListenPacketContext(_ context.Context, metadata *C.Metadata) (C.PacketConn, error) {
	a.listenCnt.Add(1)
	metadata.DstIP = a.resolved
	return a.pc, nil
}

type precheckPacket struct {
	data  []byte
	local net.Addr
}

func (p *precheckPacket) Data() []byte                            { return p.data }
func (p *precheckPacket) WriteBack([]byte, net.Addr) (int, error) { return 0, nil }
func (p *precheckPacket) Drop()                                   {}
func (p *precheckPacket) LocalAddr() net.Addr                     { return p.local }

func setupPrecheckUDPTest(t *testing.T, adapter C.Proxy, mapper resolver.Enhancer) {
	t.Helper()
	oldStatus := Status()
	OnRunning()
	oldMode := Mode()
	oldProxies, oldProviders := proxies, providers
	oldRules, oldSubRules, oldRuleProviders := rules, subRules, ruleProviders
	oldMapper := resolver.DefaultHostMapper
	resolver.DefaultHostMapper = mapper
	t.Cleanup(func() {
		resolver.DefaultHostMapper = oldMapper
		restoreTunnelStatus(oldStatus)
		SetMode(oldMode)
		UpdateProxies(oldProxies, oldProviders)
		UpdateRules(oldRules, oldSubRules, oldRuleProviders)
	})
	UpdateProxies(map[string]C.Proxy{adapter.Name(): adapter}, nil)
	UpdateRules(nil, nil, nil)
	SetMode(Direct)
}

func newPrecheckMetadata(srcPort uint16, dstIP netip.Addr, dstPort uint16) *C.Metadata {
	return &C.Metadata{
		NetWork: C.UDP,
		Type:    C.TUN,
		SrcIP:   netip.MustParseAddr("192.168.1.128"),
		SrcPort: srcPort,
		DstIP:   dstIP,
		DstPort: dstPort,
	}
}

func TestHandleUDPConnLoadedFlowSkipsFakeIPLookup(t *testing.T) {
	fakeIP := netip.MustParseAddr("198.18.0.4")
	mapper := &precheckTestMapper{fakes: map[netip.Addr]string{fakeIP: "fake.example.com"}}
	pc := newPrecheckUDPConn()
	t.Cleanup(func() { _ = pc.Close() })
	adapter := &resolveDirectUDPAdapter{pc: pc, resolved: netip.MustParseAddr("203.0.113.7")}
	setupPrecheckUDPTest(t, adapter, mapper)

	const packets = 50
	deadline := time.Now().Add(2 * time.Second)
	for i := 0; i < packets; i++ {
		metadata := newPrecheckMetadata(55231, fakeIP, 5353)
		handleUDPConn(C.NewPacketAdapter(&precheckPacket{
			data:  []byte{1},
			local: net.UDPAddrFromAddrPort(netip.MustParseAddrPort("192.168.1.128:55231")),
		}, metadata))
		// The sender queue is deliberately small and non-blocking (drops when
		// full), so drain each packet before enqueueing the next one.
		for pc.writes.Load() < int64(i+1) && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if pc.writes.Load() < int64(i+1) {
			break
		}
	}
	key := C.NewPacketAdapter(&precheckPacket{
		data:  []byte{1},
		local: net.UDPAddrFromAddrPort(netip.MustParseAddrPort("192.168.1.128:55231")),
	}, newPrecheckMetadata(55231, fakeIP, 5353)).Key()
	t.Cleanup(func() { natTable.Delete(key) })
	if got := pc.writes.Load(); got != packets {
		t.Fatalf("flow wrote %d/%d packets", got, packets)
	}
	// One lookup for preCheckMetadata on flow creation and one for
	// preHandleMetadata in the dial path. Established packets must not look
	// the fake-IP mapping up again.
	if calls := mapper.calls.Load(); calls > 4 {
		t.Fatalf("FindHostByIP called %d times for %d packets; loaded flow re-checked per packet", calls, packets)
	}
}

func TestHandleUDPConnRejectsMissingFakeIPOnFlowCreation(t *testing.T) {
	fakeIP := netip.MustParseAddr("198.18.0.9")
	mapper := &precheckTestMapper{fakes: map[netip.Addr]string{}, fakeIP: true}
	pc := newPrecheckUDPConn()
	t.Cleanup(func() { _ = pc.Close() })
	adapter := &resolveDirectUDPAdapter{pc: pc, resolved: netip.MustParseAddr("203.0.113.8")}
	setupPrecheckUDPTest(t, adapter, mapper)

	before := natTable.Size()
	metadata := newPrecheckMetadata(55232, fakeIP, 5353)
	key := C.NewPacketAdapter(&precheckPacket{
		data:  []byte{1},
		local: net.UDPAddrFromAddrPort(netip.MustParseAddrPort("192.168.1.128:55232")),
	}, metadata).Key()
	handleUDPConn(C.NewPacketAdapter(&precheckPacket{
		data:  []byte{1},
		local: net.UDPAddrFromAddrPort(netip.MustParseAddrPort("192.168.1.128:55232")),
	}, metadata))

	defer natTable.Delete(key)
	time.Sleep(20 * time.Millisecond)
	if got := natTable.Size(); got != before {
		t.Fatalf("rejected flow left a NAT entry: size %d -> %d", before, got)
	}
	if adapter.listenCnt.Load() != 0 {
		t.Fatal("adapter was dialed for a missing fake-IP mapping")
	}
}
