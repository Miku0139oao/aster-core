package tunnel

import (
	"context"
	"encoding/binary"
	"errors"
	"math/rand"
	"net"
	"net/netip"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Miku0139oao/aster-core/component/nat"
	"github.com/Miku0139oao/aster-core/component/resolver"
	"github.com/Miku0139oao/aster-core/component/sniffer"
	C "github.com/Miku0139oao/aster-core/constant"
	snifferTypes "github.com/Miku0139oao/aster-core/constant/sniffer"
	"github.com/Miku0139oao/aster-core/tunnel/statistic"
)

// referenceWorkerQueueCapacity is the queue length of one worker in the previous
// packet path.
const referenceWorkerQueueCapacity = 64

// referenceUDPPipeline is the previous packet path, with shorter worker queues.
type referenceUDPPipeline struct {
	queues []chan C.PacketAdapter
}

func newReferenceUDPPipeline(tb testing.TB) *referenceUDPPipeline {
	tb.Helper()
	pipeline := &referenceUDPPipeline{queues: make([]chan C.PacketAdapter, len(initUDPQueuesForTest()))}
	var workers sync.WaitGroup
	for i := range pipeline.queues {
		queue := make(chan C.PacketAdapter, referenceWorkerQueueCapacity)
		pipeline.queues[i] = queue
		workers.Add(1)
		go func() {
			defer workers.Done()
			for packet := range queue {
				referenceHandleUDPConn(packet)
			}
		}()
	}
	tb.Cleanup(func() {
		for _, queue := range pipeline.queues {
			close(queue)
		}
		workers.Wait()
	})
	return pipeline
}

func (p *referenceUDPPipeline) handle(packet C.UDPPacket, metadata *C.Metadata) {
	packetAdapter := C.NewPacketAdapter(packet, metadata)

	select {
	case p.queues[udpQueueIndex(packetAdapter.Key())] <- packetAdapter:
	default:
		packetAdapter.Drop()
	}
}

func referenceHandleUDPConn(packet C.PacketAdapter) {
	if !isHandle(packet.Metadata().Type) {
		packet.Drop()
		return
	}

	metadata := packet.Metadata()
	if !metadata.Valid() {
		packet.Drop()
		return
	}
	fixMetadata(metadata)

	key := packet.Key()
	if !key.IsValid() {
		packet.Drop()
		return
	}
	sender, loaded, admitted := natTable.GetOrCreate(key, func() C.PacketSender {
		sender := newPacketSender()
		state := snifferState.Load()
		if state != nil && state.enabled && state.dispatcher != nil {
			return state.dispatcher.UDPSniff(packet, sender)
		}
		return sender
	})
	if !admitted {
		packet.Drop()
		return
	}
	if !loaded {
		if err := preCheckMetadata(metadata); err != nil {
			sender.Close()
			natTable.Delete(key)
			packet.Drop()
			return
		}
		dial := func() (C.PacketConn, C.WriteBackProxy, error) {
			originMetadata := metadata
			metadata = metadata.Clone()

			if err := sender.DoSniff(metadata); err != nil {
				return nil, nil, err
			}
			if err := preHandleMetadata(metadata); err != nil {
				return nil, nil, err
			}
			proxy, rule, err := resolveMetadata(metadata)
			if err != nil {
				return nil, nil, err
			}

			dialMetadata := metadata.Pure()
			ctx, cancel := context.WithTimeout(context.Background(), C.DefaultUDPTimeout)
			defer cancel()
			rawPc, err := retry(ctx, func(ctx context.Context) (C.PacketConn, error) {
				return proxy.ListenPacketContext(ctx, dialMetadata)
			}, nil)
			if err != nil {
				return nil, nil, err
			}

			pc := statistic.NewUDPTracker(rawPc, statistic.DefaultManager, metadata, rule, 0, 0, true)

			sender.AddMapping(originMetadata, dialMetadata)
			oAddrPort := dialMetadata.AddrPort()
			writeBackProxy := nat.NewWriteBackProxy(packet.WriteBackTarget())

			go handleUDPToLocal(writeBackProxy, pc, sender, key, oAddrPort)
			return pc, writeBackProxy, nil
		}

		go func() {
			pc, proxy, err := dial()
			if err != nil {
				sender.Close()
				natTable.Delete(key)
				return
			}
			sender.Process(pc, proxy)
		}()
	}
	sender.Send(packet)
}

