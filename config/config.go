package config

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"time"
	_ "unsafe"

	"github.com/Miku0139oao/aster-core/adapter"
	"github.com/Miku0139oao/aster-core/adapter/outbound"
	"github.com/Miku0139oao/aster-core/adapter/outboundgroup"
	"github.com/Miku0139oao/aster-core/adapter/provider"
	"github.com/Miku0139oao/aster-core/common/orderedmap"
	"github.com/Miku0139oao/aster-core/common/structure"
	"github.com/Miku0139oao/aster-core/common/utils"
	"github.com/Miku0139oao/aster-core/common/yaml"
	"github.com/Miku0139oao/aster-core/component/age"
	"github.com/Miku0139oao/aster-core/component/auth"
	"github.com/Miku0139oao/aster-core/component/ca"
	"github.com/Miku0139oao/aster-core/component/cidr"
	"github.com/Miku0139oao/aster-core/component/fakeip"
	"github.com/Miku0139oao/aster-core/component/geodata"
	mihomoHttp "github.com/Miku0139oao/aster-core/component/http"
	"github.com/Miku0139oao/aster-core/component/kerneldirect"
	"github.com/Miku0139oao/aster-core/component/process"
	"github.com/Miku0139oao/aster-core/component/resolver"
	"github.com/Miku0139oao/aster-core/component/sniffer"
	"github.com/Miku0139oao/aster-core/component/trafficcontrol"
	"github.com/Miku0139oao/aster-core/component/trie"
	C "github.com/Miku0139oao/aster-core/constant"
	P "github.com/Miku0139oao/aster-core/constant/provider"
	snifferTypes "github.com/Miku0139oao/aster-core/constant/sniffer"
	"github.com/Miku0139oao/aster-core/dns"
	"github.com/Miku0139oao/aster-core/listener"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/log"
	R "github.com/Miku0139oao/aster-core/rules"
	RB "github.com/Miku0139oao/aster-core/rules/bundle"
	RC "github.com/Miku0139oao/aster-core/rules/common"
	RP "github.com/Miku0139oao/aster-core/rules/provider"
	RW "github.com/Miku0139oao/aster-core/rules/wrapper"
	T "github.com/Miku0139oao/aster-core/tunnel"

	"golang.org/x/exp/slices"
)

// General config
type General struct {
	Inbound
	Mode              T.TunnelMode            `json:"mode"`
	UnifiedDelay      bool                    `json:"unified-delay"`
	LogLevel          log.LogLevel            `json:"log-level"`
	IPv6              bool                    `json:"ipv6"`
	Interface         string                  `json:"interface-name"`
	RoutingMark       int                     `json:"routing-mark"`
	GeoXUrl           GeoXUrl                 `json:"geox-url"`
	GeoAutoUpdate     bool                    `json:"geo-auto-update"`
	GeoUpdateInterval int                     `json:"geo-update-interval"`
	GeodataMode       bool                    `json:"geodata-mode"`
	GeodataLoader     string                  `json:"geodata-loader"`
	GeositeMatcher    string                  `json:"geosite-matcher"`
	TCPConcurrent     bool                    `json:"tcp-concurrent"`
	FindProcessMode   process.FindProcessMode `json:"find-process-mode"`
	Sniffing          bool                    `json:"sniffing"`
	GlobalUA          string                  `json:"global-ua"`
	ETagSupport       bool                    `json:"etag-support"`
	KeepAliveIdle     int                     `json:"keep-alive-idle"`
	KeepAliveInterval int                     `json:"keep-alive-interval"`
	DisableKeepAlive  bool                    `json:"disable-keep-alive"`
}

// Inbound config
type Inbound struct {
	Port              int            `json:"port"`
	SocksPort         int            `json:"socks-port"`
	RedirPort         int            `json:"redir-port"`
	TProxyPort        int            `json:"tproxy-port"`
	MixedPort         int            `json:"mixed-port"`
	Tun               LC.Tun         `json:"tun"`
	TuicServer        LC.TuicServer  `json:"tuic-server"`
	ShadowSocksConfig string         `json:"ss-config"`
	VmessConfig       string         `json:"vmess-config"`
	Authentication    []string       `json:"authentication"`
	SkipAuthPrefixes  []netip.Prefix `json:"skip-auth-prefixes"`
	LanAllowedIPs     []netip.Prefix `json:"lan-allowed-ips"`
	LanDisAllowedIPs  []netip.Prefix `json:"lan-disallowed-ips"`
	AllowLan          bool           `json:"allow-lan"`
	BindAddress       string         `json:"bind-address"`
	InboundTfo        bool           `json:"inbound-tfo"`
	InboundMPTCP      bool           `json:"inbound-mptcp"`
}

// GeoXUrl config
type GeoXUrl struct {
	GeoIp   string `json:"geo-ip"`
	Mmdb    string `json:"mmdb"`
	ASN     string `json:"asn"`
	GeoSite string `json:"geo-site"`
}

// Controller config
type Controller struct {
	ExternalController            string
	ExternalControllerTLS         string
	ExternalControllerUnix        string
	ExternalControllerPipe        string
	ExternalControllerRoutingMark int
	ExternalUI                    string
	ExternalUIURL                 string
	ExternalUIName                string
	ExternalDohServer             string
	Secret                        string
	Cors                          Cors
}

type Aster struct {
	Secret           string
	PublicBaseURL    string
	StorePath        string
	ManagedListeners []string
}

type Cors struct {
	AllowOrigins        []string
	AllowPrivateNetwork bool
}

// Experimental config
type Experimental struct {
	QUICGoDisableGSO       bool
	QUICGoDisableECN       bool
	IP4PEnable             bool
	IdleMemoryScavenge     bool
	IdleMemoryScavengeIdle int
}

// IPTables config
type IPTables struct {
	Enable           bool
	InboundInterface string
	Bypass           []string
	DnsRedirect      bool
}

// NTP config
type NTP struct {
	Enable        bool
	Server        string
	Port          int
	Interval      int
	DialerProxy   string
	WriteToSystem bool
}

// DNS config
type DNS struct {
	Enable                bool
	PreferH3              bool
	IPv6                  bool
	IPv6Timeout           uint
	UseHosts              bool
	UseSystemHosts        bool
	NameServer            []dns.NameServer
	Fallback              []dns.NameServer
	FallbackIPFilter      []C.IpMatcher
	FallbackDomainFilter  []C.DomainMatcher
	FallbackLazyQuery     bool
	Listen                string
	ListenRoutingMark     int
	EnhancedMode          C.DNSMode
	DefaultNameserver     []dns.NameServer
	CacheAlgorithm        string
	CacheMaxSize          int
	FakeIPRange           netip.Prefix
	FakeIPPool            *fakeip.Pool
	FakeIPRange6          netip.Prefix
	FakeIPPool6           *fakeip.Pool
	FakeIPSkipper         *fakeip.Skipper
	FakeIPTTL             int
	FakeIPDisableMapping  bool
	NameServerPolicy      []dns.Policy
	ProxyServerNameserver []dns.NameServer
	ProxyServerPolicy     []dns.Policy
	DirectNameServer      []dns.NameServer
	DirectFollowPolicy    bool
}

// Profile config
type Profile struct {
	StoreSelected bool
	StoreFakeIP   bool
}

// TLS config
type TLS struct {
	Certificate     string
	PrivateKey      string
	ClientAuthType  string
	ClientAuthCert  string
	EchKey          string
	CustomTrustCert []string
}

// Config is mihomo config manager
type Config struct {
	General        *General
	Controller     *Controller
	Aster          *Aster
	TrafficControl *trafficcontrol.Config
	Experimental   *Experimental
	IPTables       *IPTables
	NTP            *NTP
	DNS            *DNS
	Hosts          *trie.DomainTrie[resolver.HostValue]
	Profile        *Profile
	Rules          []C.Rule
	SubRules       map[string][]C.Rule
	Users          []auth.AuthUser
	Proxies        map[string]C.Proxy
	Listeners      map[string]C.InboundListener
	Providers      map[string]P.ProxyProvider
	RuleProviders  map[string]P.RuleProvider
	Tunnels        []LC.Tunnel
	Sniffer        *sniffer.Config
	TLS            *TLS

	// GeoMatcherGeneration identifies the geo matchers this configuration
	// loaded, so the others can be released once it has been applied.
	GeoMatcherGeneration uint64
}

type RawCors struct {
	AllowOrigins        []string `yaml:"allow-origins" json:"allow-origins"`
	AllowPrivateNetwork bool     `yaml:"allow-private-network" json:"allow-private-network"`
}

type RawDNS struct {
	Enable                       bool                                `yaml:"enable" json:"enable"`
	PreferH3                     bool                                `yaml:"prefer-h3" json:"prefer-h3"`
	IPv6                         bool                                `yaml:"ipv6" json:"ipv6"`
	IPv6Timeout                  uint                                `yaml:"ipv6-timeout" json:"ipv6-timeout"`
	UseHosts                     bool                                `yaml:"use-hosts" json:"use-hosts"`
	UseSystemHosts               bool                                `yaml:"use-system-hosts" json:"use-system-hosts"`
	RespectRules                 bool                                `yaml:"respect-rules" json:"respect-rules"`
	NameServer                   []string                            `yaml:"nameserver" json:"nameserver"`
	Fallback                     []string                            `yaml:"fallback" json:"fallback"`
	FallbackFilter               RawFallbackFilter                   `yaml:"fallback-filter" json:"fallback-filter"`
	FallbackLazyQuery            bool                                `yaml:"fallback-lazy-query" json:"fallback-lazy-query"`
	Listen                       string                              `yaml:"listen" json:"listen"`
	ListenRoutingMark            int                                 `yaml:"listen-routing-mark" json:"listen-routing-mark"`
	EnhancedMode                 C.DNSMode                           `yaml:"enhanced-mode" json:"enhanced-mode"`
	FakeIPRange                  string                              `yaml:"fake-ip-range" json:"fake-ip-range"`
	FakeIPRange6                 string                              `yaml:"fake-ip-range6" json:"fake-ip-range6"`
	FakeIPFilter                 []string                            `yaml:"fake-ip-filter" json:"fake-ip-filter"`
	FakeIPFilterMode             C.FilterMode                        `yaml:"fake-ip-filter-mode" json:"fake-ip-filter-mode"`
	FakeIPDisableMapping         bool                                `yaml:"fake-ip-disable-mapping" json:"fake-ip-disable-mapping"`
	FakeIPTTL                    int                                 `yaml:"fake-ip-ttl" json:"fake-ip-ttl"`
	DefaultNameserver            []string                            `yaml:"default-nameserver" json:"default-nameserver"`
	CacheAlgorithm               string                              `yaml:"cache-algorithm" json:"cache-algorithm"`
	CacheMaxSize                 int                                 `yaml:"cache-max-size" json:"cache-max-size"`
	NameServerPolicy             *orderedmap.OrderedMap[string, any] `yaml:"nameserver-policy" json:"nameserver-policy"`
	ProxyServerNameserver        []string                            `yaml:"proxy-server-nameserver" json:"proxy-server-nameserver"`
	ProxyServerNameserverPolicy  *orderedmap.OrderedMap[string, any] `yaml:"proxy-server-nameserver-policy" json:"proxy-server-nameserver-policy"`
	DirectNameServer             []string                            `yaml:"direct-nameserver" json:"direct-nameserver"`
	DirectNameServerFollowPolicy bool                                `yaml:"direct-nameserver-follow-policy" json:"direct-nameserver-follow-policy"`
}

type RawFallbackFilter struct {
	GeoIP     bool     `yaml:"geoip" json:"geoip"`
	GeoIPCode string   `yaml:"geoip-code" json:"geoip-code"`
	IPCIDR    []string `yaml:"ipcidr" json:"ipcidr"`
	Domain    []string `yaml:"domain" json:"domain"`
	GeoSite   []string `yaml:"geosite" json:"geosite"`
}

type RawClashForAndroid struct {
	AppendSystemDNS   bool   `yaml:"append-system-dns" json:"append-system-dns"`
	UiSubtitlePattern string `yaml:"ui-subtitle-pattern" json:"ui-subtitle-pattern"`
}

type RawNTP struct {
	Enable        bool   `yaml:"enable" json:"enable"`
	Server        string `yaml:"server" json:"server"`
	Port          int    `yaml:"port" json:"port"`
	Interval      int    `yaml:"interval" json:"interval"`
	DialerProxy   string `yaml:"dialer-proxy" json:"dialer-proxy"`
	WriteToSystem bool   `yaml:"write-to-system" json:"write-to-system"`
}

