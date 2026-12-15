package statistic

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	N "github.com/Miku0139oao/aster-core/common/net"
	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/stretchr/testify/require"
)

type trackerTestConn struct {
	N.ExtendedConn
}

func (c *trackerTestConn) Chains() C.Chain               { return nil }
func (c *trackerTestConn) ProviderChains() C.Chain       { return nil }
func (c *trackerTestConn) AppendToChains(C.ProxyAdapter) {}
func (c *trackerTestConn) RemoteDestination() string     { return "" }

// newTrackerTestConn returns a tracked connection plus the peer that drains it.
func newTrackerTestConn(t *testing.T) (C.Conn, net.Conn) {
	t.Helper()
	local, peer := net.Pipe()
	t.Cleanup(func() {
		_ = local.Close()
		_ = peer.Close()
	})
	return &trackerTestConn{ExtendedConn: N.NewExtendedConn(local)}, peer
}

// A tracked connection must report every byte it moved for an authenticated
// user, whether or not the reporting threshold was reached.
func TestTCPTrackerReportsAllBytesForPrincipal(t *testing.T) {
	manager := &Manager{}
	observer := &trafficObserverTest{}
	manager.SetTrafficObserver(observer)

	conn, peer := newTrackerTestConn(t)
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		_, _ = io.Copy(io.Discard, peer)
	}()

	metadata := &C.Metadata{InName: "vless-in", InUser: "user-id"}
	tracker := NewTCPTracker(conn, manager, metadata, nil, 0, 0, true)

	const writes, size = 40, 4096
	payload := make([]byte, size)
	for i := 0; i < writes; i++ {
		n, err := tracker.Write(payload)
		require.NoError(t, err)
		require.Equal(t, size, n)
	}

	// Some of the traffic has crossed the threshold, the remainder is still pending.
	observer.mu.Lock()
	reported := observer.upload
	observer.mu.Unlock()
	require.Positive(t, reported, "traffic beyond the threshold should already be reported")
	require.Less(t, reported, int64(writes*size))

	require.NoError(t, tracker.Close())
	<-drained

	observer.mu.Lock()
	require.Equal(t, "vless-in", observer.inbound)
	require.Equal(t, "user-id", observer.userID)
	require.EqualValues(t, writes*size, observer.upload, "closing must report the pending remainder")
	require.Zero(t, observer.download)
	observer.mu.Unlock()

	require.EqualValues(t, writes*size, tracker.UploadTotal.Load())
	upload, _ := manager.Total()
	require.EqualValues(t, writes*size, upload)
	require.Zero(t, manager.ActiveConnections(Principal{Inbound: "vless-in", UserID: "user-id"}))
}

// Traffic that cannot be attributed to a user must never reach the observer, but
// must still count towards the global totals.
func TestTCPTrackerSkipsObserverWithoutPrincipal(t *testing.T) {
	manager := &Manager{}
	observer := &trafficObserverTest{}
	manager.SetTrafficObserver(observer)

	conn, peer := newTrackerTestConn(t)
	go func() { _, _ = io.Copy(io.Discard, peer) }()

	tracker := NewTCPTracker(conn, manager, &C.Metadata{InName: "TUN"}, nil, 0, 0, true)
	_, err := tracker.Write(make([]byte, principalReportThreshold*2))
	require.NoError(t, err)
	require.NoError(t, tracker.Close())

	observer.mu.Lock()
	require.Zero(t, observer.upload)
	observer.mu.Unlock()
	upload, _ := manager.Total()
	require.EqualValues(t, principalReportThreshold*2, upload)
}

// discardNetConn is a non-blocking Conn so tracker Read/Write benches measure
// statistic overhead rather than pipe or kernel I/O.
type discardNetConn struct{}