var (
	flowTestClient      = netip.MustParseAddr("192.0.2.50")
	flowTestServer      = netip.MustParseAddr("198.51.100.1")
	flowTestGated       = netip.MustParseAddr("198.51.100.66")
	flowTestFakeIP      = netip.MustParseAddr("198.18.0.4")
	flowTestMissingFake = netip.MustParseAddr("198.18.0.9")
)

// flowTestFlow is one client socket.
type flowTestFlow struct {
	local net.Addr
	port  uint16 // source port, which identifies the flow in flowTestAdapter
	typ   C.Type
	proxy string // proxy set by the inbound
}

func newFlowTestFlow(port uint16) flowTestFlow {
	return flowTestFlow{
		local: net.UDPAddrFromAddrPort(netip.AddrPortFrom(flowTestClient, port)),
		port:  port,
		typ:   C.TUN,
	}
}

func (f flowTestFlow) metadata(destination netip.Addr) *C.Metadata {
	return &C.Metadata{
		NetWork:      C.UDP,
		Type:         f.typ,
		SrcIP:        flowTestClient,
		SrcPort:      f.port,
		DstIP:        destination,
		DstPort:      443,
		SpecialProxy: f.proxy,
	}
}

func (f flowTestFlow) key() C.UDPNatKey {
	return C.NewUDPNatKeyForPacket(&flowTestPacket{local: f.local}, &C.Metadata{Type: f.typ})
}

// flowsOnOneWorker returns flows whose packets all go through the same UDP worker.
func flowsOnOneWorker(t *testing.T, count int) []flowTestFlow {
	t.Helper()
	initUDPQueuesForTest()
	var flows []flowTestFlow
	for port := uint16(30000); port < 40000; port++ {
		flow := newFlowTestFlow(port)
		if len(flows) != 0 && udpQueueIndex(flow.key()) != udpQueueIndex(flows[0].key()) {
			continue
		}
		if flows = append(flows, flow); len(flows) == count {
			return flows
		}
	}
	t.Fatalf("found only %d of %d flows on one worker", len(flows), count)
	return nil
}

// flowTestPacket counts its releases and reports the first one. The first byte
// of its payload identifies it in flowTestAdapter.
type flowTestPacket struct {
	payload  []byte
	local    net.Addr
	drops    atomic.Int32
	released chan<- struct{} // must have room for every packet
}

func newFlowTestPacket(flow flowTestFlow, id byte, released chan<- struct{}) *flowTestPacket {
	return &flowTestPacket{payload: []byte{id}, local: flow.local, released: released}
}

func (p *flowTestPacket) Data() []byte                                { return p.payload }
func (p *flowTestPacket) WriteBack(b []byte, _ net.Addr) (int, error) { return len(b), nil }
func (p *flowTestPacket) LocalAddr() net.Addr                         { return p.local }
func (p *flowTestPacket) Drop() {
	if p.drops.Add(1) == 1 {
		p.released <- struct{}{}
	}
}

// waitFlowReleases waits until count packets have been released.
func waitFlowReleases(tb testing.TB, released <-chan struct{}, count int) {
	tb.Helper()
	timeout := time.NewTimer(queueTestTimeout)
	defer timeout.Stop()
	for i := 0; i < count; i++ {
		select {
		case <-released:
		case <-timeout.C:
			tb.Fatalf("only %d of %d packets were released", i, count)
		}
	}
}

// flowTestAdapter dials a new connection for every flow and records where the
// packets go.
type flowTestAdapter struct {
	benchmarkAdapter
	quiet bool // records no packets

	mu     sync.Mutex
	conns  map[uint16][]*flowTestConn // open connections by source port
	dials  map[uint16]int             // number of dials by source port
	routes map[byte]string            // destinations by packet
	order  []byte                     // packets in the order they were written
}

