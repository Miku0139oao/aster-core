package constant

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

	N "github.com/Miku0139oao/aster-core/common/net"
	"github.com/Miku0139oao/aster-core/common/utils"
	"github.com/Miku0139oao/aster-core/component/dialer"
)

// Adapter Type
const (
	Direct AdapterType = iota
	Reject
	RejectDrop
	Compatible
	Pass
	PassRule
	Rematch
	Dns

	Relay
	Selector
	Fallback
	URLTest
	LoadBalance

	Shadowsocks
	ShadowsocksR
	Snell
	Socks5
	Http
	Vmess
	Vless
	Trojan
	Hysteria
	Hysteria2
	WireGuard
	Tuic
	Ssh
	Mieru
	AnyTLS
	Sudoku
	Masque
	TrustTunnel
	ShadowQuic
	OpenVPN
	Tailscale
	GostRelay
	Tsubasa
)

const (
	DefaultTCPTimeout = dialer.DefaultTCPTimeout
	DefaultUDPTimeout = dialer.DefaultUDPTimeout
	DefaultDropTime   = 12 * DefaultTCPTimeout
	DefaultTLSTimeout = DefaultTCPTimeout
	DefaultTestURL    = "https://www.gstatic.com/generate_204"
)

var ErrNotSupport = errors.New("no support")

// ErrLocalConnLimit reports that the NAT table-wide transparent local UDP
// socket cap has no free reservation for a new destination socket. Callers may
// drop the current reply but should keep the NAT flow alive so a later packet
// can retry after idle or deleted sockets release capacity.
var ErrLocalConnLimit = errors.New("UDP local connection limit reached")

type Connection interface {
	Chains() Chain
	ProviderChains() Chain
	AppendToChains(adapter ProxyAdapter)
	RemoteDestination() string
}

type Chain []string

func (c Chain) String() string {
	switch len(c) {
	case 0:
		return ""
	case 1:
		return c[0]
	default:
		return fmt.Sprintf("%s[%s]", c[len(c)-1], c[0])
	}
}

func (c Chain) Last() string {
	switch len(c) {
	case 0:
		return ""
	default:
		return c[0]
	}
}

type Conn interface {
	N.ExtendedConn
	Connection
}

type PacketConn interface {
	N.EnhancePacketConn
	Connection
	ResolveUDP(ctx context.Context, metadata *Metadata) error
}

type Dialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
	ListenPacket(ctx context.Context, network, address string, rAddrPort netip.AddrPort) (net.PacketConn, error)
}

type ProxyInfo struct {
	XUDP         bool
	TFO          bool
	MPTCP        bool
	SMUX         bool
	Interface    string
	RoutingMark  int
	ProviderName string
	DialerProxy  string
}

type ProxyAdapter interface {
	Name() string
	Type() AdapterType
	Addr() string
	SupportUDP() bool

	// ProxyInfo contains some extra information maybe useful for MarshalJSON
	ProxyInfo() ProxyInfo
	MarshalJSON() ([]byte, error)

	// DialContext return a C.Conn with protocol which
	// contains multiplexing-related reuse logic (if any)
	DialContext(ctx context.Context, metadata *Metadata) (Conn, error)
	ListenPacketContext(ctx context.Context, metadata *Metadata) (PacketConn, error)

	// SupportUOT return UDP over TCP support
	SupportUOT() bool

	// IsL3Protocol return ProxyAdapter working in L3 (tell dns module not pass the domain to avoid loopback)
	IsL3Protocol(metadata *Metadata) bool

	// Unwrap extracts the proxy from a proxy-group. It returns nil when nothing to extract.
	Unwrap(metadata *Metadata, touch bool) Proxy

	// Close releasing associated resources
	Close() error
}

type DelayHistory struct {
	Time  time.Time `json:"time"`
	Delay uint16    `json:"delay"`
}

type ProxyState struct {
	Alive   bool           `json:"alive"`
	History []DelayHistory `json:"history"`
}

type DelayHistoryStoreType int

type Proxy interface {
	ProxyAdapter
	Adapter() ProxyAdapter
	AliveForTestUrl(url string) bool
	DelayHistory() []DelayHistory
	ExtraDelayHistories() map[string]ProxyState
	LastDelayForTestUrl(url string) uint16
	URLTest(ctx context.Context, url string, expectedStatus utils.IntRanges[uint16]) (uint16, error)
}

// AdapterType is enum of adapter type
type AdapterType int