func (discardNetConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (discardNetConn) Write(p []byte) (int, error)      { return len(p), nil }
func (discardNetConn) Close() error                     { return nil }
func (discardNetConn) LocalAddr() net.Addr              { return nil }
func (discardNetConn) RemoteAddr() net.Addr             { return nil }
func (discardNetConn) SetDeadline(time.Time) error      { return nil }
func (discardNetConn) SetReadDeadline(time.Time) error  { return nil }
func (discardNetConn) SetWriteDeadline(time.Time) error { return nil }

func newDiscardTrackerConn() C.Conn {
	return &trackerTestConn{ExtendedConn: N.NewExtendedConn(discardNetConn{})}
}

func TestTCPTrackerUnwrapWriterCountsAndReuses(t *testing.T) {
	manager := &Manager{}
	tracker := NewTCPTracker(newDiscardTrackerConn(), manager, &C.Metadata{NetWork: C.TCP, Type: C.TUN}, nil, 0, 0, true)
	t.Cleanup(func() { _ = tracker.Close() })

	writer, counts := tracker.UnwrapWriter()
	require.NotNil(t, writer)
	require.Len(t, counts, 1)

	n, err := writer.Write([]byte("hello"))
	require.NoError(t, err)
	require.Equal(t, 5, n)
	counts[0](int64(n))

	require.EqualValues(t, 5, tracker.UploadTotal.Load())
	upload, _ := manager.Total()
	require.EqualValues(t, 5, upload)

	writer2, counts2 := tracker.UnwrapWriter()
	require.Equal(t, writer, writer2)
	require.Len(t, counts2, 1)
	require.Equal(t, len(counts), len(counts2))

	allocs := testing.AllocsPerRun(1000, func() {
		_, _ = tracker.UnwrapWriter()
		_, _ = tracker.UnwrapReader()
	})
	require.Zero(t, allocs)
}

func TestTCPTrackerSkipsZeroBytePush(t *testing.T) {
	manager := &Manager{}
	tracker := NewTCPTracker(newDiscardTrackerConn(), manager, &C.Metadata{NetWork: C.TCP, Type: C.TUN}, nil, 0, 0, true)
	t.Cleanup(func() { _ = tracker.Close() })

	n, err := tracker.Read(make([]byte, 16))
	require.Equal(t, 0, n)
	require.ErrorIs(t, err, io.EOF)
	require.Zero(t, tracker.DownloadTotal.Load())
	_, download := manager.Total()
	require.Zero(t, download)
}

func TestTCPTrackerDefaultPathHasNoControl(t *testing.T) {
	manager := &Manager{}
	tracker := NewTCPTracker(newDiscardTrackerConn(), manager, &C.Metadata{NetWork: C.TCP, Type: C.TUN, Host: "example.com", DstPort: 443}, nil, 0, 0, true)
	t.Cleanup(func() { _ = tracker.Close() })

	require.Nil(t, tracker.control, "TC-off NewTCPTracker must not allocate tcpControl")
	require.Equal(t, 1, manager.ConnectionCount())

	reader, counts := tracker.UnwrapReader()
	_, controlledRead := reader.(*controlledReader)
	require.False(t, controlledRead)
	require.Len(t, counts, 1)
	writer, writeCounts := tracker.UnwrapWriter()
	_, controlledWrite := writer.(*controlledWriter)
	require.False(t, controlledWrite)
	require.Len(t, writeCounts, 1)

	require.NoError(t, tracker.Close())
	require.Zero(t, manager.ConnectionCount())
}

func TestTCPTrackerDefaultPathLifecycleAllocs(t *testing.T) {
	manager := &Manager{}
	conn := &staticChainConn{Conn: newDiscardTrackerConn(), chain: C.Chain{"DIRECT"}}
	metadata := &C.Metadata{NetWork: C.TCP, Type: C.TUN, Host: "example.com", DstPort: 443}
	warm := NewTCPTracker(conn, manager, metadata, nil, 0, 0, true)
	require.Nil(t, warm.control)
	require.NoError(t, warm.Close())

	allocs := testing.AllocsPerRun(100, func() {
		tracker := NewTCPTracker(conn, manager, metadata, nil, 0, 0, true)
		if tracker.control != nil {
			t.Fatal("default path allocated tcpControl")
		}
		if err := tracker.Close(); err != nil {
			t.Fatal(err)
		}
	})
	// Older toolchains use the escaping comparable-hash fallback and have
	// different escape analysis. Keep an exact budget for each supported
	// toolchain family; neither skip this test nor relax modern Go's budget.
	require.Zero(t, manager.ConnectionCount())
	require.Equal(t, defaultTrackerLifecycleAllocs, allocs,
		"default path lifecycle allocation budget changed")
}

type staticChainConn struct {
	C.Conn
	chain C.Chain
}

func (c *staticChainConn) Chains() C.Chain { return c.chain }

func BenchmarkTCPTrackerLifecycle(b *testing.B) {
	manager := &Manager{}
	conn := &staticChainConn{Conn: newDiscardTrackerConn(), chain: C.Chain{"DIRECT"}}
	metadata := &C.Metadata{NetWork: C.TCP, Type: C.TUN, Host: "example.com", DstPort: 443}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tracker := NewTCPTracker(conn, manager, metadata, nil, 0, 0, true)
		if err := tracker.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTCPTrackerWrite(b *testing.B) {
	manager := &Manager{}
	tracker := NewTCPTracker(newDiscardTrackerConn(), manager, &C.Metadata{NetWork: C.TCP, Type: C.TUN}, nil, 0, 0, true)
	b.Cleanup(func() { _ = tracker.Close() })
	payload := make([]byte, 1500)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := tracker.Write(payload); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTCPTrackerWriteAuthenticated(b *testing.B) {
	manager := &Manager{}
	manager.SetTrafficObserver(&trafficObserverTest{})
	tracker := NewTCPTracker(newDiscardTrackerConn(), manager, &C.Metadata{InName: "vless-in", InUser: "user-id"}, nil, 0, 0, true)
	b.Cleanup(func() { _ = tracker.Close() })
	payload := make([]byte, 1500)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := tracker.Write(payload); err != nil {
			b.Fatal(err)
		}
	}
}

var (
	sinkReader io.Reader
	sinkWriter io.Writer
	sinkCounts []N.CountFunc
)

func BenchmarkTCPTrackerUnwrapWriter(b *testing.B) {
	manager := &Manager{}
	tracker := NewTCPTracker(newDiscardTrackerConn(), manager, &C.Metadata{NetWork: C.TCP, Type: C.TUN}, nil, 0, 0, true)
	b.Cleanup(func() { _ = tracker.Close() })
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sinkWriter, sinkCounts = tracker.UnwrapWriter()
	}
}

func BenchmarkTCPTrackerUnwrapReader(b *testing.B) {
	manager := &Manager{}
	tracker := NewTCPTracker(newDiscardTrackerConn(), manager, &C.Metadata{NetWork: C.TCP, Type: C.TUN}, nil, 0, 0, true)
	b.Cleanup(func() { _ = tracker.Close() })
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sinkReader, sinkCounts = tracker.UnwrapReader()
	}
}