func newFlowTestAdapter() *flowTestAdapter {
	adapter := &flowTestAdapter{conns: make(map[uint16][]*flowTestConn), dials: make(map[uint16]int)}
	adapter.takeRecords()
	return adapter
}

func (a *flowTestAdapter) ListenPacketContext(_ context.Context, metadata *C.Metadata) (C.PacketConn, error) {
	resolveFlowTestHost(metadata)
	conn := &flowTestConn{precheckUDPConn: newPrecheckUDPConn(), adapter: a}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.conns[metadata.SrcPort] = append(a.conns[metadata.SrcPort], conn)
	a.dials[metadata.SrcPort]++
	return conn, nil
}

func (a *flowTestAdapter) record(payload []byte, addr net.Addr) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.routes[payload[0]] += addr.String() + ";"
	a.order = append(a.order, payload[0])
}

// takeRecords returns the recorded packets and starts over.
func (a *flowTestAdapter) takeRecords() (routes map[byte]string, order []byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	routes, order = a.routes, a.order
	a.routes, a.order = make(map[byte]string), nil
	return routes, order
}

func (a *flowTestAdapter) dialCount(flow flowTestFlow) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.dials[flow.port]
}

// hangUp closes the connections of flow, which ends the flow in the background.
func (a *flowTestAdapter) hangUp(flow flowTestFlow) {
	a.mu.Lock()
	conns := a.conns[flow.port]
	delete(a.conns, flow.port)
	a.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
}

// endFlow returns after flow has left the NAT table.
func (a *flowTestAdapter) endFlow(tb testing.TB, flow flowTestFlow) {
	tb.Helper()
	for deadline := time.Now().Add(queueTestTimeout); flowExists(flow); runtime.Gosched() {
		if time.Now().After(deadline) {
			tb.Fatalf("flow %s is still in the NAT table", flow.key())
		}
		a.hangUp(flow)
	}
}

var errFlowExists = errors.New("flow exists")

type flowProbe struct{}

func (flowProbe) MakeLocalConn(netip.AddrPort, func()) (*net.UDPConn, error) {
	return nil, errFlowExists
}

// flowExists reports whether the NAT table holds flow. The table only asks for a
// local socket when it does.
func flowExists(flow flowTestFlow) bool {
	_, err := natTable.GetOrCreateLocalConn(flow.key(), netip.AddrPort{}, flowProbe{})
	return errors.Is(err, errFlowExists)
}

type flowTestConn struct {
	*precheckUDPConn
	adapter *flowTestAdapter
}

func (c *flowTestConn) WriteTo(payload []byte, addr net.Addr) (int, error) {
	if !c.adapter.quiet {
		c.adapter.record(payload, addr)
	}
	return len(payload), nil
}

func (c *flowTestConn) ResolveUDP(_ context.Context, metadata *C.Metadata) error {
	resolveFlowTestHost(metadata)
	return nil
}

func resolveFlowTestHost(metadata *C.Metadata) {
	if metadata.Host != "" {
		metadata.DstIP = netip.AddrFrom4([4]byte{203, 0, 113, byte(len(metadata.Host))})
	}
}

// gateTestMapper blocks lookups of flowTestGated until open is called. The lookup
// of a new flow runs in its worker, so this keeps the worker busy.
type gateTestMapper struct {
	precheckTestMapper
	enterOnce, openOnce sync.Once
	entered, opened     chan struct{}
}

func newGateTestMapper() *gateTestMapper {
	return &gateTestMapper{
		precheckTestMapper: precheckTestMapper{fakes: map[netip.Addr]string{flowTestFakeIP: "fake.example.com"}, fakeIP: true},
		entered:            make(chan struct{}),
		opened:             make(chan struct{}),
	}
}

func (m *gateTestMapper) FindHostByIP(ip netip.Addr) (string, bool) {
	if ip == flowTestGated {
		m.enterOnce.Do(func() { close(m.entered) })
		<-m.opened
	}
	return m.precheckTestMapper.FindHostByIP(ip)
}