func (at AdapterType) String() string {
	switch at {
	case Direct:
		return "Direct"
	case Reject:
		return "Reject"
	case RejectDrop:
		return "RejectDrop"
	case Compatible:
		return "Compatible"
	case Pass:
		return "Pass"
	case PassRule:
		return "PassRule"
	case Rematch:
		return "Rematch"
	case Dns:
		return "Dns"
	case Shadowsocks:
		return "Shadowsocks"
	case ShadowsocksR:
		return "ShadowsocksR"
	case Snell:
		return "Snell"
	case Socks5:
		return "Socks5"
	case Http:
		return "Http"
	case Vmess:
		return "Vmess"
	case Vless:
		return "Vless"
	case Trojan:
		return "Trojan"
	case Hysteria:
		return "Hysteria"
	case Hysteria2:
		return "Hysteria2"
	case WireGuard:
		return "WireGuard"
	case Tuic:
		return "Tuic"
	case Ssh:
		return "Ssh"
	case Mieru:
		return "Mieru"
	case AnyTLS:
		return "AnyTLS"
	case Sudoku:
		return "Sudoku"
	case Masque:
		return "Masque"
	case TrustTunnel:
		return "TrustTunnel"
	case ShadowQuic:
		return "ShadowQuic"
	case OpenVPN:
		return "OpenVPN"
	case Tailscale:
		return "Tailscale"
	case GostRelay:
		return "GostRelay"
	case Tsubasa:
		return "Tsubasa"
	case Relay:
		return "Relay"
	case Selector:
		return "Selector"
	case Fallback:
		return "Fallback"
	case URLTest:
		return "URLTest"
	case LoadBalance:
		return "LoadBalance"
	default:
		return "Unknown"
	}
}

// UDPPacket contains the data of UDP packet, and offers control/info of UDP packet's source
type UDPPacket interface {
	// Data get the payload of UDP Packet
	Data() []byte

	// WriteBack writes the payload with source IP/Port equals addr
	// - variable source IP/Port is important to STUN
	// - if addr is not provided, WriteBack will write out UDP packet with SourceIP/Port equals to original Target,
	//   this is important when using Fake-IP.
	WriteBack

	// Drop call after packet is used, could recycle buffer in this function.
	Drop()

	// LocalAddr returns the source IP/Port of packet
	LocalAddr() net.Addr
}

type UDPPacketInAddr interface {
	InAddr() net.Addr
}

// PacketAdapter is a UDP Packet adapter for socks/redir/tun
type PacketAdapter interface {
	UDPPacket
	// Metadata returns destination metadata
	Metadata() *Metadata
	// Key is a SNAT key
	Key() UDPNatKey
	// WriteBackTarget returns the underlying packet write-back handle, whose
	// lifetime is independent of this pooled adapter wrapper.
	WriteBackTarget() WriteBack
}

// UDPNatKey is the allocation-free form of a UDP source address used to keep
// packets from the same transparent-proxy flow on the same worker and NAT
// entry. Non-IP/custom addresses fall back to Raw.
type UDPNatKey struct {
	AddrPort        netip.AddrPort
	Raw             string
	IngressAddrPort netip.AddrPort
	IngressRaw      string
	IngressType     Type
	IngressName     string
}

func NewUDPNatKey(addr net.Addr) UDPNatKey {
	if addrPorter, ok := addr.(interface{ AddrPort() netip.AddrPort }); ok {
		if addrPort := addrPorter.AddrPort(); addrPort.IsValid() {
			return UDPNatKey{AddrPort: addrPort}
		}
	}
	if addr == nil {
		return UDPNatKey{}
	}
	return UDPNatKey{Raw: addr.String()}
}

// NewUDPNatKeyForPacket adds a stable ingress namespace to the client source
// tuple. The global NAT table must not merge equal source ports received by
// different listeners or inbound protocols.
func NewUDPNatKeyForPacket(packet UDPPacket, metadata *Metadata) UDPNatKey {
	key := NewUDPNatKey(packet.LocalAddr())
	if metadata != nil {
		key.IngressType = metadata.Type
		key.IngressName = metadata.InName
		if metadata.InIP.IsValid() {
			key.IngressAddrPort = netip.AddrPortFrom(metadata.InIP.Unmap(), metadata.InPort)
		}
	}
	if !key.IngressAddrPort.IsValid() {
		if packetWithIngress, ok := packet.(UDPPacketInAddr); ok {
			ingress := NewUDPNatKey(packetWithIngress.InAddr())
			key.IngressAddrPort = ingress.AddrPort
			key.IngressRaw = ingress.Raw
		}
	}
	return key
}