type rawAddrTrackerConn struct {
	C.Conn
	remoteDst string
}

func (c *rawAddrTrackerConn) RemoteDestination() string { return c.remoteDst }

type rawAddrTrackerPacketConn struct {
	remoteDst string
}

func (*rawAddrTrackerPacketConn) ReadFrom([]byte) (int, net.Addr, error) {
	return 0, nil, net.ErrClosed
}
func (*rawAddrTrackerPacketConn) WriteTo(p []byte, _ net.Addr) (int, error) { return len(p), nil }
func (*rawAddrTrackerPacketConn) Close() error                              { return nil }
func (*rawAddrTrackerPacketConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 51000}
}
func (*rawAddrTrackerPacketConn) SetDeadline(time.Time) error      { return nil }
func (*rawAddrTrackerPacketConn) SetReadDeadline(time.Time) error  { return nil }
func (*rawAddrTrackerPacketConn) SetWriteDeadline(time.Time) error { return nil }
func (*rawAddrTrackerPacketConn) WaitReadFrom() ([]byte, func(), net.Addr, error) {
	return nil, nil, nil, net.ErrClosed
}

func (*rawAddrTrackerPacketConn) Chains() C.Chain                               { return C.Chain{"DIRECT"} }
func (*rawAddrTrackerPacketConn) ProviderChains() C.Chain                       { return nil }
func (*rawAddrTrackerPacketConn) AppendToChains(C.ProxyAdapter)                 {}
func (c *rawAddrTrackerPacketConn) RemoteDestination() string                   { return c.remoteDst }
func (*rawAddrTrackerPacketConn) ResolveUDP(context.Context, *C.Metadata) error { return nil }