func (m *gateTestMapper) open() { m.openOnce.Do(func() { close(m.opened) }) }

// blockWorker sends the first packet of flow and returns while the worker of flow
// is processing it.
func (m *gateTestMapper) blockWorker(t *testing.T, flow flowTestFlow, released chan<- struct{}) *flowTestPacket {
	t.Helper()
	packet := newFlowTestPacket(flow, 0, released)
	Tunnel.HandleUDPPacket(packet, flow.metadata(flowTestGated))
	waitQueueTestSignal(t, m.entered, "the worker to start the flow")
	return packet
}

// setupFlowTest routes all flows to adapter. Flows must end before the cleanup
// restores the mapper, so callers register endFlow after this call.
func setupFlowTest(tb testing.TB, adapter *flowTestAdapter, mapper resolver.Enhancer) {
	tb.Helper()
	silenceLogs(tb)
	restoreRoutingAfterTest(tb)
	oldStatus, oldMapper := Status(), resolver.DefaultHostMapper
	tb.Cleanup(func() {
		resolver.DefaultHostMapper = oldMapper
		restoreTunnelStatus(oldStatus)
	})
	resolver.DefaultHostMapper = mapper
	UpdateProxies(map[string]C.Proxy{adapter.Name(): adapter}, nil)
	UpdateRules(nil, nil, nil)
	SetMode(Direct)
	OnRunning()
}

type flowTestInput struct {
	flow     int
	metadata C.Metadata
}

type flowTestStep struct {
	status  TunnelStatus
	inputs  []flowTestInput
	hangUps []int // flows whose connection closes after the packets
}

type flowTestScript struct {
	flows []flowTestFlow
	steps []flowTestStep
}

func randomFlowScript(rng *rand.Rand) *flowTestScript {
	script := &flowTestScript{}
	for i := 1 + rng.Intn(3); i > 0; i-- {
		flow := newFlowTestFlow(uint16(20000 + i))
		flow.typ = []C.Type{C.TUN, C.TUN, C.SOCKS5, C.INNER}[rng.Intn(4)]
		switch rng.Intn(10) {
		case 0, 1:
			flow.local = stubRemoteAddr{s: "client-" + strconv.Itoa(i)}
		case 2:
			flow.local = nil
		}
		if rng.Intn(8) == 0 {
			flow.proxy = "missing"
		}
		script.flows = append(script.flows, flow)
	}

	for i := 1 + rng.Intn(4); i > 0; i-- {
		step := flowTestStep{status: Running}
		switch rng.Intn(8) {
		case 0:
			step.status = Inner
		case 1:
			step.status = Suspend
		}
		// A flow queue holds at least senderCapacityLowMemory packets, so none is
		// dropped for lack of room.
		for j := 1 + rng.Intn(12); j > 0; j-- {
			input := flowTestInput{flow: rng.Intn(len(script.flows))}
			metadata := script.flows[input.flow].metadata(netip.Addr{})
			metadata.DstPort = []uint16{443, 53, 3478}[rng.Intn(3)]
			setRandomDestination(rng, metadata)
			input.metadata = *metadata
			step.inputs = append(step.inputs, input)
		}
		for flow := range script.flows {
			if rng.Intn(4) == 0 {
				step.hangUps = append(step.hangUps, flow)
			}
		}
		script.steps = append(script.steps, step)
	}
	return script
}

func setRandomDestination(rng *rand.Rand, metadata *C.Metadata) {
	switch rng.Intn(12) {
	case 0, 1, 2:
		metadata.DstIP = netip.AddrFrom4([4]byte{198, 51, 100, byte(1 + rng.Intn(3))})
	case 3:
		metadata.DstIP = netip.MustParseAddr("::ffff:198.51.100.2")
	case 4:
		metadata.DstIP = netip.MustParseAddr("2001:db8::1")
	case 5:
		metadata.Host = "198.51.100.3"
	case 6:
		metadata.Host = "::ffff:198.51.100.3"
	case 7:
		metadata.Host = "game.example.com"
	case 8:
		metadata.Host = "voice.example.com"
		metadata.DstIP = flowTestServer
	case 9:
		metadata.DstIP = flowTestFakeIP
	case 10:
		metadata.DstIP = flowTestMissingFake
	default: // no destination
	}
}