func ParseUDPNatKey(raw string) UDPNatKey {
	if addrPort, err := netip.ParseAddrPort(raw); err == nil {
		return UDPNatKey{AddrPort: addrPort}
	}
	return UDPNatKey{Raw: raw}
}

func (k UDPNatKey) IsValid() bool {
	return k.AddrPort.IsValid() || k.Raw != ""
}

func (k UDPNatKey) String() string {
	if k.AddrPort.IsValid() {
		return k.AddrPort.String()
	}
	return k.Raw
}

type packetAdapter struct {
	UDPPacket
	metadata *Metadata
	key      UDPNatKey
}

var packetAdapterPool = sync.Pool{New: func() any { return new(packetAdapter) }}

// Metadata returns destination metadata
func (s *packetAdapter) Metadata() *Metadata {
	return s.metadata
}

// Key is a SNAT key
func (s *packetAdapter) Key() UDPNatKey {
	return s.key
}

func (s *packetAdapter) WriteBackTarget() WriteBack {
	// Deprecated UDPIn callers can hand an already wrapped PacketAdapter back
	// to Tunnel.HandleUDPPacket. Return the stable packet beneath every pooled
	// wrapper so dropping the outer adapter cannot recycle the write-back target.
	if nested, ok := s.UDPPacket.(PacketAdapter); ok {
		return nested.WriteBackTarget()
	}
	return s.UDPPacket
}

func (s *packetAdapter) Drop() {
	packet := s.UDPPacket
	*s = packetAdapter{}
	packetAdapterPool.Put(s)
	packet.Drop()
}

func NewPacketAdapter(packet UDPPacket, metadata *Metadata) PacketAdapter {
	adapter := packetAdapterPool.Get().(*packetAdapter)
	adapter.UDPPacket = packet
	adapter.metadata = metadata
	adapter.key = NewUDPNatKeyForPacket(packet, metadata)
	return adapter
}

type WriteBack interface {
	WriteBack(b []byte, addr net.Addr) (n int, err error)
}

type WriteBackProxy interface {
	WriteBack
	UpdateWriteBack(wb WriteBack)
}

type PacketSender interface {
	// Send will send PacketAdapter nonblocking
	// the implement must call UDPPacket.Drop() inside Send
	Send(PacketAdapter)
	// Process is a blocking loop to send PacketAdapter to PacketConn and update the WriteBackProxy
	Process(PacketConn, WriteBackProxy)
	// Close stop the Process loop
	Close()
	// DoSniff will blocking after sniffer work done
	DoSniff(*Metadata) error
	// AddMapping add a destination NAT record
	AddMapping(originMetadata *Metadata, metadata *Metadata)
	// RestoreReadFrom restores destination NAT for ReadFrom. Including the port
	// avoids collapsing distinct aliases that resolve to one IP on different
	// services. The implementation returns the input when no mapping exists.
	RestoreReadFrom(addr netip.AddrPort) netip.AddrPort
	// RefreshReadDeadline keeps the UDP association alive without resetting the
	// underlying socket deadline for every packet.
	RefreshReadDeadline(PacketConn)
}

type NatTable interface {
	GetOrCreate(key UDPNatKey, maker func() PacketSender) (sender PacketSender, loaded bool, admitted bool)

	Delete(key UDPNatKey)

	// GetOrCreateLocalConn returns the transparent reply socket for remote,
	// dialing it through maker when absent. The key is a comparable
	// netip.AddrPort so the per-datagram reply path does not format a remote
	// string. maker.MakeLocalConn receives a touch callback bound to the
	// created socket; calling it refreshes the idle timestamp without a table
	// lookup or lock.
	GetOrCreateLocalConn(flow UDPNatKey, remote netip.AddrPort, maker LocalConnMaker) (*net.UDPConn, error)

	RangeForLocalConn(flow UDPNatKey, f func(key netip.AddrPort, value *net.UDPConn) bool)
}

// LocalConnMaker dials the transparent reply socket for a flow destination. It
// is an interface instead of a func value so a caller can pass an existing
// packet object without allocating a closure on every reply datagram.
type LocalConnMaker interface {
	MakeLocalConn(remote netip.AddrPort, touch func()) (*net.UDPConn, error)
}