func trackerTestMetadata(network C.NetWork, typ C.Type, remoteDst string) *C.Metadata {
	return &C.Metadata{
		NetWork:      network,
		Type:         typ,
		SrcIP:        netip.MustParseAddr("192.0.2.10"),
		DstIP:        netip.MustParseAddr("203.0.113.20"),
		SrcGeoIP:     []string{"US"},
		DstGeoIP:     []string{"JP"},
		SrcIPASN:     "AS64500",
		DstIPASN:     "AS64501",
		SrcPort:      51000,
		DstPort:      443,
		InIP:         netip.MustParseAddr("198.51.100.1"),
		InPort:       7890,
		InName:       "mixed-in",
		InUser:       "alice",
		RematchName:  "rematch",
		Host:         "example.com",
		DNSMode:      C.DNSNormal,
		Uid:          1000,
		Process:      "curl",
		ProcessPath:  "/usr/bin/curl",
		SpecialProxy: "DIRECT",
		SpecialRules: "ruleset",
		RemoteDst:    remoteDst,
		DSCP:         46,
		SniffHost:    "sniff.example",
	}
}

// TestTrackerClearsRawAddresses pins P2-7: the write-only, non-JSON Raw*
// address fields must not be held for the connection lifetime, while every
// tagged /connections field and the RemoteDst update stay byte-identical.
func TestTrackerClearsRawAddresses(t *testing.T) {
	const remoteDst = "remote.example:443"
	manager := &Manager{}

	check := func(t *testing.T, metadata, info *C.Metadata, before []byte) {
		t.Helper()
		require.Same(t, metadata, info)
		require.Nil(t, info.RawSrcAddr)
		require.Nil(t, info.RawDstAddr)
		require.Equal(t, remoteDst, info.RemoteDst)

		after, err := json.Marshal(info)
		require.NoError(t, err)
		require.Equal(t, string(before), string(after), "tracker JSON must be byte-identical")
		for _, field := range []string{
			`"network":`,
			`"type":`,
			`"sourceIP":"192.0.2.10"`,
			`"destinationIP":"203.0.113.20"`,
			`"sourcePort":"51000"`,
			`"destinationPort":"443"`,
			`"dnsMode":"\"normal\""`,
			`"remoteDestination":"remote.example:443"`,
			`"sniffHost":"sniff.example"`,
		} {
			require.True(t, strings.Contains(string(after), field), "metadata JSON missing %s: %s", field, after)
		}
	}

	t.Run("tcp", func(t *testing.T) {
		metadata := trackerTestMetadata(C.TCP, C.SOCKS5, remoteDst)
		metadata.RawSrcAddr = &net.TCPAddr{IP: net.IP{192, 0, 2, 10}, Port: 51000}
		metadata.RawDstAddr = &net.TCPAddr{IP: net.IP{203, 0, 113, 20}, Port: 443}
		before, err := json.Marshal(metadata)
		require.NoError(t, err)

		conn, _ := newTrackerTestConn(t)
		tracker := NewTCPTracker(&rawAddrTrackerConn{Conn: conn, remoteDst: remoteDst}, manager, metadata, nil, 0, 0, true)
		t.Cleanup(func() { _ = tracker.Close() })
		check(t, metadata, tracker.Info().Metadata, before)
	})

	t.Run("udp", func(t *testing.T) {
		metadata := trackerTestMetadata(C.UDP, C.TUN, remoteDst)
		metadata.RawSrcAddr = &net.UDPAddr{IP: net.IP{192, 0, 2, 10}, Port: 51000}
		metadata.RawDstAddr = &net.UDPAddr{IP: net.IP{203, 0, 113, 20}, Port: 443}
		before, err := json.Marshal(metadata)
		require.NoError(t, err)

		tracker := NewUDPTracker(&rawAddrTrackerPacketConn{remoteDst: remoteDst}, manager, metadata, nil, 0, 0, true)
		t.Cleanup(func() { _ = tracker.Close() })
		check(t, metadata, tracker.Info().Metadata, before)
	})
}