type flowTestOutcome struct {
	routes   string     // where the packet was sent
	metadata C.Metadata // its metadata afterwards
	drops    int32
}

// runFlowScript plays script through handle. established counts the packets whose
// flow was in the NAT table when they were handed over.
func runFlowScript(t *testing.T, script *flowTestScript, adapter *flowTestAdapter, handle func(C.UDPPacket, *C.Metadata)) (outcomes []flowTestOutcome, established int) {
	t.Helper()
	var packets []*flowTestPacket
	var destinations []*C.Metadata
	for _, step := range script.steps {
		restoreTunnelStatus(step.status)
		released := make(chan struct{}, len(step.inputs))
		for _, input := range step.inputs {
			flow, metadata := script.flows[input.flow], input.metadata
			packet := newFlowTestPacket(flow, byte(len(packets)), released)
			packets = append(packets, packet)
			destinations = append(destinations, &metadata)
			if step.status == Running && flowExists(flow) {
				established++
			}
			handle(packet, &metadata)
		}
		waitFlowReleases(t, released, len(step.inputs))
		for i, flow := range script.flows {
			// A flow without a proxy ends by itself, but not at a defined moment.
			if flow.proxy != "" || slices.Contains(step.hangUps, i) {
				adapter.endFlow(t, flow)
			}
		}
	}
	for _, flow := range script.flows {
		adapter.endFlow(t, flow)
	}

	routes, _ := adapter.takeRecords()
	for i, packet := range packets {
		outcomes = append(outcomes, flowTestOutcome{routes: routes[byte(i)], metadata: *destinations[i], drops: packet.drops.Load()})
	}
	return outcomes, established
}

func TestUDPFastPathMatchesReference(t *testing.T) {
	const (
		baseSeed = int64(20261230)
		groups   = 1000
	)
	adapter := newFlowTestAdapter()
	setupFlowTest(t, adapter, newGateTestMapper())
	reference := newReferenceUDPPipeline(t)

	// The random groups are only worth something when they reach these cases.
	var established, sent, discarded int
	for group := 0; group < groups; group++ {
		seed := baseSeed + int64(group)
		script := randomFlowScript(rand.New(rand.NewSource(seed)))
		want, _ := runFlowScript(t, script, adapter, reference.handle)
		got, count := runFlowScript(t, script, adapter, Tunnel.HandleUDPPacket)
		established += count
		if len(got) != len(want) {
			t.Fatalf("seed %d: %d packets, want %d", seed, len(got), len(want))
		}
		for i := range want {
			if !reflect.DeepEqual(got[i], want[i]) || got[i].drops != 1 {
				t.Fatalf("seed %d packet %d: %+v, want %+v released once", seed, i, got[i], want[i])
			}
			if want[i].routes != "" {
				sent++
			} else {
				discarded++
			}
		}
	}
	if established == 0 || sent == 0 || discarded == 0 {
		t.Errorf("%d packets for established flows, %d sent, %d discarded", established, sent, discarded)
	}
}

// establishTestFlow sends the first packet of flow, with the number 0.
func establishTestFlow(t *testing.T, adapter *flowTestAdapter, flow flowTestFlow) {
	t.Helper()
	t.Cleanup(func() { adapter.endFlow(t, flow) })
	released := make(chan struct{}, 1)
	Tunnel.HandleUDPPacket(newFlowTestPacket(flow, 0, released), flow.metadata(flowTestServer))
	waitFlowReleases(t, released, 1)
	if !flowExists(flow) {
		t.Fatal("the flow is not in the NAT table after its first packet was sent")
	}
}