type RawTun struct {
	Enable              bool       `yaml:"enable" json:"enable"`
	Device              string     `yaml:"device" json:"device"`
	Stack               C.TUNStack `yaml:"stack" json:"stack"`
	DNSMode             string     `yaml:"dns-mode" json:"dns-mode"`
	DNSHijack           []string   `yaml:"dns-hijack" json:"dns-hijack"`
	AutoRoute           bool       `yaml:"auto-route" json:"auto-route"`
	AutoDetectInterface bool       `yaml:"auto-detect-interface" json:"auto-detect-interface"`

	MTU        uint32 `yaml:"mtu" json:"mtu,omitempty"`
	GSO        bool   `yaml:"gso" json:"gso,omitempty"`
	GSOMaxSize uint32 `yaml:"gso-max-size" json:"gso-max-size,omitempty"`
	// Inet4Address           []netip.Prefix `yaml:"inet4-address" json:"inet4-address,omitempty"`
	Inet6Address                          []netip.Prefix `yaml:"inet6-address" json:"inet6-address,omitempty"`
	IPRoute2TableIndex                    int            `yaml:"iproute2-table-index" json:"iproute2-table-index,omitempty"`
	IPRoute2RuleIndex                     int            `yaml:"iproute2-rule-index" json:"iproute2-rule-index,omitempty"`
	AutoRedirect                          bool           `yaml:"auto-redirect" json:"auto-redirect,omitempty"`
	KernelDirect                          bool           `yaml:"kernel-direct" json:"kernel-direct,omitempty"`
	KernelDirectMaxEntries                uint32         `yaml:"kernel-direct-max-entries" json:"kernel-direct-max-entries,omitempty"`
	KernelDirectEBPF                      bool           `yaml:"kernel-direct-ebpf" json:"kernel-direct-ebpf,omitempty"`
	KernelDirectEBPFRequired              bool           `yaml:"kernel-direct-ebpf-required" json:"kernel-direct-ebpf-required,omitempty"`
	KernelDirectEBPFInterfaces            []string       `yaml:"kernel-direct-ebpf-interfaces" json:"kernel-direct-ebpf-interfaces,omitempty"`
	KernelDirectEBPFMark                  uint32         `yaml:"kernel-direct-ebpf-mark" json:"kernel-direct-ebpf-mark,omitempty"`
	KernelDirectEBPFMaxEntries            uint32         `yaml:"kernel-direct-ebpf-max-entries" json:"kernel-direct-ebpf-max-entries,omitempty"`
	KernelDirectEBPFProxy                 bool           `yaml:"kernel-direct-ebpf-proxy" json:"kernel-direct-ebpf-proxy,omitempty"`
	KernelDirectEBPFProxyRedirect         bool           `yaml:"kernel-direct-ebpf-proxy-redirect" json:"kernel-direct-ebpf-proxy-redirect,omitempty"`
	KernelDirectEBPFProxyMark             uint32         `yaml:"kernel-direct-ebpf-proxy-mark" json:"kernel-direct-ebpf-proxy-mark,omitempty"`
	KernelDirectEBPFFlowEntries           uint32         `yaml:"kernel-direct-ebpf-flow-entries" json:"kernel-direct-ebpf-flow-entries,omitempty"`
	KernelDirectEBPFDirectPrefixes        []netip.Prefix `yaml:"kernel-direct-ebpf-direct-prefixes" json:"kernel-direct-ebpf-direct-prefixes,omitempty"`
	KernelDirectEBPFProxyPrefixes         []netip.Prefix `yaml:"kernel-direct-ebpf-proxy-prefixes" json:"kernel-direct-ebpf-proxy-prefixes,omitempty"`
	AutoRedirectInputMark                 uint32         `yaml:"auto-redirect-input-mark" json:"auto-redirect-input-mark,omitempty"`
	AutoRedirectOutputMark                uint32         `yaml:"auto-redirect-output-mark" json:"auto-redirect-output-mark,omitempty"`
	AutoRedirectIPRoute2FallbackRuleIndex int            `yaml:"auto-redirect-iproute2-fallback-rule-index" json:"auto-redirect-iproute2-fallback-rule-index,omitempty"`
	LoopbackAddress                       []netip.Addr   `yaml:"loopback-address" json:"loopback-address,omitempty"`
	StrictRoute                           bool           `yaml:"strict-route" json:"strict-route,omitempty"`
	RouteAddress                          []netip.Prefix `yaml:"route-address" json:"route-address,omitempty"`
	RouteAddressSet                       []string       `yaml:"route-address-set" json:"route-address-set,omitempty"`
	RouteExcludeAddress                   []netip.Prefix `yaml:"route-exclude-address" json:"route-exclude-address,omitempty"`
	RouteExcludeAddressSet                []string       `yaml:"route-exclude-address-set" json:"route-exclude-address-set,omitempty"`
	IncludeInterface                      []string       `yaml:"include-interface" json:"include-interface,omitempty"`
	ExcludeInterface                      []string       `yaml:"exclude-interface" json:"exclude-interface,omitempty"`
	IncludeUID                            []uint32       `yaml:"include-uid" json:"include-uid,omitempty"`
	IncludeUIDRange                       []string       `yaml:"include-uid-range" json:"include-uid-range,omitempty"`
	ExcludeUID                            []uint32       `yaml:"exclude-uid" json:"exclude-uid,omitempty"`
	ExcludeUIDRange                       []string       `yaml:"exclude-uid-range" json:"exclude-uid-range,omitempty"`
	ExcludeSrcPort                        []uint16       `yaml:"exclude-src-port" json:"exclude-src-port,omitempty"`
	ExcludeSrcPortRange                   []string       `yaml:"exclude-src-port-range" json:"exclude-src-port-range,omitempty"`
	ExcludeDstPort                        []uint16       `yaml:"exclude-dst-port" json:"exclude-dst-port,omitempty"`
	ExcludeDstPortRange                   []string       `yaml:"exclude-dst-port-range" json:"exclude-dst-port-range,omitempty"`
	IncludeAndroidUser                    []int          `yaml:"include-android-user" json:"include-android-user,omitempty"`
	IncludePackage                        []string       `yaml:"include-package" json:"include-package,omitempty"`
	ExcludePackage                        []string       `yaml:"exclude-package" json:"exclude-package,omitempty"`
	IncludeMACAddress                     []string       `yaml:"include-mac-address" json:"include-mac-address,omitempty"`
	ExcludeMACAddress                     []string       `yaml:"exclude-mac-address" json:"exclude-mac-address,omitempty"`
	EndpointIndependentNat                bool           `yaml:"endpoint-independent-nat" json:"endpoint-independent-nat,omitempty"`
	UDPTimeout                            int64          `yaml:"udp-timeout" json:"udp-timeout,omitempty"`
	ICMPTimeout                           int64          `yaml:"icmp-timeout" json:"icmp-timeout,omitempty"`
	DisableICMPForwarding                 bool           `yaml:"disable-icmp-forwarding" json:"disable-icmp-forwarding,omitempty"`
	// congestion-controller only affects the mips stack. Validate against
	// mipstack's registered controls before replacing a live TUN listener.
	CongestionController string `yaml:"congestion-controller" json:"congestion-controller,omitempty"`
	FileDescriptor       int    `yaml:"file-descriptor" json:"file-descriptor"`

	Inet4RouteAddress        []netip.Prefix `yaml:"inet4-route-address" json:"inet4-route-address,omitempty"`
	Inet6RouteAddress        []netip.Prefix `yaml:"inet6-route-address" json:"inet6-route-address,omitempty"`
	Inet4RouteExcludeAddress []netip.Prefix `yaml:"inet4-route-exclude-address" json:"inet4-route-exclude-address,omitempty"`
	Inet6RouteExcludeAddress []netip.Prefix `yaml:"inet6-route-exclude-address" json:"inet6-route-exclude-address,omitempty"`

	// darwin special config
	RecvMsgX bool `yaml:"recvmsgx" json:"recvmsgx,omitempty"`
	SendMsgX bool `yaml:"sendmsgx" json:"sendmsgx,omitempty"`

	// gvisor special config (Non-public option; do not include it in the document.)
	ProcessorsPerChannel int `yaml:"processors-per-channel" json:"processors-per-channel,omitempty"`
}

type RawTuicServer struct {
	Enable                bool              `yaml:"enable" json:"enable"`
	Listen                string            `yaml:"listen" json:"listen"`
	Token                 []string          `yaml:"token" json:"token"`
	Users                 map[string]string `yaml:"users" json:"users,omitempty"`
	Certificate           string            `yaml:"certificate" json:"certificate"`
	PrivateKey            string            `yaml:"private-key" json:"private-key"`
	CongestionController  string            `yaml:"congestion-controller" json:"congestion-controller,omitempty"`
	MaxIdleTime           int               `yaml:"max-idle-time" json:"max-idle-time,omitempty"`
	AuthenticationTimeout int               `yaml:"authentication-timeout" json:"authentication-timeout,omitempty"`
	ALPN                  []string          `yaml:"alpn" json:"alpn,omitempty"`
	MaxUdpRelayPacketSize int               `yaml:"max-udp-relay-packet-size" json:"max-udp-relay-packet-size,omitempty"`
	CWND                  int               `yaml:"cwnd" json:"cwnd,omitempty"`
	BBRProfile            string            `yaml:"bbr-profile" json:"bbr-profile,omitempty"`
}

type RawIPTables struct {
	Enable           bool     `yaml:"enable" json:"enable"`
	InboundInterface string   `yaml:"inbound-interface" json:"inbound-interface"`
	Bypass           []string `yaml:"bypass" json:"bypass"`
	DnsRedirect      bool     `yaml:"dns-redirect" json:"dns-redirect"`
}

type RawExperimental struct {
	Fingerprints           []string `yaml:"fingerprints" json:"fingerprints"`
	QUICGoDisableGSO       bool     `yaml:"quic-go-disable-gso" json:"quic-go-disable-gso"`
	QUICGoDisableECN       bool     `yaml:"quic-go-disable-ecn" json:"quic-go-disable-ecn"`
	IP4PEnable             bool     `yaml:"dialer-ip4p-convert" json:"dialer-ip4p-convert"`
	IdleMemoryScavenge     bool     `yaml:"idle-memory-scavenge" json:"idle-memory-scavenge"`
	IdleMemoryScavengeIdle int      `yaml:"idle-memory-scavenge-idle" json:"idle-memory-scavenge-idle"`
}

type RawProfile struct {
	StoreSelected bool `yaml:"store-selected" json:"store-selected"`
	StoreFakeIP   bool `yaml:"store-fake-ip" json:"store-fake-ip"`
}

type RawGeoXUrl struct {
	GeoIp   string `yaml:"geoip" json:"geoip"`
	Mmdb    string `yaml:"mmdb" json:"mmdb"`
	ASN     string `yaml:"asn" json:"asn"`
	GeoSite string `yaml:"geosite" json:"geosite"`
}

type RawSniffer struct {
	Enable          bool     `yaml:"enable" json:"enable"`
	OverrideDest    bool     `yaml:"override-destination" json:"override-destination"`
	Sniffing        []string `yaml:"sniffing" json:"sniffing"`
	ForceDomain     []string `yaml:"force-domain" json:"force-domain"`
	SkipSrcAddress  []string `yaml:"skip-src-address" json:"skip-src-address"`
	SkipDstAddress  []string `yaml:"skip-dst-address" json:"skip-dst-address"`
	SkipDomain      []string `yaml:"skip-domain" json:"skip-domain"`
	Ports           []string `yaml:"port-whitelist" json:"port-whitelist"`
	ForceDnsMapping bool     `yaml:"force-dns-mapping" json:"force-dns-mapping"`
	ParsePureIp     bool     `yaml:"parse-pure-ip" json:"parse-pure-ip"`

	Sniff map[string]RawSniffingConfig `yaml:"sniff" json:"sniff"`
}

type RawSniffingConfig struct {
	Ports        []string `yaml:"ports" json:"ports"`
	OverrideDest *bool    `yaml:"override-destination" json:"override-destination"`
}

type RawTLS struct {
	Certificate     string   `yaml:"certificate" json:"certificate"`
	PrivateKey      string   `yaml:"private-key" json:"private-key"`
	ClientAuthType  string   `yaml:"client-auth-type" json:"client-auth-type"`
	ClientAuthCert  string   `yaml:"client-auth-cert" json:"client-auth-cert"`
	EchKey          string   `yaml:"ech-key" json:"ech-key"`
	CustomTrustCert []string `yaml:"custom-certifactes" json:"custom-certifactes"`
	// CustomCertificates is the correct spelling of custom-certifactes, which
	// wins when a configuration has both.
	CustomCertificates []string `yaml:"custom-certificates" json:"custom-certificates,omitempty"`
}

type RawAster struct {
	Secret           string   `yaml:"secret" json:"secret"`
	PublicBaseURL    string   `yaml:"public-base-url" json:"public-base-url"`
	Store            string   `yaml:"store" json:"store"`
	ManagedListeners []string `yaml:"managed-listeners" json:"managed-listeners"`
}