func TestUDPFastPathKeepsOrder(t *testing.T) {
	const bursts = 10
	adapter := newFlowTestAdapter()
	setupFlowTest(t, adapter, newGateTestMapper())
	flow := newFlowTestFlow(20101)
	establishTestFlow(t, adapter, flow)

	want := []byte{0}
	released := make(chan struct{}, senderCapacityLowMemory)
	for burst := 0; burst < bursts; burst++ {
		for i := 0; i < senderCapacityLowMemory; i++ {
			id := byte(len(want))
			want = append(want, id)
			Tunnel.HandleUDPPacket(newFlowTestPacket(flow, id, released), flow.metadata(flowTestServer))
		}
		waitFlowReleases(t, released, senderCapacityLowMemory)
	}
	if _, order := adapter.takeRecords(); !slices.Equal(order, want) {
		t.Fatalf("packets were sent in the order %v", order)
	}
}

func TestUDPFastPathReleasesOnceWhileFlowCloses(t *testing.T) {
	const (
		senders          = 4
		packetsPerSender = 500
	)
	restoreUDPDropCounter(t, &udpWorkerQueueDrops)
	restoreUDPDropCounter(t, &udpFlowQueueDrops)
	adapter := newFlowTestAdapter()
	adapter.quiet = true
	setupFlowTest(t, adapter, newGateTestMapper())
	flow := newFlowTestFlow(20102)
	establishTestFlow(t, adapter, flow)

	released := make(chan struct{}, senders*packetsPerSender)
	packets := make([]*flowTestPacket, senders*packetsPerSender)
	for i := range packets {
		packets[i] = newFlowTestPacket(flow, 1, released)
	}
	var sending sync.WaitGroup
	for sender := 0; sender < senders; sender++ {
		sending.Add(1)
		go func() {
			defer sending.Done()
			for _, packet := range packets[sender*packetsPerSender : (sender+1)*packetsPerSender] {
				Tunnel.HandleUDPPacket(packet, flow.metadata(flowTestServer))
			}
		}()
	}
	sent := make(chan struct{})
	go func() {
		sending.Wait()
		close(sent)
	}()
	for closing := true; closing; runtime.Gosched() {
		adapter.hangUp(flow)
		select {
		case <-sent:
			closing = false
		default:
		}
	}

	waitFlowReleases(t, released, len(packets))
	adapter.endFlow(t, flow)
	for i, packet := range packets {
		if got := packet.drops.Load(); got != 1 {
			t.Fatalf("packet %d was released %d times, want once", i, got)
		}
	}
}

// unreadableQUICInitial returns a datagram with the header of a QUIC Initial
// packet and a payload that does not decrypt. The sniffer skips such a packet and
// waits for the next one.
func unreadableQUICInitial() []byte {
	const (
		size       = 1200
		connection = "initial dcid"
	)
	packet := []byte{0xc0, 0, 0, 0, 1, byte(len(connection))}
	packet = append(packet, connection...)
	packet = append(packet, 0, 0) // no source connection ID, no token
	length := size - len(packet) - 4
	packet = binary.BigEndian.AppendUint32(packet, 0x80000000|uint32(length))
	return append(packet, make([]byte, length)...)
}

func TestUDPSniffedFlowSendsAfterSniffing(t *testing.T) {
	adapter := newFlowTestAdapter()
	setupFlowTest(t, adapter, newGateTestMapper())
	dispatcher, err := sniffer.NewDispatcher(&sniffer.Config{
		Enable:      true,
		Sniffers:    map[snifferTypes.Type]sniffer.SnifferConfig{snifferTypes.QUIC: {}},
		ParsePureIp: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	oldSniffer := snifferState.Load()
	t.Cleanup(func() { snifferState.Store(oldSniffer) })
	UpdateSniffer(dispatcher)

	for _, test := range []struct {
		name string
		port uint16
		// finish ends sniffing and returns the number of packets it sent.
		finish func(send func(payload []byte)) int
	}{
		{"another protocol", 20103, func(send func(payload []byte)) int {
			send([]byte{1})
			return 1
		}},
		{"timeout", 20104, func(func(payload []byte)) int {
			time.Sleep(time.Minute) // on the clock of the bubble
			return 0
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Sniffing waits for more packets under a timer. In a bubble that timer
			// only fires when the test sleeps.
			synctest.Test(t, func(t *testing.T) {
				flow := newFlowTestFlow(test.port)
				released := make(chan struct{}, 2)
				send := func(payload []byte) {
					packet := &flowTestPacket{payload: payload, local: flow.local, released: released}
					handleUDPConn(C.NewPacketAdapter(packet, flow.metadata(flowTestServer)))
				}

				send(unreadableQUICInitial())
				synctest.Wait()
				if !flowExists(flow) {
					t.Fatal("the first packet did not create a flow")
				}
				if len(released) != 0 {
					t.Errorf("%d packets released while sniffing", len(released))
				}

				sent := 1 + test.finish(send)
				synctest.Wait()
				if len(released) != sent {
					t.Errorf("%d of %d packets released after sniffing", len(released), sent)
				}

				adapter.hangUp(flow)
				synctest.Wait()
				if flowExists(flow) {
					t.Error("the flow is still in the NAT table")
				}
			})
		})
	}
}

// flowBenchmarkClient sends one packet at a time through its flow.
type flowBenchmarkClient struct {
	flow     flowTestFlow
	packet   *relayBenchmarkPacket
	metadata *C.Metadata
}

func newFlowBenchmarkClient(port uint16) *flowBenchmarkClient {
	flow := newFlowTestFlow(port)
	return &flowBenchmarkClient{
		flow:     flow,
		packet:   &relayBenchmarkPacket{data: make([]byte, 1200), local: flow.local, released: make(chan struct{}, 1)},
		metadata: flow.metadata(flowTestServer),
	}
}

func TestUDPFastPathDoesNotAddAllocations(t *testing.T) {
	adapter := newFlowTestAdapter()
	adapter.quiet = true
	setupFlowTest(t, adapter, newGateTestMapper())
	reference := newReferenceUDPPipeline(t)

	allocations := func(port uint16, handle func(C.UDPPacket, *C.Metadata)) float64 {
		client := newFlowBenchmarkClient(port)
		t.Cleanup(func() { adapter.endFlow(t, client.flow) })
		send := func() {
			handle(client.packet, client.metadata)
			<-client.packet.released
		}
		send() // creates the flow
		return testing.AllocsPerRun(1000, send)
	}
	want := allocations(20105, reference.handle)
	if got := allocations(20106, Tunnel.HandleUDPPacket); got > want {
		t.Fatalf("a packet of an established flow allocates %v times, %v times before", got, want)
	}
}

// BenchmarkUDPFastPath sends packets of established flows from the inbound to the
// outbound connection, with one packet in flight per flow. Both variants pass a
// worker; they differ in the length of its queue.
func BenchmarkUDPFastPath(b *testing.B) {
	for _, variant := range []struct {
		name  string
		setup func(b *testing.B) func(C.UDPPacket, *C.Metadata)
	}{
		{"old", func(b *testing.B) func(C.UDPPacket, *C.Metadata) { return newReferenceUDPPipeline(b).handle }},
		{"new", func(*testing.B) func(C.UDPPacket, *C.Metadata) { return Tunnel.HandleUDPPacket }},
	} {
		b.Run(variant.name, func(b *testing.B) {
			for _, flows := range []int{1, 64} {
				b.Run("flows-"+strconv.Itoa(flows), func(b *testing.B) {
					adapter := newFlowTestAdapter()
					adapter.quiet = true
					setupFlowTest(b, adapter, newGateTestMapper())
					handle := variant.setup(b)

					clients := make([]*flowBenchmarkClient, flows)
					for i := range clients {
						client := newFlowBenchmarkClient(uint16(21000 + i))
						clients[i] = client
						b.Cleanup(func() { adapter.endFlow(b, client.flow) })
						handle(client.packet, client.metadata)
					}
					// Each release token of the first packets lets the loop send the
					// next packet of that flow.
					b.ReportAllocs()
					b.SetBytes(int64(len(clients[0].packet.data)))
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						client := clients[i%len(clients)]
						<-client.packet.released
						handle(client.packet, client.metadata)
					}
					for _, client := range clients {
						<-client.packet.released
					}
				})
			}
		})
	}
}