type RawConfig struct {
	Port                          int                       `yaml:"port" json:"port"`
	SocksPort                     int                       `yaml:"socks-port" json:"socks-port"`
	RedirPort                     int                       `yaml:"redir-port" json:"redir-port"`
	TProxyPort                    int                       `yaml:"tproxy-port" json:"tproxy-port"`
	MixedPort                     int                       `yaml:"mixed-port" json:"mixed-port"`
	ShadowSocksConfig             string                    `yaml:"ss-config" json:"ss-config"`
	VmessConfig                   string                    `yaml:"vmess-config" json:"vmess-config"`
	InboundTfo                    bool                      `yaml:"inbound-tfo" json:"inbound-tfo"`
	InboundMPTCP                  bool                      `yaml:"inbound-mptcp" json:"inbound-mptcp"`
	Authentication                []string                  `yaml:"authentication" json:"authentication"`
	SkipAuthPrefixes              []netip.Prefix            `yaml:"skip-auth-prefixes" json:"skip-auth-prefixes"`
	LanAllowedIPs                 []netip.Prefix            `yaml:"lan-allowed-ips" json:"lan-allowed-ips"`
	LanDisAllowedIPs              []netip.Prefix            `yaml:"lan-disallowed-ips" json:"lan-disallowed-ips"`
	AllowLan                      bool                      `yaml:"allow-lan" json:"allow-lan"`
	BindAddress                   string                    `yaml:"bind-address" json:"bind-address"`
	Mode                          T.TunnelMode              `yaml:"mode" json:"mode"`
	UnifiedDelay                  bool                      `yaml:"unified-delay" json:"unified-delay"`
	LogLevel                      log.LogLevel              `yaml:"log-level" json:"log-level"`
	IPv6                          bool                      `yaml:"ipv6" json:"ipv6"`
	ExternalController            string                    `yaml:"external-controller" json:"external-controller"`
	ExternalControllerRoutingMark int                       `yaml:"external-controller-routing-mark" json:"external-controller-routing-mark"`
	ExternalControllerPipe        string                    `yaml:"external-controller-pipe" json:"external-controller-pipe"`
	ExternalControllerUnix        string                    `yaml:"external-controller-unix" json:"external-controller-unix"`
	ExternalControllerTLS         string                    `yaml:"external-controller-tls" json:"external-controller-tls"`
	ExternalControllerCors        RawCors                   `yaml:"external-controller-cors" json:"external-controller-cors"`
	ExternalUI                    string                    `yaml:"external-ui" json:"external-ui"`
	ExternalUIURL                 string                    `yaml:"external-ui-url" json:"external-ui-url"`
	ExternalUIName                string                    `yaml:"external-ui-name" json:"external-ui-name"`
	ExternalDohServer             string                    `yaml:"external-doh-server" json:"external-doh-server"`
	Secret                        string                    `yaml:"secret" json:"secret"`
	Aster                         *RawAster                 `yaml:"aster,omitempty" json:"aster,omitempty"`
	TrafficControl                *trafficcontrol.RawConfig `yaml:"traffic-control,omitempty" json:"traffic-control,omitempty"`
	Interface                     string                    `yaml:"interface-name" json:"interface-name"`
	RoutingMark                   int                       `yaml:"routing-mark" json:"routing-mark"`
	Tunnels                       []LC.Tunnel               `yaml:"tunnels" json:"tunnels"`
	GeoAutoUpdate                 bool                      `yaml:"geo-auto-update" json:"geo-auto-update"`
	GeoUpdateInterval             int                       `yaml:"geo-update-interval" json:"geo-update-interval"`
	GeodataMode                   bool                      `yaml:"geodata-mode" json:"geodata-mode"`
	GeodataLoader                 string                    `yaml:"geodata-loader" json:"geodata-loader"`
	GeositeMatcher                string                    `yaml:"geosite-matcher" json:"geosite-matcher"`
	TCPConcurrent                 bool                      `yaml:"tcp-concurrent" json:"tcp-concurrent"`
	FindProcessMode               process.FindProcessMode   `yaml:"find-process-mode" json:"find-process-mode"`
	GlobalClientFingerprint       string                    `yaml:"global-client-fingerprint" json:"global-client-fingerprint"`
	GlobalUA                      string                    `yaml:"global-ua" json:"global-ua"`
	ETagSupport                   bool                      `yaml:"etag-support" json:"etag-support"`
	KeepAliveIdle                 int                       `yaml:"keep-alive-idle" json:"keep-alive-idle"`
	KeepAliveInterval             int                       `yaml:"keep-alive-interval" json:"keep-alive-interval"`
	DisableKeepAlive              bool                      `yaml:"disable-keep-alive" json:"disable-keep-alive"`

	ProxyProvider map[string]map[string]any `yaml:"proxy-providers" json:"proxy-providers"`
	RuleProvider  map[string]map[string]any `yaml:"rule-providers" json:"rule-providers"`
	Proxy         []map[string]any          `yaml:"proxies" json:"proxies"`
	ProxyGroup    []map[string]any          `yaml:"proxy-groups" json:"proxy-groups"`
	Rule          []string                  `yaml:"rules" json:"rule"`
	SubRules      map[string][]string       `yaml:"sub-rules" json:"sub-rules"`
	Listeners     []map[string]any          `yaml:"listeners" json:"listeners"`
	Hosts         map[string]any            `yaml:"hosts" json:"hosts"`
	DNS           RawDNS                    `yaml:"dns" json:"dns"`
	NTP           RawNTP                    `yaml:"ntp" json:"ntp"`
	Tun           RawTun                    `yaml:"tun" json:"tun"`
	TuicServer    RawTuicServer             `yaml:"tuic-server" json:"tuic-server"`
	IPTables      RawIPTables               `yaml:"iptables" json:"iptables"`
	Experimental  RawExperimental           `yaml:"experimental" json:"experimental"`
	Profile       RawProfile                `yaml:"profile" json:"profile"`
	GeoXUrl       RawGeoXUrl                `yaml:"geox-url" json:"geox-url"`
	Sniffer       RawSniffer                `yaml:"sniffer" json:"sniffer"`
	TLS           RawTLS                    `yaml:"tls" json:"tls"`

	ClashForAndroid RawClashForAndroid `yaml:"clash-for-android" json:"clash-for-android"`
}

// Parse config
func Parse(buf []byte) (*Config, error) {
	rawCfg, node, err := unmarshalRawConfig(buf)
	if err != nil {
		return nil, err
	}

	issues := &issueCollector{issues: findUnknownFields(node, reflect.TypeFor[RawConfig](), "")}
	cfg, err := parseRawConfig(rawCfg, issues)
	// The warnings of a rejected configuration are printed too, because a
	// misspelled field is often the reason for the error.
	issues.resolve(node)
	logWarnings(defaultSourceName, issues.issues)
	return cfg, err
}

// defaultSourceName stands for the configuration in warnings. The parser only
// sees its content, not where it came from.
const defaultSourceName = "config.yaml"

func DefaultRawConfig() *RawConfig {
	return &RawConfig{
		AllowLan:          false,
		BindAddress:       "*",
		LanAllowedIPs:     []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("::/0")},
		IPv6:              true,
		Mode:              T.Rule,
		GeoAutoUpdate:     false,
		GeoUpdateInterval: 24,
		GeodataMode:       geodata.GeodataMode(),
		GeodataLoader:     "memconservative",
		UnifiedDelay:      false,
		Authentication:    []string{},
		LogLevel:          log.INFO,
		Hosts:             map[string]any{},
		Rule:              []string{},
		Proxy:             []map[string]any{},
		ProxyGroup:        []map[string]any{},
		TCPConcurrent:     false,
		FindProcessMode:   process.FindProcessStrict,
		GlobalUA:          "clash.meta/" + C.Version,
		ETagSupport:       true,
		DNS: RawDNS{
			Enable:         false,
			IPv6:           false,
			UseHosts:       true,
			UseSystemHosts: true,
			IPv6Timeout:    100,
			EnhancedMode:   C.DNSMapping,
			FakeIPRange:    "198.18.0.1/16",
			FakeIPTTL:      1,
			FallbackFilter: RawFallbackFilter{
				GeoIP:     true,
				GeoIPCode: "CN",
				IPCIDR:    []string{},
				GeoSite:   []string{},
			},
			DefaultNameserver: []string{
				"114.114.114.114",
				"223.5.5.5",
				"8.8.8.8",
				"1.0.0.1",
			},
			NameServer: []string{
				"https://doh.pub/dns-query",
				"tls://223.5.5.5:853",
			},
			FakeIPFilter: []string{
				"dns.msftncsi.com",
				"www.msftncsi.com",
				"www.msftconnecttest.com",
			},
			FakeIPFilterMode: C.FilterBlackList,
		},
		NTP: RawNTP{
			Enable:        false,
			WriteToSystem: false,
			Server:        "time.apple.com",
			Port:          123,
			Interval:      30,
		},
		Tun: RawTun{
			Enable: false,
			Device: "",
			// Aster keeps gVisor as the default stack. Upstream mihomo flipped this
			// default to mips (63bd52ec), but aster's release builds and all
			// Kernel DIRECT testing are gVisor-based, so the flip is deliberately skipped.
			Stack:                C.TunGvisor,
			DNSHijack:            []string{"0.0.0.0:53"}, // default hijack all dns query
			AutoRoute:            true,
			AutoDetectInterface:  true,
			Inet6Address:         []netip.Prefix{netip.MustParsePrefix("fdfe:dcba:9876::1/126")},
			RecvMsgX:             true,
			SendMsgX:             false, // In the current implementation, if enabled, the kernel may freeze during multi-thread downloads, so it is disabled by default.
			ProcessorsPerChannel: 1,     // For most users, memory usage is more important than peak performance. Setting this to 1 can significantly reduce memory consumption.
		},
		TuicServer: RawTuicServer{
			Enable:                false,
			Token:                 nil,
			Users:                 nil,
			Certificate:           "",
			PrivateKey:            "",
			Listen:                "",
			CongestionController:  "",
			MaxIdleTime:           15000,
			AuthenticationTimeout: 1000,
			ALPN:                  []string{"h3"},
			MaxUdpRelayPacketSize: 1500,
		},
		IPTables: RawIPTables{
			Enable:           false,
			InboundInterface: "lo",
			Bypass:           []string{},
			DnsRedirect:      true,
		},
		Experimental: RawExperimental{
			// https://github.com/quic-go/quic-go/issues/4178
			// Quic-go currently cannot automatically fall back on platforms that do not support ecn, so this feature is turned off by default.
			QUICGoDisableECN: true,
		},
		Profile: RawProfile{
			StoreSelected: true,
		},
		GeoXUrl: RawGeoXUrl{
			Mmdb:    "https://github.com/MetaCubeX/meta-rules-dat/releases/download/latest/geoip.metadb",
			ASN:     "https://github.com/MetaCubeX/meta-rules-dat/releases/download/latest/GeoLite2-ASN.mmdb",
			GeoIp:   "https://github.com/MetaCubeX/meta-rules-dat/releases/download/latest/geoip.dat",
			GeoSite: "https://github.com/MetaCubeX/meta-rules-dat/releases/download/latest/geosite.dat",
		},
		Sniffer: RawSniffer{
			Enable:          false,
			Sniff:           map[string]RawSniffingConfig{},
			ForceDomain:     []string{},
			SkipDomain:      []string{},
			Ports:           []string{},
			ForceDnsMapping: true,
			ParsePureIp:     true,
			OverrideDest:    true,
		},
		ExternalUIURL: "https://github.com/MetaCubeX/metacubexd/archive/refs/heads/gh-pages.zip",
		ExternalControllerCors: RawCors{
			AllowOrigins:        []string{"*"},
			AllowPrivateNetwork: true,
		},
	}
}

func UnmarshalRawConfig(buf []byte) (*RawConfig, error) {
	rawCfg, _, err := unmarshalRawConfig(buf)
	return rawCfg, err
}

// unmarshalRawConfig is UnmarshalRawConfig that also returns the parsed
// document, which knows the position of every value. The document is still
// returned when it cannot be decoded, and nil when it cannot be decrypted or is
// not valid YAML.
func unmarshalRawConfig(buf []byte) (*RawConfig, *yaml.Node, error) {
	// decrypt config
	buf, err := age.DecryptBytes(buf)
	if err != nil {
		return nil, nil, fmt.Errorf("decrypt config error: %w", err)
	}

	node, err := yaml.ParseNode(buf)
	if err != nil {
		return nil, nil, err
	}

	// config with default value
	rawCfg := DefaultRawConfig()
	if err := node.Decode(rawCfg); err != nil {
		return nil, node, err
	}

	return rawCfg, node, nil
}

func ParseRawConfig(rawCfg *RawConfig) (*Config, error) {
	issues := &issueCollector{}
	cfg, err := parseRawConfig(rawCfg, issues)
	logWarnings(defaultSourceName, issues.issues)
	return cfg, err
}

// parseRawConfig is ParseRawConfig with the collector of the caller, who also
// has to print the warnings. When issues keeps going, everything that does not
// depend on a rejected item is still parsed. The returned configuration is
// incomplete then and must not be applied if issues holds an error. An error is
// only returned in that mode when the rest cannot be checked at all.
func parseRawConfig(rawCfg *RawConfig, issues *issueCollector) (*Config, error) {
	config := &Config{GeoMatcherGeneration: geodata.BeginMatcherGeneration()}
	log.Infoln("Start initial configuration in progress") // Segment finished in xxm
	startTime := time.Now()

	general, err := parseGeneral(rawCfg)
	if err != nil {
		return nil, err
	}
	config.General = general

	// Parse-time helpers need the candidate settings without publishing them to
	// live globals: traffic keeps running against the committed configuration
	// while a reload is parsed.
	pc := newParseContext(general)

	// We need to temporarily apply some general settings and roll back after
	// parsing the complete configuration. Geodata settings are deliberately not
	// part of this temporary update: parse-time geodata consumers receive the
	// candidate settings through pc instead.
	rollback := temporaryUpdateGeneral(config.General)
	defer rollback()

	controller, err := parseController(rawCfg, issues)
	if err != nil {
		return nil, err
	}
	config.Controller = controller

	experimental, err := parseExperimental(rawCfg)
	if err != nil {
		if err := issues.fail("experimental.idle-memory-scavenge-idle", "", "", err); err != nil {
			return nil, err
		}
	}
	config.Experimental = experimental

	iptables, err := parseIPTables(rawCfg)
	if err != nil {
		return nil, err
	}
	config.IPTables = iptables

	ntpCfg, err := parseNTP(rawCfg)
	if err != nil {
		return nil, err
	}
	config.NTP = ntpCfg

	profile, err := parseProfile(rawCfg)
	if err != nil {
		return nil, err
	}
	config.Profile = profile

	tlsCfg, err := parseTLS(rawCfg)
	if err != nil {
		return nil, err
	}
	config.TLS = tlsCfg

	// Some proxies keep the certificate pool that is current while they are
	// created, so the custom certificates have to be in place before that. The
	// pool they keep stays valid after the rollback because a published pool never
	// changes. Invalid certificates are reported when the configuration is applied.
	_, rollbackCertificates := ca.ReplaceCertificates(tlsCfg.CustomTrustCert)
	defer rollbackCertificates()

	proxies, providers, err := parseProxies(rawCfg, issues)
	if err != nil {
		return nil, err
	}
	config.Proxies = proxies
	config.Providers = providers

	listeners, err := parseListeners(rawCfg, issues)
	if err != nil {
		return nil, err
	}
	config.Listeners = listeners

	aster, err := parseAster(rawCfg.Aster, listeners, issues)
	if err != nil {
		return nil, err
	}
	config.Aster = aster

	trafficControl, err := trafficcontrol.ParseConfig(rawCfg.TrafficControl, func(path string) (string, error) {
		resolved := C.Path.Resolve(path)
		if !C.Path.IsSafePath(resolved) {
			return "", C.Path.ErrNotSafePath(resolved)
		}
		return resolved, nil
	})
	if err != nil {
		if err := issues.fail("traffic-control", "", "", err); err != nil {
			return nil, err
		}
	}
	config.TrafficControl = trafficControl

	log.Infoln("Geodata Loader mode: %s", pc.settings.LoaderName())
	log.Infoln("Geosite Matcher implementation: %s", pc.settings.SiteMatcherName())
	ruleProviders, err := parseRuleProviders(rawCfg, pc, issues)
	if err != nil {
		return nil, err
	}
	config.RuleProviders = ruleProviders

	parser := &ruleParser{
		proxies:       proxies,
		ruleProviders: ruleProviders,
		subRuleLines:  rawCfg.SubRules,
		subRules:      make(map[string][]C.Rule, len(rawCfg.SubRules)),
		issues:        issues,
		pc:            pc,
	}

	subRules, err := parser.parseSubRules()
	if err != nil {
		return nil, err
	}

	rules, err := parser.parseRules(rawCfg.Rule, "rules")
	if err != nil {
		return nil, err
	}
	for i, rule := range rules { // only wrap top level rules
		rules[i] = RW.NewRuleWrapper(rule)
	}
	RW.BindStats(rules)
	config.Rules = rules

	maps.Copy(parser.subRules, subRules)
	config.SubRules = parser.subRules

	hosts, err := parseHosts(rawCfg, issues)
	if err != nil {
		return nil, err
	}
	config.Hosts = hosts

	parseIPV6(rawCfg) // must before DNS and Tun

	dnsCfg, err := parseDNS(rawCfg, ruleProviders, pc, issues)
	if err != nil {
		return nil, err
	}
	config.DNS = dnsCfg

	err = parseTun(rawCfg.Tun, dnsCfg, config.General)
	if err != nil {
		if err := issues.fail("tun", "", "", err); err != nil {
			return nil, err
		}
	}

	if err := ValidateIPTables(config); err != nil { // must after DNS and Tun
		if err := issues.fail("iptables", "", "", err); err != nil {
			return nil, err
		}
	}

	err = parseTuicServer(rawCfg.TuicServer, config.General)
	if err != nil {
		return nil, err
	}

	config.Users = parseAuthentication(rawCfg.Authentication)

	config.Tunnels = rawCfg.Tunnels
	// verify tunnels
	for idx, t := range config.Tunnels {
		if len(t.Proxy) > 0 {
			if _, ok := config.Proxies[t.Proxy]; !ok {
				missing := &notFoundError{
					kindProxy, t.Proxy, fmt.Sprintf("tunnel proxy %s not found", t.Proxy),
					func() []string { return sortedKeys(config.Proxies) },
				}
				if err := issues.failItem(elementPath("tunnels", idx), "", missing); err != nil {
					return nil, err
				}
			}
		}
	}

	config.Sniffer, err = parseSniffer(rawCfg.Sniffer, ruleProviders, pc, issues)
	if err != nil {
		return nil, err
	}

	// Publish the rule providers consumed outside tunnel rules (sniffer
	// matchers and DNS fake-ip-filter / nameserver-policy), so a provider
	// refresh that can change their results is still treated as referenced.
	// A check keeps going after errors and is never applied, so it must not
	// replace the references of the running configuration.
	if !issues.keepGoing {
		T.UpdateExternalRuleProviderReferences(pc.externalRuleProviderNames())
	}

	elapsedTime := time.Since(startTime) / time.Millisecond                     // duration in ms
	log.Infoln("Initial configuration complete, total time: %dms", elapsedTime) // Segment finished in xxm

	return config, nil
}

// parseContext carries candidate settings and parse-time bookkeeping without
// publishing them to live globals.
type parseContext struct {
	settings              geodata.Settings
	externalRuleProviders map[string]struct{}
}

func newParseContext(general *General) *parseContext {
	return &parseContext{
		settings: geodata.NewSettings(
			general.GeodataMode,
			general.GeodataLoader,
			general.GeositeMatcher,
			general.GeoXUrl.GeoIp,
			general.GeoXUrl.GeoSite,
			general.GeoXUrl.Mmdb,
			general.GeoXUrl.ASN,
		),
		externalRuleProviders: make(map[string]struct{}),
	}
}

// parseRule parses one rule with the candidate geodata settings.
func (pc *parseContext) parseRule(tp, payload, target string, params []string, subRules map[string][]C.Rule) (C.Rule, error) {
	return R.ParseRuleWithSettings(pc.settings, tp, payload, target, params, subRules)
}

// ruleParser returns a rule parser bound to the candidate geodata settings.
func (pc *parseContext) ruleParser() RC.ParseRuleFunc {
	return R.NewRuleParser(pc.settings)
}

func (pc *parseContext) addExternalRuleProvider(name string) {
	if name != "" {
		pc.externalRuleProviders[name] = struct{}{}
	}
}

func (pc *parseContext) externalRuleProviderNames() []string {
	names := make([]string, 0, len(pc.externalRuleProviders))
	for name := range pc.externalRuleProviders {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

//go:linkname temporaryUpdateGeneral
func temporaryUpdateGeneral(general *General) func()

func parseGeneral(cfg *RawConfig) (*General, error) {
	if cfg.GlobalClientFingerprint != "" {
		log.Errorln("The `global-client-fingerprint` configuration is removed, please set `client-fingerprint` directly on the proxy instead")
	}
	return &General{
		Inbound: Inbound{
			Port:              cfg.Port,
			SocksPort:         cfg.SocksPort,
			RedirPort:         cfg.RedirPort,
			TProxyPort:        cfg.TProxyPort,
			MixedPort:         cfg.MixedPort,
			ShadowSocksConfig: cfg.ShadowSocksConfig,
			VmessConfig:       cfg.VmessConfig,
			AllowLan:          cfg.AllowLan,
			SkipAuthPrefixes:  cfg.SkipAuthPrefixes,
			LanAllowedIPs:     cfg.LanAllowedIPs,
			LanDisAllowedIPs:  cfg.LanDisAllowedIPs,
			BindAddress:       cfg.BindAddress,
			InboundTfo:        cfg.InboundTfo,
			InboundMPTCP:      cfg.InboundMPTCP,
		},
		UnifiedDelay: cfg.UnifiedDelay,
		Mode:         cfg.Mode,
		LogLevel:     cfg.LogLevel,
		IPv6:         cfg.IPv6,
		Interface:    cfg.Interface,
		RoutingMark:  cfg.RoutingMark,
		GeoXUrl: GeoXUrl{
			GeoIp:   cfg.GeoXUrl.GeoIp,
			Mmdb:    cfg.GeoXUrl.Mmdb,
			ASN:     cfg.GeoXUrl.ASN,
			GeoSite: cfg.GeoXUrl.GeoSite,
		},
		GeoAutoUpdate:     cfg.GeoAutoUpdate,
		GeoUpdateInterval: cfg.GeoUpdateInterval,
		GeodataMode:       cfg.GeodataMode,
		GeodataLoader:     cfg.GeodataLoader,
		GeositeMatcher:    cfg.GeositeMatcher,
		TCPConcurrent:     cfg.TCPConcurrent,
		FindProcessMode:   cfg.FindProcessMode,
		GlobalUA:          cfg.GlobalUA,
		ETagSupport:       cfg.ETagSupport,
		KeepAliveIdle:     cfg.KeepAliveIdle,
		KeepAliveInterval: cfg.KeepAliveInterval,
		DisableKeepAlive:  cfg.DisableKeepAlive,
	}, nil
}

func parseController(cfg *RawConfig, issues *issueCollector) (*Controller, error) {
	if path := cfg.ExternalUI; path != "" && !C.Path.IsSafePath(path) {
		if err := issues.fail("external-ui", "", "", C.Path.ErrNotSafePath(path)); err != nil {
			return nil, err
		}
	}
	if uiName := cfg.ExternalUIName; uiName != "" && !filepath.IsLocal(uiName) {
		err := fmt.Errorf("external UI name is not local: %s", uiName)
		if err := issues.fail("external-ui-name", "", "", err); err != nil {
			return nil, err
		}
	}
	return &Controller{
		ExternalController:            cfg.ExternalController,
		ExternalUI:                    cfg.ExternalUI,
		ExternalUIURL:                 cfg.ExternalUIURL,
		ExternalUIName:                cfg.ExternalUIName,
		Secret:                        cfg.Secret,
		ExternalControllerRoutingMark: cfg.ExternalControllerRoutingMark,
		ExternalControllerPipe:        cfg.ExternalControllerPipe,
		ExternalControllerUnix:        cfg.ExternalControllerUnix,
		ExternalControllerTLS:         cfg.ExternalControllerTLS,
		ExternalDohServer:             cfg.ExternalDohServer,
		Cors: Cors{
			AllowOrigins:        cfg.ExternalControllerCors.AllowOrigins,
			AllowPrivateNetwork: cfg.ExternalControllerCors.AllowPrivateNetwork,
		},
	}, nil
}

func parseExperimental(cfg *RawConfig) (*Experimental, error) {
	if cfg.Experimental.IdleMemoryScavengeIdle < 0 {
		return nil, fmt.Errorf("experimental.idle-memory-scavenge-idle cannot be negative")
	}
	return &Experimental{
		QUICGoDisableGSO:       cfg.Experimental.QUICGoDisableGSO,
		QUICGoDisableECN:       cfg.Experimental.QUICGoDisableECN,
		IP4PEnable:             cfg.Experimental.IP4PEnable,
		IdleMemoryScavenge:     cfg.Experimental.IdleMemoryScavenge,
		IdleMemoryScavengeIdle: cfg.Experimental.IdleMemoryScavengeIdle,
	}, nil
}

func parseNTP(cfg *RawConfig) (*NTP, error) {
	return &NTP{
		Enable:        cfg.NTP.Enable,
		Server:        cfg.NTP.Server,
		Port:          cfg.NTP.Port,
		Interval:      cfg.NTP.Interval,
		DialerProxy:   cfg.NTP.DialerProxy,
		WriteToSystem: cfg.NTP.WriteToSystem,
	}, nil
}

func parseProfile(cfg *RawConfig) (*Profile, error) {
	return &Profile{
		StoreSelected: cfg.Profile.StoreSelected,
		StoreFakeIP:   cfg.Profile.StoreFakeIP,
	}, nil
}

func parseTLS(cfg *RawConfig) (*TLS, error) {
	customTrustCert := cfg.TLS.CustomTrustCert
	if customTrustCert == nil {
		customTrustCert = cfg.TLS.CustomCertificates
	}
	return &TLS{
		Certificate:     cfg.TLS.Certificate,
		PrivateKey:      cfg.TLS.PrivateKey,
		ClientAuthType:  cfg.TLS.ClientAuthType,
		ClientAuthCert:  cfg.TLS.ClientAuthCert,
		EchKey:          cfg.TLS.EchKey,
		CustomTrustCert: customTrustCert,
	}, nil
}

func parseProxies(cfg *RawConfig, issues *issueCollector) (proxies map[string]C.Proxy, providersMap map[string]P.ProxyProvider, err error) {
	proxies = make(map[string]C.Proxy)
	providersMap = make(map[string]P.ProxyProvider)

	var (
		proxyList  []string
		AllProxies []string
		hasGlobal  bool
	)

	proxies["DIRECT"] = adapter.NewProxy(outbound.NewDirect())
	proxies["REJECT"] = adapter.NewProxy(outbound.NewReject())
	proxies["REJECT-DROP"] = adapter.NewProxy(outbound.NewRejectDrop())
	proxies["COMPATIBLE"] = adapter.NewProxy(outbound.NewCompatible())
	proxies["PASS"] = adapter.NewProxy(outbound.NewPass())
	proxies["PASS-RULE"] = adapter.NewProxy(outbound.NewPassRule())
	proxyList = append(proxyList, "DIRECT", "REJECT")

	// parse proxy
	proxyPaths := make(map[string]string, len(cfg.Proxy))
	for idx, mapping := range cfg.Proxy {
		path, name := elementPath("proxies", idx), itemName(mapping)
		proxy, err := adapter.ParseProxy(
			mapping,
			adapter.WithTunnelForAPI(T.Tunnel),
			adapter.WithUnusedKeyReporter(unknownKeyReporter(issues, path, name)),
		)
		if err == nil {
			if proxy.Name() == "GLOBAL" {
				err = fmt.Errorf("proxy %s is the reserved name", proxy.Name())
			} else if _, exist := proxies[proxy.Name()]; exist {
				err = errors.New("duplicate name")
			}
		}
		if err != nil {
			if err := issues.fail(path, name, "", err); err != nil {
				return nil, nil, itemError("proxy", idx, name, err)
			}
			issues.markFailed(kindProxy, name)
			continue
		}
		proxies[proxy.Name()] = proxy
		proxyPaths[proxy.Name()] = path
		proxyList = append(proxyList, proxy.Name())
		AllProxies = append(AllProxies, proxy.Name())
	}

	// keep the original order of ProxyGroups in config file
	groups := make([]proxyGroupItem, 0, len(cfg.ProxyGroup))
	groupNames := make(map[string]struct{}, len(cfg.ProxyGroup))
	groupDecoder := structure.NewDecoder(structure.Option{TagName: "group", WeaklyTypedInput: true})
	for idx, mapping := range cfg.ProxyGroup {
		group := proxyGroupItem{index: idx, config: mapping}
		groupName, _ := mapping["name"].(string)
		var err error
		if groupName == "" {
			err = errors.New("missing name")
		} else if _, exist := groupNames[groupName]; exist {
			err = errors.New("duplicate name")
		} else {
			groupNames[groupName] = struct{}{}
			err = groupDecoder.Decode(mapping, &group.option)
		}
		if err != nil {
			if err := issues.fail(elementPath("proxy-groups", idx), groupName, "", err); err != nil {
				return nil, nil, itemError("proxy group", idx, groupName, err)
			}
			issues.markFailed(kindProxy, groupName)
			continue
		}
		if groupName == "GLOBAL" {
			hasGlobal = true
		}
		groups = append(groups, group)
		proxyList = append(proxyList, groupName)
	}

	// check if any loop exists and sort the ProxyGroups
	sortedGroups, err := proxyGroupsDagSort(groups)
	if err != nil {
		if err := issues.fail("proxy-groups", "", "", err); err != nil {
			return nil, nil, err
		}
		// Without an order none of the groups can be created.
		for _, group := range groups {
			issues.markFailed(kindProxy, group.option.Name)
		}
	}

	var AllProviders []string
	// parse and initial providers
	for _, name := range sortedKeys(cfg.ProxyProvider) {
		path := joinPath("proxy-providers", name)
		if name == provider.ReservedName {
			err := fmt.Errorf("can not defined a provider called `%s`", provider.ReservedName)
			if err := issues.fail(path, "", "", err); err != nil {
				return nil, nil, err
			}
			issues.markFailed(kindProxyProvider, name)
			continue
		}

		pd, err := provider.ParseProxyProvider(
			name, cfg.ProxyProvider[name], T.Tunnel,
			provider.WithUnusedKeyReporter(unknownKeyReporter(issues, path, "")),
		)
		if err != nil {
			if err := issues.fail(path, "", "", err); err != nil {
				return nil, nil, fmt.Errorf("parse proxy provider %s error: %w", name, err)
			}
			issues.markFailed(kindProxyProvider, name)
			continue
		}

		providersMap[name] = pd
		AllProviders = append(AllProviders, name)
	}

	slices.Sort(AllProxies)

	// parse proxy group
	groupContext := &proxyGroupContext{
		proxies:         proxies,
		providers:       providersMap,
		groupNames:      groupNames,
		providersFailed: len(AllProviders) == 0 && len(cfg.ProxyProvider) != 0,
	}
	for _, item := range sortedGroups {
		path, groupName := elementPath("proxy-groups", item.index), item.option.Name
		mapping, err := groupContext.checkReferences(item, path, issues)
		if err != nil {
			return nil, nil, itemError("proxy group", item.index, groupName, err)
		}

		group, err := outboundgroup.ParseProxyGroup(
			mapping, proxies, providersMap, AllProxies, AllProviders,
			outboundgroup.WithUnusedKeyReporter(unknownKeyReporter(issues, path, groupName)),
		)
		if err == nil {
			if _, exist := proxies[groupName]; exist {
				err = errors.New("duplicate name")
			}
		}
		if err != nil {
			if err := issues.fail(path, groupName, "", err); err != nil {
				return nil, nil, itemError("proxy group", item.index, groupName, err)
			}
			issues.markFailed(kindProxy, groupName)
			continue
		}

		proxies[groupName] = adapter.NewProxy(group)
	}

	var ps []C.Proxy
	for _, v := range proxyList {
		proxy, ok := proxies[v]
		if !ok { // a group that could not be parsed
			continue
		}
		if proxy.Type() == C.Pass || proxy.Type() == C.PassRule {
			continue
		}
		ps = append(ps, proxy)
	}
	hc := provider.NewHealthCheck(ps, "", 5000, 0, true, nil)
	pd, _ := provider.NewCompatibleProvider(provider.ReservedName, ps, hc)
	providersMap[provider.ReservedName] = pd

	if !hasGlobal {
		global, err := outboundgroup.NewSelector(
			outboundgroup.GroupCommonOption{
				Name: "GLOBAL",
			},
			outboundgroup.SelectorOption{},
			proxies["COMPATIBLE"],
			[]P.ProxyProvider{pd},
		)
		if err != nil {
			return nil, nil, fmt.Errorf("new GLOBAL proxy group error: %w", err)
		}
		proxies["GLOBAL"] = adapter.NewProxy(global)
	}

	// validate dialer-proxy references
	if err := validateDialerProxies(proxies, proxyPaths, issues); err != nil {
		return nil, nil, err
	}

	return proxies, providersMap, nil
}

func parseListeners(cfg *RawConfig, issues *issueCollector) (map[string]C.InboundListener, error) {
	listeners := make(map[string]C.InboundListener)
	for index, mapping := range cfg.Listeners {
		path, name := elementPath("listeners", index), itemName(mapping)
		inboundListener, err := listener.ParseListener(mapping, listener.WithUnusedKeyReporter(unknownKeyReporter(issues, path, name)))
		if err == nil {
			if _, exist := listeners[inboundListener.Name()]; exist {
				err = errors.New("duplicate name")
			}
		}
		if err != nil {
			if err := issues.fail(path, name, "", err); err != nil {
				return nil, itemError("listener", index, name, err)
			}
			issues.markFailed(kindListener, name)
			continue
		}

		listeners[inboundListener.Name()] = inboundListener
	}
	return listeners, nil
}

func parseAster(raw *RawAster, listeners map[string]C.InboundListener, issues *issueCollector) (*Aster, error) {
	if raw == nil {
		return nil, nil
	}
	if len(raw.Secret) < 32 || strings.TrimSpace(raw.Secret) != raw.Secret {
		err := errors.New("aster secret must contain at least 32 bytes and cannot have leading or trailing whitespace")
		if err := issues.fail("aster.secret", "", "", err); err != nil {
			return nil, err
		}
	}

	publicBaseURL, err := parseAsterPublicBaseURL(raw.PublicBaseURL)
	if err != nil {
		if err := issues.fail("aster.public-base-url", "", "", err); err != nil {
			return nil, err
		}
	}

	managedListeners := make([]string, 0, len(raw.ManagedListeners))
	seen := make(map[string]struct{}, len(raw.ManagedListeners))
	for idx, name := range raw.ManagedListeners {
		inboundListener, exists := listeners[name]
		_, managed := inboundListener.(C.ManagedUserListener)
		_, duplicated := seen[name]

		var err error
		switch {
		case name == "":
			err = errors.New("aster managed listener name cannot be empty")
		case duplicated:
			err = fmt.Errorf("aster managed listener %q is duplicated", name)
		case !exists:
			err = &notFoundError{
				kindListener, name, fmt.Sprintf("aster managed listener %q does not exist", name),
				func() []string { return sortedKeys(listeners) },
			}
		case !managed:
			err = fmt.Errorf("aster managed listener %q does not support managed users", name)
		}
		if err != nil {
			if err := issues.failItem(elementPath("aster.managed-listeners", idx), "", err); err != nil {
				return nil, err
			}
			continue
		}
		seen[name] = struct{}{}
		managedListeners = append(managedListeners, name)
	}

	storePath := raw.Store
	if storePath == "" {
		storePath = "aster-state.json"
	}
	storePath = C.Path.Resolve(storePath)
	if !C.Path.IsSafePath(storePath) {
		if err := issues.fail("aster.store", "", "", C.Path.ErrNotSafePath(storePath)); err != nil {
			return nil, err
		}
	}

	return &Aster{
		Secret:           raw.Secret,
		PublicBaseURL:    publicBaseURL,
		StorePath:        storePath,
		ManagedListeners: managedListeners,
	}, nil
}

func parseAsterPublicBaseURL(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if strings.TrimSpace(raw) != raw {
		return "", errors.New("aster public-base-url cannot have leading or trailing whitespace")
	}
	parsedURL, err := url.Parse(raw)
	if err != nil || !parsedURL.IsAbs() || parsedURL.Scheme != "https" || parsedURL.Host == "" || parsedURL.Opaque != "" {
		return "", errors.New("aster public-base-url must be an absolute HTTPS URL")
	}
	if parsedURL.User != nil || parsedURL.RawQuery != "" || parsedURL.ForceQuery || parsedURL.Fragment != "" {
		return "", errors.New("aster public-base-url cannot contain user information, a query, or a fragment")
	}
	return strings.TrimRight(parsedURL.String(), "/"), nil
}

func parseRuleProviders(cfg *RawConfig, pc *parseContext, issues *issueCollector) (map[string]P.RuleProvider, error) {
	RP.SetTunnel(T.Tunnel)
	ruleProviders := map[string]P.RuleProvider{}
	parse := pc.ruleParser()
	parseKey := pc.settings.Key()
	// parse rule provider
	for _, name := range sortedKeys(cfg.RuleProvider) {
		path := joinPath("rule-providers", name)
		rp, err := RP.ParseRuleProviderWithParseKey(
			name, cfg.RuleProvider[name], parse, parseKey, RB.MakeBundleFile,
			RP.WithUnusedKeyReporter(unknownKeyReporter(issues, path, "")),
		)
		if err != nil {
			if err := issues.fail(path, "", "", err); err != nil {
				return nil, fmt.Errorf("rule provider %s: %w", name, err)
			}
			issues.markFailed(kindRuleProvider, name)
			continue
		}

		ruleProviders[name] = rp
	}
	return ruleProviders, nil
}

// missingRuleSet is the error for a rule set that no rule provider has.
func missingRuleSet(name string, ruleProviders map[string]P.RuleProvider) error {
	return &notFoundError{
		kindRuleProvider, name, fmt.Sprintf("rule set [%s] not found", name),
		func() []string { return sortedKeys(ruleProviders) },
	}
}

// ruleParser parses the rules and sub-rules of a configuration.
type ruleParser struct {
	proxies       map[string]C.Proxy
	ruleProviders map[string]P.RuleProvider
	// subRuleLines are the sub-rules as they are written, by name.
	subRuleLines map[string][]string
	// subRules is the map that every SUB-RULE rule keeps and looks its target up
	// in once traffic arrives. Parsing and binding the rules never read it, so
	// it is filled in one go after the last rule is parsed.
	subRules map[string][]C.Rule
	pc       *parseContext
	issues   *issueCollector
}

// parseSubRules returns the sub-rules by name. The caller has to add them to
// p.subRules, the map the parsed SUB-RULE rules refer to, before the rules are
// used.
func (p *ruleParser) parseSubRules() (map[string][]C.Rule, error) {
	subRules := make(map[string][]C.Rule, len(p.subRuleLines))
	complete := true
	names := sortedKeys(p.subRuleLines)
	for _, name := range names {
		if name == "" {
			if err := p.issues.fail("sub-rules", "", "", errors.New("sub-rule name is empty")); err != nil {
				return nil, err
			}
			continue
		}
		rules, err := p.parseRules(p.subRuleLines[name], joinPath("sub-rules", name))
		if err != nil {
			return nil, err
		}
		subRules[name] = rules
		complete = complete && len(rules) == len(p.subRuleLines[name])
	}
	if !complete {
		// The errors below count rules, which is only right when none is left out.
		return subRules, nil
	}

	for _, name := range names {
		if err := verifySubRuleCircularReferences(name, subRules, []string{}); err != nil {
			if err := p.issues.fail(joinPath("sub-rules", name), "", "", err); err != nil {
				return nil, err
			}
			// Every sub-rule that leads to the same loop would be reported as well.
			break
		}
	}
	return subRules, nil
}

func verifySubRuleCircularReferences(n string, subRules map[string][]C.Rule, arr []string) error {
	isInArray := func(v string, array []string) bool {
		for _, c := range array {
			if v == c {
				return true
			}
		}
		return false
	}

	arr = append(arr, n)
	for i, rule := range subRules[n] {
		if rule.RuleType() == C.SubRules {
			if _, ok := subRules[rule.Adapter()]; !ok {
				return fmt.Errorf("sub-rule[%d:%s] error: [%s] not found", i, n, rule.Adapter())
			}
			if isInArray(rule.Adapter(), arr) {
				arr = append(arr, rule.Adapter())
				return fmt.Errorf("sub-rule error: circular references [%s]", strings.Join(arr, "->"))
			}

			if err := verifySubRuleCircularReferences(rule.Adapter(), subRules, arr); err != nil {
				return err
			}
		}
	}
	return nil
}

// parseRules parses the rules at path.
func (p *ruleParser) parseRules(lines []string, path string) ([]C.Rule, error) {
	var rules []C.Rule

	// parse rules
	for idx, line := range lines {
		rule, err := p.parseRule(line)
		if err != nil {
			if err := p.issues.failRule(elementPath(path, idx), line, err); err != nil {
				return nil, err
			}
			continue
		}

		rules = append(rules, rule)
	}

	return rules, nil
}

func (p *ruleParser) parseRule(line string) (C.Rule, error) {
	tp, payload, target, params := RC.ParseRulePayload(line, true)
	if target == "" {
		return nil, errors.New("format invalid")
	}

	if _, ok := p.proxies[target]; !ok {
		if tp != "SUB-RULE" {
			return nil, &notFoundError{
				kindProxy, target, fmt.Sprintf("proxy [%s] not found", target),
				func() []string { return sortedKeys(p.proxies) },
			}
		} else if _, ok = p.subRuleLines[target]; !ok {
			return nil, &notFoundError{
				kindSubRule, target, fmt.Sprintf("sub-rule [%s] not found", target),
				func() []string { return sortedKeys(p.subRuleLines) },
			}
		}
	}

	parsed, err := p.pc.parseRule(tp, payload, target, params, p.subRules)
	if err != nil {
		return nil, err
	}

	for _, name := range parsed.ProviderNames() {
		if _, ok := p.ruleProviders[name]; !ok {
			return nil, missingRuleSet(name, p.ruleProviders)
		}
	}
	if binder, ok := parsed.(interface {
		BindRuleProviders(map[string]P.RuleProvider)
	}); ok {
		binder.BindRuleProviders(p.ruleProviders)
	}

	return parsed, nil
}

func parseHosts(cfg *RawConfig, issues *issueCollector) (*trie.DomainTrie[resolver.HostValue], error) {
	tree := trie.New[resolver.HostValue]()

	// add default hosts
	hostValue, _ := resolver.NewHostValueByIPs(
		[]netip.Addr{netip.AddrFrom4([4]byte{127, 0, 0, 1})})
	if err := tree.Insert("localhost", hostValue); err != nil {
		log.Errorln("insert localhost to host error: %s", err.Error())
	}

	for _, domain := range sortedKeys(cfg.Hosts) {
		path := joinPath("hosts", domain)
		value, err := parseHostValue(cfg.Hosts[domain])
		if err == nil && value.IsDomain && isHostCycle(tree, domain, value.Domain) {
			err = errors.New("there is a cycle in domain name mapping")
		}
		if err != nil {
			if err := issues.failAt(path, err); err != nil {
				return nil, err
			}
			continue
		}
		if err := tree.Insert(domain, value); err != nil {
			issues.warn(path, "", "", fmt.Sprintf("%s, the entry is ignored", err))
		}
	}
	tree.Optimize()

	return tree, nil
}

func parseHostValue(raw any) (resolver.HostValue, error) {
	hosts, err := utils.ToStringSlice(raw)
	if err != nil {
		return resolver.HostValue{}, err
	}
	if len(hosts) == 1 && hosts[0] == "lan" {
		if addrs, err := net.InterfaceAddrs(); err != nil {
			log.Errorln("insert lan to host error: %s", err)
		} else {
			hosts = make([]string, 0, len(addrs))
			for _, addr := range addrs {
				if ipnet, ok := addr.(*net.IPNet); ok && !ipnet.IP.IsLoopback() && !ipnet.IP.IsLinkLocalUnicast() {
					hosts = append(hosts, ipnet.IP.String())
				}
			}
		}
	}
	value, err := resolver.NewHostValue(hosts)
	if err != nil {
		return resolver.HostValue{}, fmt.Errorf("%v is not a valid value", raw)
	}
	return value, nil
}

// isHostCycle reports whether the entries in tree map target back to domain. Like
// the lookup in tree, it ignores the case of the names.
func isHostCycle(tree *trie.DomainTrie[resolver.HostValue], domain, target string) bool {
	visited := make(map[string]struct{})
	for {
		key := strings.ToLower(target)
		if _, ok := visited[key]; ok {
			return false // a cycle that domain is not a part of
		}
		visited[key] = struct{}{}

		node := tree.Search(target)
		if node == nil || !node.Data().IsDomain {
			return false
		}
		target = node.Data().Domain
		if strings.EqualFold(target, domain) {
			return true
		}
	}
}

func hostWithDefaultPort(host string, defPort string) (string, error) {
	hostname, port, err := net.SplitHostPort(host)
	if err != nil {
		if !strings.Contains(err.Error(), "missing port in address") {
			return "", err
		}
		host = host + ":" + defPort
		if hostname, port, err = net.SplitHostPort(host); err != nil {
			return "", err
		}
	}

	return net.JoinHostPort(hostname, port), nil
}

// parseNameServers parses the list of nameservers at path.
func parseNameServers(servers []string, respectRules bool, preferH3 bool, path string, issues *issueCollector) ([]dns.NameServer, error) {
	var nameservers []dns.NameServer

	for idx, server := range servers {
		nameserver, err := parseNameServer(server, respectRules, preferH3)
		if err != nil {
			if err := issues.failAt(elementPath(path, idx), err); err != nil {
				return nil, err
			}
			continue
		}
		if slices.ContainsFunc(nameservers, nameserver.Equal) {
			continue // skip duplicates nameserver
		}

		nameservers = append(nameservers, nameserver)
	}
	return nameservers, nil
}

func parseNameServer(raw string, respectRules bool, preferH3 bool) (dns.NameServer, error) {
	server := parsePureDNSServer(raw)
	u, err := url.Parse(server)
	if err != nil {
		if strings.Contains(raw, "://") { // may contain credentials
			err = mihomoHttp.RedactURLError(err)
		}
		return dns.NameServer{}, err
	}

	var proxyName string
	params := map[string]string{}
	for _, s := range strings.Split(u.Fragment, "&") {
		arr := strings.SplitN(s, "=", 2)
		switch len(arr) {
		case 1:
			proxyName = arr[0]
		case 2:
			params[arr[0]] = arr[1]
		}
	}

	var addr, dnsNetType string
	switch u.Scheme {
	case "udp":
		addr, err = hostWithDefaultPort(u.Host, "53")
		dnsNetType = "" // UDP
	case "tcp":
		addr, err = hostWithDefaultPort(u.Host, "53")
		dnsNetType = "tcp" // TCP
	case "tls":
		addr, err = hostWithDefaultPort(u.Host, "853")
		dnsNetType = "tls" // DNS over TLS
	case "http", "https":
		addr, err = hostWithDefaultPort(u.Host, "443")
		dnsNetType = "https" // DNS over HTTPS
		if u.Scheme == "http" {
			addr, err = hostWithDefaultPort(u.Host, "80")
		}
		if err == nil {
			clearURL := url.URL{Scheme: u.Scheme, Host: addr, Path: u.Path, User: u.User}
			addr = clearURL.String()
		}
	case "quic":
		addr, err = hostWithDefaultPort(u.Host, "853")
		dnsNetType = "quic" // DNS over QUIC
	case "system":
		dnsNetType = "system" // System DNS
	case "ts", "tailscale":
		addr = u.Host
		dnsNetType = "tailscale" // Tailscale DNS via proxy name
		if addr == "" {
			err = errors.New("missing Tailscale proxy name")
		}
	case "dhcp":
		addr = server[len("dhcp://"):] // some special notation cannot be parsed by url
		dnsNetType = "dhcp"            // UDP from DHCP
		if addr == "system" {          // Compatible with old writing "dhcp://system"
			dnsNetType = "system"
			addr = ""
		}
	case "rcode":
		dnsNetType = "rcode"
		addr = u.Host
		switch addr {
		case "success",
			"format_error",
			"server_failure",
			"name_error",
			"not_implemented",
			"refused":
		default:
			err = fmt.Errorf("unsupported RCode type: %s", addr)
		}
	default:
		err = fmt.Errorf("unsupported scheme: %s", u.Scheme)
	}
	if err != nil {
		return dns.NameServer{}, err
	}

	if respectRules && len(proxyName) == 0 {
		proxyName = dns.RespectRules
	}

	return dns.NameServer{
		Net:       dnsNetType,
		Addr:      addr,
		ProxyName: proxyName,
		Params:    params,
		PreferH3:  preferH3,
	}, nil
}

func init() {
	dns.ParseNameServer = func(servers []string) ([]dns.NameServer, error) { // using by wireguard
		return parseNameServers(servers, false, false, "dns", &issueCollector{})
	}
}

func parsePureDNSServer(server string) string {
	addPre := func(server string) string {
		return "udp://" + server
	}

	if server == "system" {
		return "system://"
	}

	if ip, err := netip.ParseAddr(server); err != nil {
		if strings.Contains(server, "://") {
			return server
		}
		return addPre(server)
	} else {
		if ip.Is4() {
			return addPre(server)
		} else {
			return addPre("[" + server + "]")
		}
	}
}

// parseNameServerPolicy parses the policy at path.
func parseNameServerPolicy(nsPolicy *orderedmap.OrderedMap[string, any], ruleProviders map[string]P.RuleProvider, respectRules bool, preferH3 bool, path string, pc *parseContext, issues *issueCollector) ([]dns.Policy, error) {
	var policy []dns.Policy

	for pair := nsPolicy.Oldest(); pair != nil; pair = pair.Next() {
		keyPath := joinPath(path, pair.Key)
		servers, err := utils.ToStringSlice(pair.Value)
		if err != nil {
			if err := issues.failAt(keyPath, err); err != nil {
				return nil, err
			}
			continue
		}
		nameservers, err := parseNameServers(servers, respectRules, preferH3, keyPath, issues)
		if err != nil {
			return nil, err
		}
		for _, domain := range splitPolicyKey(pair.Key) {
			entry, err := parsePolicyDomain(domain, path, ruleProviders, pc)
			if err != nil {
				if err := issues.failAt(keyPath, err); err != nil {
					return nil, err
				}
				continue
			}
			entry.NameServers = nameservers
			policy = append(policy, entry)
		}
	}

	return policy, nil
}

// splitPolicyKey returns what a key of a nameserver policy applies to. The
// prefix of a list counts for all of it, so "geosite:cn,private" becomes
// "geosite:cn" and "geosite:private".
func splitPolicyKey(key string) []string {
	for _, prefix := range []string{"geosite:", "rule-set:"} {
		names, ok := matcherNames(key, prefix)
		if !ok {
			continue
		}
		if !strings.Contains(key, ",") {
			return []string{prefix + key[len(prefix):]}
		}
		domains := make([]string, 0, len(names))
		for _, name := range names {
			domains = append(domains, prefix+name)
		}
		return domains
	}
	return strings.Split(key, ",")
}

// parsePolicyDomain returns the policy for an element of splitPolicyKey, without
// its nameservers.
func parsePolicyDomain(domain string, adapterName string, ruleProviders map[string]P.RuleProvider, pc *parseContext) (dns.Policy, error) {
	if name, ok := strings.CutPrefix(domain, "rule-set:"); ok {
		matcher, err := parseDomainRuleSet(name, adapterName, ruleProviders)
		if err != nil {
			return dns.Policy{}, err
		}
		pc.addExternalRuleProvider(name)
		return dns.Policy{Matcher: matcher}, nil
	}
	if country, ok := strings.CutPrefix(domain, "geosite:"); ok {
		matcher, err := RC.NewGEOSITEWithSettings(pc.settings, country, adapterName)
		if err != nil {
			return dns.Policy{}, err
		}
		return dns.Policy{Matcher: matcher}, nil
	}
	if err := trie.ValidateDomain(domain); err != nil {
		return dns.Policy{}, err
	}
	return dns.Policy{Domain: domain}, nil
}

// parseDNS returns an incomplete configuration instead of nil when issues keeps
// going, because the TUN and iptables checks need one.
func parseDNS(rawCfg *RawConfig, ruleProviders map[string]P.RuleProvider, pc *parseContext, issues *issueCollector) (*DNS, error) {
	cfg := rawCfg.DNS
	if cfg.Enable && len(cfg.NameServer) == 0 {
		err := errors.New("if DNS configuration is turned on, NameServer cannot be empty")
		if err := issues.fail("dns.nameserver", "", "", err); err != nil {
			return nil, err
		}
	}

	if cfg.RespectRules && len(cfg.ProxyServerNameserver) == 0 {
		err := errors.New("if “respect-rules” is turned on, “proxy-server-nameserver” cannot be empty")
		if err := issues.fail("dns.respect-rules", "", "", err); err != nil {
			return nil, err
		}
	}
	if cfg.CacheMaxSize < 0 {
		err := errors.New("DNS cache-max-size cannot be negative")
		if err := issues.fail("dns.cache-max-size", "", "", err); err != nil {
			return nil, err
		}
	}

	dnsCfg := &DNS{
		Enable:            cfg.Enable,
		Listen:            cfg.Listen,
		ListenRoutingMark: cfg.ListenRoutingMark,
		PreferH3:          cfg.PreferH3,
		IPv6Timeout:       cfg.IPv6Timeout,
		IPv6:              cfg.IPv6,
		UseHosts:          cfg.UseHosts,
		UseSystemHosts:    cfg.UseSystemHosts,
		EnhancedMode:      cfg.EnhancedMode,
		CacheAlgorithm:    cfg.CacheAlgorithm,
		CacheMaxSize:      cfg.CacheMaxSize,
	}
	var err error
	if dnsCfg.NameServer, err = parseNameServers(cfg.NameServer, cfg.RespectRules, cfg.PreferH3, "dns.nameserver", issues); err != nil {
		return nil, err
	}

	if dnsCfg.Fallback, err = parseNameServers(cfg.Fallback, cfg.RespectRules, cfg.PreferH3, "dns.fallback", issues); err != nil {
		return nil, err
	}

	if dnsCfg.NameServerPolicy, err = parseNameServerPolicy(cfg.NameServerPolicy, ruleProviders, cfg.RespectRules, cfg.PreferH3, "dns.nameserver-policy", pc, issues); err != nil {
		return nil, err
	}

	if dnsCfg.ProxyServerNameserver, err = parseNameServers(cfg.ProxyServerNameserver, false, cfg.PreferH3, "dns.proxy-server-nameserver", issues); err != nil {
		return nil, err
	}

	if dnsCfg.ProxyServerPolicy, err = parseNameServerPolicy(cfg.ProxyServerNameserverPolicy, ruleProviders, false, cfg.PreferH3, "dns.proxy-server-nameserver-policy", pc, issues); err != nil {
		return nil, err
	}
	if len(dnsCfg.ProxyServerPolicy) != 0 && len(cfg.ProxyServerNameserver) == 0 {
		err := errors.New("disallow empty `proxy-server-nameserver` when `proxy-server-nameserver-policy` is set")
		if err := issues.fail("dns.proxy-server-nameserver-policy", "", "", err); err != nil {
			return nil, err
		}
	}

	if dnsCfg.DirectNameServer, err = parseNameServers(cfg.DirectNameServer, false, cfg.PreferH3, "dns.direct-nameserver", issues); err != nil {
		return nil, err
	}
	dnsCfg.DirectFollowPolicy = cfg.DirectNameServerFollowPolicy

	if len(cfg.DefaultNameserver) == 0 {
		err := errors.New("default nameserver should have at least one nameserver")
		if err := issues.fail("dns.default-nameserver", "", "", err); err != nil {
			return nil, err
		}
	}
	if dnsCfg.DefaultNameserver, err = parseNameServers(cfg.DefaultNameserver, false, cfg.PreferH3, "dns.default-nameserver", issues); err != nil {
		return nil, err
	}
	// check default nameserver is pure ip addr
	for idx, server := range cfg.DefaultNameserver {
		ns, err := parseNameServer(server, false, cfg.PreferH3)
		if err != nil || isPureIPNameServer(ns) { // the error is already handled above
			continue
		}
		err = errors.New("default nameserver should be pure IP")
		if err := issues.failAt(elementPath("dns.default-nameserver", idx), err); err != nil {
			return nil, err
		}
	}

	if cfg.FakeIPRange != "" {
		fakeIPRange, err := netip.ParsePrefix(cfg.FakeIPRange)
		if err == nil && !fakeIPRange.Addr().Is4() {
			err = errors.New("must be a IPv4 prefix")
		}
		if err == nil {
			dnsCfg.FakeIPRange = fakeIPRange
		} else if err := issues.failAt("dns.fake-ip-range", err); err != nil {
			return nil, err
		}
	}

	if cfg.FakeIPRange6 != "" {
		fakeIPRange6, err := netip.ParsePrefix(cfg.FakeIPRange6)
		if err == nil && !fakeIPRange6.Addr().Is6() {
			err = errors.New("must be a IPv6 prefix")
		}
		if err == nil {
			dnsCfg.FakeIPRange6 = fakeIPRange6
		} else if err := issues.failAt("dns.fake-ip-range6", err); err != nil {
			return nil, err
		}
	}

	if cfg.EnhancedMode == C.DNSFakeIP {
		skipper := &fakeip.Skipper{Mode: cfg.FakeIPFilterMode}

		if cfg.FakeIPFilterMode == C.FilterRule {
			rules, err := parseFakeIPRules(cfg.FakeIPFilter, ruleProviders, pc, issues)
			if err != nil {
				return nil, err
			}
			skipper.Rules = rules
		} else {
			// The fallback servers need their real addresses.
			domains := &trie.DomainSetBuilder{}
			for _, fb := range dnsCfg.Fallback {
				if fb.Addr == "" || net.ParseIP(fb.Addr) != nil {
					continue
				}
				if err := domains.Insert(fb.Addr); err != nil {
					reason := err.Error()
					if strings.Contains(fb.Addr, "://") { // may contain credentials
						reason = fmt.Sprintf("%s %q", trie.ErrInvalidDomain, mihomoHttp.RedactURL(fb.Addr))
					}
					issues.warn("dns.fallback", "", "", reason+", the server is not excluded from fake-ip")
				}
			}

			host, err := parseDomain(cfg.FakeIPFilter, domains, "dns.fake-ip-filter", ruleProviders, pc, issues)
			if err != nil {
				return nil, err
			}
			skipper.Host = host
		}

		dnsCfg.FakeIPSkipper = skipper
		dnsCfg.FakeIPTTL = cfg.FakeIPTTL
		dnsCfg.FakeIPDisableMapping = cfg.FakeIPDisableMapping

		if dnsCfg.FakeIPRange.IsValid() {
			pool, err := fakeip.New(fakeip.Options{
				IPNet:       dnsCfg.FakeIPRange,
				Size:        1000,
				Persistence: rawCfg.Profile.StoreFakeIP,
			})
			if err == nil {
				dnsCfg.FakeIPPool = pool
			} else if err := issues.failAt("dns.fake-ip-range", err); err != nil {
				return nil, err
			}
		}

		if dnsCfg.FakeIPRange6.IsValid() {
			pool6, err := fakeip.New(fakeip.Options{
				IPNet:       dnsCfg.FakeIPRange6,
				Size:        1000,
				Persistence: rawCfg.Profile.StoreFakeIP,
			})
			if err == nil {
				dnsCfg.FakeIPPool6 = pool6
			} else if err := issues.failAt("dns.fake-ip-range6", err); err != nil {
				return nil, err
			}
		}

		if cfg.FakeIPRange == "" && cfg.FakeIPRange6 == "" {
			err := errors.New("disallow `fake-ip-range` and `fake-ip-range6` both empty with fake-ip mode")
			if err := issues.fail("dns.fake-ip-range", "", "", err); err != nil {
				return nil, err
			}
		}
	}

	if len(cfg.Fallback) != 0 {
		if cfg.FallbackFilter.GeoIP {
			matcher, err := RC.NewGEOIPWithSettings(pc.settings, cfg.FallbackFilter.GeoIPCode, "dns.fallback-filter.geoip", false, true)
			if err == nil {
				dnsCfg.FallbackIPFilter = append(dnsCfg.FallbackIPFilter, matcher.DnsFallbackFilter())
			} else if err := issues.failAt("dns.fallback-filter.geoip", err); err != nil {
				return nil, err
			}
		}
		if len(cfg.FallbackFilter.IPCIDR) > 0 {
			cidrSet := cidr.NewIpCidrSet()
			for idx, ipcidr := range cfg.FallbackFilter.IPCIDR {
				if err := cidrSet.AddIpCidrForString(ipcidr); err != nil {
					if err := issues.failAt(elementPath("dns.fallback-filter.ipcidr", idx), err); err != nil {
						return nil, err
					}
				}
			}
			if !cidrSet.IsEmpty() {
				if err := cidrSet.Merge(); err != nil {
					return nil, err
				}
				matcher := cidrSet // dns.fallback-filter.ipcidr
				dnsCfg.FallbackIPFilter = append(dnsCfg.FallbackIPFilter, matcher)
			}
		}
		if len(cfg.FallbackFilter.Domain) > 0 {
			domains := &trie.DomainSetBuilder{}
			for idx, domain := range cfg.FallbackFilter.Domain {
				if err := domains.Insert(domain); err != nil {
					if err := issues.failAt(elementPath("dns.fallback-filter.domain", idx), err); err != nil {
						return nil, err
					}
				}
			}
			if !domains.IsEmpty() {
				matcher := domains.Build() // dns.fallback-filter.domain
				dnsCfg.FallbackDomainFilter = append(dnsCfg.FallbackDomainFilter, matcher)
			}
		}
		if len(cfg.FallbackFilter.GeoSite) > 0 {
			log.Warnln("replace fallback-filter.geosite with nameserver-policy, it will be removed in the future")
			for idx, geoSite := range cfg.FallbackFilter.GeoSite {
				matcher, err := RC.NewGEOSITEWithSettings(pc.settings, geoSite, "dns.fallback-filter.geosite")
				if err != nil {
					if err := issues.failAt(elementPath("dns.fallback-filter.geosite", idx), err); err != nil {
						return nil, err
					}
					continue
				}
				dnsCfg.FallbackDomainFilter = append(dnsCfg.FallbackDomainFilter, matcher)
			}
		}
		dnsCfg.FallbackLazyQuery = cfg.FallbackLazyQuery
	}

	return dnsCfg, nil
}

// isPureIPNameServer reports whether ns can be reached without resolving a
// domain name first.
func isPureIPNameServer(ns dns.NameServer) bool {
	if ns.Net == "system" {
		return true
	}
	if host, _, err := net.SplitHostPort(ns.Addr); err == nil && net.ParseIP(host) != nil {
		return true
	}
	u, err := url.Parse(ns.Addr)
	if err != nil || net.ParseIP(u.Host) != nil {
		return true
	}
	ip, _, err := net.SplitHostPort(u.Host)
	return err == nil && net.ParseIP(ip) != nil
}

func parseFakeIPRules(rawRules []string, ruleProviders map[string]P.RuleProvider, pc *parseContext, issues *issueCollector) ([]C.Rule, error) {
	var rules []C.Rule

	for idx, line := range rawRules {
		rule, err := parseFakeIPRule(line, ruleProviders, pc)
		if err != nil {
			if err := issues.failRule(elementPath("dns.fake-ip-filter", idx), line, err); err != nil {
				return nil, err
			}
			continue
		}

		rules = append(rules, rule)
	}

	return rules, nil
}

func parseFakeIPRule(line string, ruleProviders map[string]P.RuleProvider, pc *parseContext) (C.Rule, error) {
	tp, payload, action, params := RC.ParseRulePayload(line, true)

	action = strings.ToLower(action)
	if action != fakeip.UseFakeIP && action != fakeip.UseRealIP {
		return nil, fmt.Errorf("invalid action '%s', must be 'fake-ip' or 'real-ip'", action)
	}

	if tp == "RULE-SET" {
		rp, ok := ruleProviders[payload]
		if !ok {
			return nil, missingRuleSet(payload, ruleProviders)
		}
		switch rp.Behavior() {
		case P.IPCIDR:
			return nil, fmt.Errorf("rule-set behavior is %s, must be domain or classical", rp.Behavior())
		case P.Classical:
			log.Warnln("%s provider is %s, only matching domain rules in fake-ip-filter", rp.Name(), rp.Behavior())
		default:
		}
	}

	parsed, err := pc.parseRule(tp, payload, action, params, nil)
	if err != nil {
		return nil, err
	}

	if !isDomainRule(parsed.RuleType()) && parsed.RuleType() != C.MATCH {
		return nil, fmt.Errorf("rule type '%s' not supported, only domain-based rules allowed", tp)
	}

	for _, name := range parsed.ProviderNames() {
		if _, ok := ruleProviders[name]; !ok {
			return nil, missingRuleSet(name, ruleProviders)
		}
		pc.addExternalRuleProvider(name)
	}
	if binder, ok := parsed.(interface {
		BindRuleProviders(map[string]P.RuleProvider)
	}); ok {
		binder.BindRuleProviders(ruleProviders)
	}

	return parsed, nil
}

func isDomainRule(rt C.RuleType) bool {
	switch rt {
	case C.Domain, C.DomainSuffix, C.DomainKeyword, C.DomainRegex, C.DomainWildcard, C.GEOSITE, C.RuleSet:
		return true
	default:
		return false
	}
}

func parseAuthentication(rawRecords []string) []auth.AuthUser {
	var users []auth.AuthUser
	for _, line := range rawRecords {
		if user, pass, found := strings.Cut(line, ":"); found {
			users = append(users, auth.AuthUser{User: user, Pass: pass})
		}
	}
	return users
}

func parseIPV6(rawCfg *RawConfig) {
	if !rawCfg.IPv6 || !verifyIP6() {
		rawCfg.DNS.FakeIPRange6 = ""
		rawCfg.Tun.Inet6Address = nil
	}
}

// ValidateKernelDirectTun enforces the kernel-direct dependency graph shared
// by YAML parseTun and PATCH /configs. Call it on the merged listener.Tun.
func ValidateKernelDirectTun(tun LC.Tun) error {
	if tun.KernelDirect && (!tun.AutoRoute || !tun.AutoRedirect) {
		return errors.New("tun kernel-direct requires auto-route and auto-redirect")
	}
	if tun.KernelDirectEBPF && !tun.KernelDirect {
		return errors.New("tun kernel-direct-ebpf requires kernel-direct")
	}
	if tun.KernelDirectEBPFRequired && !tun.KernelDirectEBPF {
		return errors.New("tun kernel-direct-ebpf-required requires kernel-direct-ebpf")
	}
	if tun.KernelDirectEBPF && len(tun.KernelDirectEBPFInterfaces) == 0 {
		return errors.New("tun kernel-direct-ebpf requires kernel-direct-ebpf-interfaces")
	}
	if tun.KernelDirectEBPFProxy && !tun.KernelDirectEBPF {
		return errors.New("tun kernel-direct-ebpf-proxy requires kernel-direct-ebpf")
	}
	if tun.KernelDirectEBPFProxyRedirect && !tun.KernelDirectEBPFProxy {
		return errors.New("tun kernel-direct-ebpf-proxy-redirect requires kernel-direct-ebpf-proxy")
	}
	if len(tun.KernelDirectEBPFDirectPrefixes) > 0 && !tun.KernelDirectEBPF {
		return errors.New("tun kernel-direct-ebpf-direct-prefixes requires kernel-direct-ebpf")
	}
	if len(tun.KernelDirectEBPFProxyPrefixes) > 0 && !tun.KernelDirectEBPFProxy {
		return errors.New("tun kernel-direct-ebpf-proxy-prefixes requires kernel-direct-ebpf-proxy")
	}
	if _, err := kerneldirect.NormalizeMaxEntries(tun.KernelDirectMaxEntries); err != nil {
		return err
	}
	return nil
}

// ValidateTunDNSMode rejects unknown `tun.dns-mode` values. It is shared by
// YAML parsing and PATCH /configs so both fail before a TUN listener is
// started. The accepted values mirror sing-tun's DNSMode constants; the empty
// value keeps sing-tun's legacy default (hijack when auto-route is enabled,
// disabled otherwise, and always disabled on darwin).
func ValidateTunDNSMode(dnsMode string) error {
	switch dnsMode {
	case "", "disabled", "native", "hijack":
		return nil
	default:
		return fmt.Errorf("invalid tun dns-mode %q, expected one of \"\", \"disabled\", \"native\", \"hijack\"", dnsMode)
	}
}

// ValidateTunProcessorsPerChannel rejects a negative gVisor
// processors-per-channel value. gVisor allocates its per-channel processor
// slices with that count, so a negative value panics the process during TUN
// creation. Zero keeps sing-tun's GOMAXPROCS-based default.
func ValidateTunProcessorsPerChannel(n int) error {
	if n < 0 {
		return fmt.Errorf("invalid tun processors-per-channel %d, must not be negative", n)
	}
	return nil
}

// ValidateTunGSOMaxSize rejects gso-max-size values sing-tun cannot honor.
// sing-tun hard-codes its GSO segment buffer at 65536 bytes, so only 0 (which
// selects the default) and 65536 are accepted. It is shared by YAML parsing and
// PATCH /configs so both reject the value instead of failing only when the TUN
// listener is created.
func ValidateTunGSOMaxSize(gsoMaxSize uint32) error {
	if gsoMaxSize != 0 && gsoMaxSize != 65536 {
		return fmt.Errorf("invalid tun gso-max-size %d, must be 0 or 65536: sing-tun uses a fixed 65536-byte GSO size", gsoMaxSize)
	}
	return nil
}

func parseTun(rawTun RawTun, dns *DNS, general *General) error {
	if err := ValidateTunDNSMode(rawTun.DNSMode); err != nil {
		return err
	}
	if err := LC.ValidateTunCongestionController(rawTun.Stack, rawTun.CongestionController); err != nil {
		return err
	}
	if err := ValidateTunProcessorsPerChannel(rawTun.ProcessorsPerChannel); err != nil {
		return err
	}
	if err := ValidateTunGSOMaxSize(rawTun.GSOMaxSize); err != nil {
		return err
	}
	if err := ValidateKernelDirectTun(LC.Tun{
		KernelDirect:                   rawTun.KernelDirect,
		AutoRoute:                      rawTun.AutoRoute,
		AutoRedirect:                   rawTun.AutoRedirect,
		KernelDirectMaxEntries:         rawTun.KernelDirectMaxEntries,
		KernelDirectEBPF:               rawTun.KernelDirectEBPF,
		KernelDirectEBPFRequired:       rawTun.KernelDirectEBPFRequired,
		KernelDirectEBPFInterfaces:     rawTun.KernelDirectEBPFInterfaces,
		KernelDirectEBPFProxy:          rawTun.KernelDirectEBPFProxy,
		KernelDirectEBPFProxyRedirect:  rawTun.KernelDirectEBPFProxyRedirect,
		KernelDirectEBPFDirectPrefixes: rawTun.KernelDirectEBPFDirectPrefixes,
		KernelDirectEBPFProxyPrefixes:  rawTun.KernelDirectEBPFProxyPrefixes,
	}); err != nil {
		return err
	}
	maxEntries, err := kerneldirect.NormalizeMaxEntries(rawTun.KernelDirectMaxEntries)
	if err != nil {
		return err
	}
	tunAddressPrefix := dns.FakeIPRange
	if !tunAddressPrefix.IsValid() {
		tunAddressPrefix = netip.MustParsePrefix("198.18.0.1/16")
	}
	tunAddressPrefix = netip.PrefixFrom(tunAddressPrefix.Addr(), 30)

	general.Tun = LC.Tun{
		Enable:              rawTun.Enable,
		Device:              rawTun.Device,
		Stack:               rawTun.Stack,
		DNSMode:             rawTun.DNSMode,
		DNSHijack:           rawTun.DNSHijack,
		AutoRoute:           rawTun.AutoRoute,
		AutoDetectInterface: rawTun.AutoDetectInterface,

		MTU:                                   rawTun.MTU,
		GSO:                                   rawTun.GSO,
		GSOMaxSize:                            rawTun.GSOMaxSize,
		Inet4Address:                          []netip.Prefix{tunAddressPrefix},
		Inet6Address:                          rawTun.Inet6Address,
		IPRoute2TableIndex:                    rawTun.IPRoute2TableIndex,
		IPRoute2RuleIndex:                     rawTun.IPRoute2RuleIndex,
		AutoRedirect:                          rawTun.AutoRedirect,
		KernelDirect:                          rawTun.KernelDirect,
		KernelDirectMaxEntries:                maxEntries,
		KernelDirectEBPF:                      rawTun.KernelDirectEBPF,
		KernelDirectEBPFRequired:              rawTun.KernelDirectEBPFRequired,
		KernelDirectEBPFInterfaces:            rawTun.KernelDirectEBPFInterfaces,
		KernelDirectEBPFMark:                  rawTun.KernelDirectEBPFMark,
		KernelDirectEBPFMaxEntries:            rawTun.KernelDirectEBPFMaxEntries,
		KernelDirectEBPFProxy:                 rawTun.KernelDirectEBPFProxy,
		KernelDirectEBPFProxyRedirect:         rawTun.KernelDirectEBPFProxyRedirect,
		KernelDirectEBPFProxyMark:             rawTun.KernelDirectEBPFProxyMark,
		KernelDirectEBPFFlowEntries:           rawTun.KernelDirectEBPFFlowEntries,
		KernelDirectEBPFDirectPrefixes:        rawTun.KernelDirectEBPFDirectPrefixes,
		KernelDirectEBPFProxyPrefixes:         rawTun.KernelDirectEBPFProxyPrefixes,
		AutoRedirectInputMark:                 rawTun.AutoRedirectInputMark,
		AutoRedirectOutputMark:                rawTun.AutoRedirectOutputMark,
		AutoRedirectIPRoute2FallbackRuleIndex: rawTun.AutoRedirectIPRoute2FallbackRuleIndex,
		LoopbackAddress:                       rawTun.LoopbackAddress,
		StrictRoute:                           rawTun.StrictRoute,
		RouteAddress:                          rawTun.RouteAddress,
		RouteAddressSet:                       rawTun.RouteAddressSet,
		RouteExcludeAddress:                   rawTun.RouteExcludeAddress,
		RouteExcludeAddressSet:                rawTun.RouteExcludeAddressSet,
		IncludeInterface:                      rawTun.IncludeInterface,
		ExcludeInterface:                      rawTun.ExcludeInterface,
		IncludeUID:                            rawTun.IncludeUID,
		IncludeUIDRange:                       rawTun.IncludeUIDRange,
		ExcludeUID:                            rawTun.ExcludeUID,
		ExcludeUIDRange:                       rawTun.ExcludeUIDRange,
		ExcludeSrcPort:                        rawTun.ExcludeSrcPort,
		ExcludeSrcPortRange:                   rawTun.ExcludeSrcPortRange,
		ExcludeDstPort:                        rawTun.ExcludeDstPort,
		ExcludeDstPortRange:                   rawTun.ExcludeDstPortRange,
		IncludeAndroidUser:                    rawTun.IncludeAndroidUser,
		IncludePackage:                        rawTun.IncludePackage,
		ExcludePackage:                        rawTun.ExcludePackage,
		IncludeMACAddress:                     rawTun.IncludeMACAddress,
		ExcludeMACAddress:                     rawTun.ExcludeMACAddress,
		EndpointIndependentNat:                rawTun.EndpointIndependentNat,
		UDPTimeout:                            rawTun.UDPTimeout,
		ICMPTimeout:                           rawTun.ICMPTimeout,
		DisableICMPForwarding:                 rawTun.DisableICMPForwarding,
		CongestionController:                  rawTun.CongestionController,
		FileDescriptor:                        rawTun.FileDescriptor,

		Inet4RouteAddress:        rawTun.Inet4RouteAddress,
		Inet6RouteAddress:        rawTun.Inet6RouteAddress,
		Inet4RouteExcludeAddress: rawTun.Inet4RouteExcludeAddress,
		Inet6RouteExcludeAddress: rawTun.Inet6RouteExcludeAddress,

		RecvMsgX: rawTun.RecvMsgX,
		SendMsgX: rawTun.SendMsgX,

		ProcessorsPerChannel: rawTun.ProcessorsPerChannel,
	}

	return nil
}

func parseTuicServer(rawTuic RawTuicServer, general *General) error {
	general.TuicServer = LC.TuicServer{
		Enable:                rawTuic.Enable,
		Listen:                rawTuic.Listen,
		Token:                 rawTuic.Token,
		Users:                 rawTuic.Users,
		Certificate:           rawTuic.Certificate,
		PrivateKey:            rawTuic.PrivateKey,
		CongestionController:  rawTuic.CongestionController,
		MaxIdleTime:           rawTuic.MaxIdleTime,
		AuthenticationTimeout: rawTuic.AuthenticationTimeout,
		ALPN:                  rawTuic.ALPN,
		MaxUdpRelayPacketSize: rawTuic.MaxUdpRelayPacketSize,
		CWND:                  rawTuic.CWND,
		BBRProfile:            rawTuic.BBRProfile,
	}
	return nil
}

// parseSnifferType looks up a protocol by its name, regardless of case.
func parseSnifferType(name string) (snifferTypes.Type, error) {
	for _, snifferType := range snifferTypes.List {
		if snifferType.String() == strings.ToUpper(name) {
			return snifferType, nil
		}
	}
	return 0, &notFoundError{
		kindSniffer, name, fmt.Sprintf("sniffer [%s] not found", name),
		func() []string {
			names := make([]string, 0, len(snifferTypes.List))
			for _, snifferType := range snifferTypes.List {
				names = append(names, snifferType.String())
			}
			return names
		},
	}
}

func parseSniffer(snifferRaw RawSniffer, ruleProviders map[string]P.RuleProvider, pc *parseContext, issues *issueCollector) (*sniffer.Config, error) {
	snifferConfig := &sniffer.Config{
		Enable:          snifferRaw.Enable,
		ForceDnsMapping: snifferRaw.ForceDnsMapping,
		ParsePureIp:     snifferRaw.ParsePureIp,
	}
	loadSniffer := make(map[snifferTypes.Type]sniffer.SnifferConfig)

	if len(snifferRaw.Sniff) != 0 {
		for _, sniffType := range sortedKeys(snifferRaw.Sniff) {
			sniffConfig := snifferRaw.Sniff[sniffType]
			path := joinPath("sniffer.sniff", sniffType)
			ports, err := utils.NewUnsignedRangesFromList[uint16](sniffConfig.Ports)
			if err != nil {
				if err := issues.failAt(path+".ports", err); err != nil {
					return nil, err
				}
			}
			overrideDest := snifferRaw.OverrideDest
			if sniffConfig.OverrideDest != nil {
				overrideDest = *sniffConfig.OverrideDest
			}
			snifferType, err := parseSnifferType(sniffType)
			if err != nil {
				if err := issues.failAt(path, err); err != nil {
					return nil, err
				}
				continue
			}
			loadSniffer[snifferType] = sniffer.SnifferConfig{
				Ports:        ports,
				OverrideDest: overrideDest,
			}
		}
	} else {
		if snifferConfig.Enable && len(snifferRaw.Sniffing) != 0 {
			// Deprecated: Use Sniff instead
			log.Warnln("Deprecated: Use Sniff instead")
		}
		globalPorts, err := utils.NewUnsignedRangesFromList[uint16](snifferRaw.Ports)
		if err != nil {
			if err := issues.failAt("sniffer.port-whitelist", err); err != nil {
				return nil, err
			}
		}

		for idx, snifferName := range snifferRaw.Sniffing {
			snifferType, err := parseSnifferType(snifferName)
			if err != nil {
				if err := issues.failAt(elementPath("sniffer.sniffing", idx), err); err != nil {
					return nil, err
				}
				continue
			}
			loadSniffer[snifferType] = sniffer.SnifferConfig{
				Ports:        globalPorts,
				OverrideDest: snifferRaw.OverrideDest,
			}
		}
	}

	snifferConfig.Sniffers = loadSniffer

	forceDomain, err := parseDomain(snifferRaw.ForceDomain, nil, "sniffer.force-domain", ruleProviders, pc, issues)
	if err != nil {
		return nil, err
	}
	snifferConfig.ForceDomain = forceDomain

	skipSrcAddress, err := parseIPCIDR(snifferRaw.SkipSrcAddress, "sniffer.skip-src-address", ruleProviders, pc, issues)
	if err != nil {
		return nil, err
	}
	snifferConfig.SkipSrcAddress = skipSrcAddress

	skipDstAddress, err := parseIPCIDR(snifferRaw.SkipDstAddress, "sniffer.skip-dst-address", ruleProviders, pc, issues)
	if err != nil {
		return nil, err
	}
	snifferConfig.SkipDstAddress = skipDstAddress

	skipDomain, err := parseDomain(snifferRaw.SkipDomain, nil, "sniffer.skip-domain", ruleProviders, pc, issues)
	if err != nil {
		return nil, err
	}
	snifferConfig.SkipDomain = skipDomain

	return snifferConfig, nil
}

// matcherNames returns the names in an entry such as "geosite:cn,private". ok is
// false when the entry does not start with prefix, whose case does not matter.
func matcherNames(entry, prefix string) (names []string, ok bool) {
	if !strings.HasPrefix(strings.ToLower(entry), prefix) {
		return nil, false
	}
	return strings.Split(strings.Split(entry, ":")[1], ","), true
}

// parseIPCIDR parses the addresses in the field called adapterName.
func parseIPCIDR(addresses []string, adapterName string, ruleProviders map[string]P.RuleProvider, pc *parseContext, issues *issueCollector) ([]C.IpMatcher, error) {
	var matchers []C.IpMatcher
	cidrSet := cidr.NewIpCidrSet()
	for idx, ipcidr := range addresses {
		path := elementPath(adapterName, idx)
		if countries, ok := matcherNames(ipcidr, "geoip:"); ok {
			for _, country := range countries {
				matcher, err := RC.NewGEOIPWithSettings(pc.settings, country, adapterName, false, false)
				if err != nil {
					if err := issues.failAt(path, err); err != nil {
						return nil, err
					}
					continue
				}
				matchers = append(matchers, matcher)
			}
		} else if names, ok := matcherNames(ipcidr, "rule-set:"); ok {
			for _, name := range names {
				matcher, err := parseIPRuleSet(name, adapterName, ruleProviders)
				if err != nil {
					if err := issues.failAt(path, err); err != nil {
						return nil, err
					}
					continue
				}
				pc.addExternalRuleProvider(name)
				matchers = append(matchers, matcher)
			}
		} else if err := cidrSet.AddIpCidrForString(ipcidr); err != nil {
			if err := issues.failAt(path, err); err != nil {
				return nil, err
			}
		}
	}
	if !cidrSet.IsEmpty() {
		if err := cidrSet.Merge(); err != nil {
			return nil, err
		}
		matchers = append(matchers, cidrSet)
	}
	return matchers, nil
}

// parseDomain parses the domains in the field called adapterName. The plain ones
// end up in one matcher with those that are already in builder, which may be nil.
func parseDomain(domains []string, builder *trie.DomainSetBuilder, adapterName string, ruleProviders map[string]P.RuleProvider, pc *parseContext, issues *issueCollector) ([]C.DomainMatcher, error) {
	var matchers []C.DomainMatcher
	if builder == nil {
		builder = &trie.DomainSetBuilder{}
	}
	for idx, domain := range domains {
		path := elementPath(adapterName, idx)
		if countries, ok := matcherNames(domain, "geosite:"); ok {
			for _, country := range countries {
				matcher, err := RC.NewGEOSITEWithSettings(pc.settings, country, adapterName)
				if err != nil {
					if err := issues.failAt(path, err); err != nil {
						return nil, err
					}
					continue
				}
				matchers = append(matchers, matcher)
			}
		} else if names, ok := matcherNames(domain, "rule-set:"); ok {
			for _, name := range names {
				matcher, err := parseDomainRuleSet(name, adapterName, ruleProviders)
				if err != nil {
					if err := issues.failAt(path, err); err != nil {
						return nil, err
					}
					continue
				}
				pc.addExternalRuleProvider(name)
				matchers = append(matchers, matcher)
			}
		} else if err := builder.Insert(domain); err != nil {
			if err := issues.failAt(path, err); err != nil {
				return nil, err
			}
		}
	}
	if !builder.IsEmpty() {
		matchers = append(matchers, builder.Build())
	}
	return matchers, nil
}

func parseIPRuleSet(domainSetName string, adapterName string, ruleProviders map[string]P.RuleProvider) (C.IpMatcher, error) {
	rp, ok := ruleProviders[domainSetName]
	if !ok {
		return nil, missingRuleSet(domainSetName, ruleProviders)
	}
	switch rp.Behavior() {
	case P.Domain:
		return nil, fmt.Errorf("rule provider type error, expect ipcidr, actual %s", rp.Behavior())
	case P.Classical:
		log.Warnln("%s provider is %s, only matching it contain ip rule", rp.Name(), rp.Behavior())
	}
	return RP.NewRuleSet(domainSetName, adapterName, false, true, rp)
}

func parseDomainRuleSet(domainSetName string, adapterName string, ruleProviders map[string]P.RuleProvider) (C.DomainMatcher, error) {
	rp, ok := ruleProviders[domainSetName]
	if !ok {
		return nil, missingRuleSet(domainSetName, ruleProviders)
	}
	switch rp.Behavior() {
	case P.IPCIDR:
		return nil, fmt.Errorf("rule provider type error, expect domain, actual %s", rp.Behavior())
	case P.Classical:
		log.Warnln("%s provider is %s, only matching it contain domain rule", rp.Name(), rp.Behavior())
	}
	return RP.NewRuleSet(domainSetName, adapterName, false, true, rp)
}
