package route

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	asterManager "github.com/Miku0139oao/aster-core/component/aster"
	"github.com/Miku0139oao/aster-core/component/dialer"
	"github.com/Miku0139oao/aster-core/component/kerneldirect"
	"github.com/Miku0139oao/aster-core/component/process"
	"github.com/Miku0139oao/aster-core/component/resolver"
	"github.com/Miku0139oao/aster-core/component/updater"
	"github.com/Miku0139oao/aster-core/config"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/hub/executor"
	"github.com/Miku0139oao/aster-core/listener"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/log"
	"github.com/Miku0139oao/aster-core/tunnel"

	"github.com/metacubex/chi"
	"github.com/metacubex/chi/render"
	"github.com/metacubex/http"
)

// configAccess describes how the controller that serves a request was started.
type configAccess struct {
	// authenticated is true when requests had to present the controller secret.
	authenticated bool
	// asterConfigured is true when the controller was started with a
	// configuration that has an aster section, even if activating it failed.
	asterConfigured bool
}

// allowsReplacement reports whether a request may replace the running
// configuration with payload or the file at path. Without a controller secret,
// the credentials and accounts Aster manages must not be exchanged through the
// API: while Aster is in use only the current configuration file can be loaded
// again, and a payload can never bring its own aster section. Another file is
// checked by applyOtherFile, once its path is known to be safe to read.
func (a configAccess) allowsReplacement(path, payload string) bool {
	if a.authenticated {
		return true
	}
	// Enabled is false after a failed activation, although the accounts are still
	// stored, so the configuration of the controller counts as well.
	if a.asterConfigured || asterManager.Default.Enabled() {
		return payload == "" && (path == "" || isCurrentConfigPath(path))
	}
	return payload == "" || !hasAsterSection([]byte(payload))
}

// hasAsterSection reports whether content is a configuration with an aster
// section. Content that cannot be read is not applied either, so it is left to
// the ordinary parse, which reports why.
func hasAsterSection(content []byte) bool {
	rawConfig, err := config.UnmarshalRawConfig(content)
	return err == nil && rawConfig.Aster != nil
}

var errReplacementForbidden = errors.New("replacing the configuration while using Aster requires a controller secret: set secret in the configuration file and restart. Without it, only the current configuration file can be reloaded")

// applyOtherFile applies a file that is not the current configuration file for
// a request without a controller secret. Such a file may have been downloaded,
// for example by a provider, so it is no more trusted than a payload. It is read
// only once: what was checked is what gets applied.
func applyOtherFile(path string, force bool) error {
	content, err := os.ReadFile(path)
	if err == nil && len(content) == 0 {
		err = fmt.Errorf("configuration file %s is empty", path)
	}
	if err != nil {
		err = &executor.ParseError{Err: err}
		executor.RecordApply(err)
		return err
	}
	if hasAsterSection(content) {
		return errReplacementForbidden
	}
	return executor.ApplyFromBytes(content, force)
}

func isCurrentConfigPath(path string) bool {
	path, current := filepath.Clean(path), filepath.Clean(C.Path.Config())
	if runtime.GOOS == "windows" {
		return strings.EqualFold(path, current)
	}
	return path == current
}

func configRouter(access configAccess) http.Handler {
	r := chi.NewRouter()
	r.Get("/", getConfigs)
	if !embedMode { // disallow update/patch configs in embed mode
		r.Put("/", func(w http.ResponseWriter, r *http.Request) {
			applyConfigRequest(w, r, access)
		})
		r.Post("/geo", updateGeoDatabases)
		r.Patch("/", patchConfigs)
	}
	return r
}

type configSchema struct {
	Port              *int                     `json:"port"`
	SocksPort         *int                     `json:"socks-port"`
	RedirPort         *int                     `json:"redir-port"`
	TProxyPort        *int                     `json:"tproxy-port"`
	MixedPort         *int                     `json:"mixed-port"`
	Tun               *tunSchema               `json:"tun"`
	TuicServer        *tuicServerSchema        `json:"tuic-server"`
	ShadowSocksConfig *string                  `json:"ss-config"`
	VmessConfig       *string                  `json:"vmess-config"`
	TcptunConfig      *string                  `json:"tcptun-config"`
	UdptunConfig      *string                  `json:"udptun-config"`
	AllowLan          *bool                    `json:"allow-lan"`
	SkipAuthPrefixes  *[]netip.Prefix          `json:"skip-auth-prefixes"`
	LanAllowedIPs     *[]netip.Prefix          `json:"lan-allowed-ips"`
	LanDisAllowedIPs  *[]netip.Prefix          `json:"lan-disallowed-ips"`
	BindAddress       *string                  `json:"bind-address"`
	Mode              *tunnel.TunnelMode       `json:"mode"`
	LogLevel          *log.LogLevel            `json:"log-level"`
	IPv6              *bool                    `json:"ipv6"`
	Sniffing          *bool                    `json:"sniffing"`
	TcpConcurrent     *bool                    `json:"tcp-concurrent"`
	FindProcessMode   *process.FindProcessMode `json:"find-process-mode"`
	InterfaceName     *string                  `json:"interface-name"`
}

type tunSchema struct {
	Enable              *bool       `yaml:"enable" json:"enable,omitempty"`
	Device              *string     `yaml:"device" json:"device"`
	Stack               *C.TUNStack `yaml:"stack" json:"stack"`
	DNSMode             *string     `yaml:"dns-mode" json:"dns-mode,omitempty"`
	DNSHijack           *[]string   `yaml:"dns-hijack" json:"dns-hijack"`
	AutoRoute           *bool       `yaml:"auto-route" json:"auto-route"`
	AutoDetectInterface *bool       `yaml:"auto-detect-interface" json:"auto-detect-interface"`

	MTU                                   *uint32         `yaml:"mtu" json:"mtu,omitempty"`
	GSO                                   *bool           `yaml:"gso" json:"gso,omitempty"`
	GSOMaxSize                            *uint32         `yaml:"gso-max-size" json:"gso-max-size,omitempty"`
	Inet4Address                          *[]netip.Prefix `yaml:"inet4-address" json:"inet4-address,omitempty"`
	Inet6Address                          *[]netip.Prefix `yaml:"inet6-address" json:"inet6-address,omitempty"`
	IPRoute2TableIndex                    *int            `yaml:"iproute2-table-index" json:"iproute2-table-index,omitempty"`
	IPRoute2RuleIndex                     *int            `yaml:"iproute2-rule-index" json:"iproute2-rule-index,omitempty"`
	AutoRedirect                          *bool           `yaml:"auto-redirect" json:"auto-redirect,omitempty"`
	KernelDirect                          *bool           `yaml:"kernel-direct" json:"kernel-direct,omitempty"`
	KernelDirectMaxEntries                *uint32         `yaml:"kernel-direct-max-entries" json:"kernel-direct-max-entries,omitempty"`
	KernelDirectEBPF                      *bool           `yaml:"kernel-direct-ebpf" json:"kernel-direct-ebpf,omitempty"`
	KernelDirectEBPFRequired              *bool           `yaml:"kernel-direct-ebpf-required" json:"kernel-direct-ebpf-required,omitempty"`
	KernelDirectEBPFInterfaces            *[]string       `yaml:"kernel-direct-ebpf-interfaces" json:"kernel-direct-ebpf-interfaces,omitempty"`
	KernelDirectEBPFMark                  *uint32         `yaml:"kernel-direct-ebpf-mark" json:"kernel-direct-ebpf-mark,omitempty"`
	KernelDirectEBPFMaxEntries            *uint32         `yaml:"kernel-direct-ebpf-max-entries" json:"kernel-direct-ebpf-max-entries,omitempty"`
	KernelDirectEBPFProxy                 *bool           `yaml:"kernel-direct-ebpf-proxy" json:"kernel-direct-ebpf-proxy,omitempty"`
	KernelDirectEBPFProxyRedirect         *bool           `yaml:"kernel-direct-ebpf-proxy-redirect" json:"kernel-direct-ebpf-proxy-redirect,omitempty"`
	KernelDirectEBPFProxyMark             *uint32         `yaml:"kernel-direct-ebpf-proxy-mark" json:"kernel-direct-ebpf-proxy-mark,omitempty"`
	KernelDirectEBPFFlowEntries           *uint32         `yaml:"kernel-direct-ebpf-flow-entries" json:"kernel-direct-ebpf-flow-entries,omitempty"`
	KernelDirectEBPFDirectPrefixes        *[]netip.Prefix `yaml:"kernel-direct-ebpf-direct-prefixes" json:"kernel-direct-ebpf-direct-prefixes,omitempty"`
	KernelDirectEBPFProxyPrefixes         *[]netip.Prefix `yaml:"kernel-direct-ebpf-proxy-prefixes" json:"kernel-direct-ebpf-proxy-prefixes,omitempty"`
	AutoRedirectInputMark                 *uint32         `yaml:"auto-redirect-input-mark" json:"auto-redirect-input-mark,omitempty"`
	AutoRedirectOutputMark                *uint32         `yaml:"auto-redirect-output-mark" json:"auto-redirect-output-mark,omitempty"`
	AutoRedirectIPRoute2FallbackRuleIndex *int            `yaml:"auto-redirect-iproute2-fallback-rule-index" json:"auto-redirect-iproute2-fallback-rule-index,omitempty"`
	LoopbackAddress                       *[]netip.Addr   `yaml:"loopback-address" json:"loopback-address,omitempty"`
	StrictRoute                           *bool           `yaml:"strict-route" json:"strict-route,omitempty"`
	RouteAddress                          *[]netip.Prefix `yaml:"route-address" json:"route-address,omitempty"`
	RouteAddressSet                       *[]string       `yaml:"route-address-set" json:"route-address-set,omitempty"`
	RouteExcludeAddress                   *[]netip.Prefix `yaml:"route-exclude-address" json:"route-exclude-address,omitempty"`
	RouteExcludeAddressSet                *[]string       `yaml:"route-exclude-address-set" json:"route-exclude-address-set,omitempty"`
	IncludeInterface                      *[]string       `yaml:"include-interface" json:"include-interface,omitempty"`
	ExcludeInterface                      *[]string       `yaml:"exclude-interface" json:"exclude-interface,omitempty"`
	IncludeUID                            *[]uint32       `yaml:"include-uid" json:"include-uid,omitempty"`
	IncludeUIDRange                       *[]string       `yaml:"include-uid-range" json:"include-uid-range,omitempty"`
	ExcludeUID                            *[]uint32       `yaml:"exclude-uid" json:"exclude-uid,omitempty"`
	ExcludeUIDRange                       *[]string       `yaml:"exclude-uid-range" json:"exclude-uid-range,omitempty"`
	ExcludeSrcPort                        *[]uint16       `yaml:"exclude-src-port" json:"exclude-src-port,omitempty"`
	ExcludeSrcPortRange                   *[]string       `yaml:"exclude-src-port-range" json:"exclude-src-port-range,omitempty"`
	ExcludeDstPort                        *[]uint16       `yaml:"exclude-dst-port" json:"exclude-dst-port,omitempty"`
	ExcludeDstPortRange                   *[]string       `yaml:"exclude-dst-port-range" json:"exclude-dst-port-range,omitempty"`
	IncludeAndroidUser                    *[]int          `yaml:"include-android-user" json:"include-android-user,omitempty"`
	IncludePackage                        *[]string       `yaml:"include-package" json:"include-package,omitempty"`
	ExcludePackage                        *[]string       `yaml:"exclude-package" json:"exclude-package,omitempty"`
	IncludeMACAddress                     *[]string       `yaml:"include-mac-address" json:"include-mac-address,omitempty"`
	ExcludeMACAddress                     *[]string       `yaml:"exclude-mac-address" json:"exclude-mac-address,omitempty"`
	EndpointIndependentNat                *bool           `yaml:"endpoint-independent-nat" json:"endpoint-independent-nat,omitempty"`
	UDPTimeout                            *int64          `yaml:"udp-timeout" json:"udp-timeout,omitempty"`
	ICMPTimeout                           *int64          `yaml:"icmp-timeout" json:"icmp-timeout,omitempty"`
	DisableICMPForwarding                 *bool           `yaml:"disable-icmp-forwarding" json:"disable-icmp-forwarding,omitempty"`
	CongestionController                  *string         `yaml:"congestion-controller" json:"congestion-controller,omitempty"`
	FileDescriptor                        *int            `yaml:"file-descriptor" json:"file-descriptor"`

	Inet4RouteAddress        *[]netip.Prefix `yaml:"inet4-route-address" json:"inet4-route-address,omitempty"`
	Inet6RouteAddress        *[]netip.Prefix `yaml:"inet6-route-address" json:"inet6-route-address,omitempty"`
	Inet4RouteExcludeAddress *[]netip.Prefix `yaml:"inet4-route-exclude-address" json:"inet4-route-exclude-address,omitempty"`
	Inet6RouteExcludeAddress *[]netip.Prefix `yaml:"inet6-route-exclude-address" json:"inet6-route-exclude-address,omitempty"`

	// darwin special config
	RecvMsgX *bool `yaml:"recvmsgx" json:"recvmsgx,omitempty"`
	SendMsgX *bool `yaml:"sendmsgx" json:"sendmsgx,omitempty"`

	// gvisor special config (Non-public option; do not include it in the document.)
	ProcessorsPerChannel *int `yaml:"processors-per-channel" json:"processors-per-channel,omitempty"`
}

type tuicServerSchema struct {
	Enable                *bool              `yaml:"enable" json:"enable,omitempty"`
	Listen                *string            `yaml:"listen" json:"listen"`
	Token                 *[]string          `yaml:"token" json:"token"`
	Users                 *map[string]string `yaml:"users" json:"users,omitempty"`
	Certificate           *string            `yaml:"certificate" json:"certificate"`
	PrivateKey            *string            `yaml:"private-key" json:"private-key"`
	CongestionController  *string            `yaml:"congestion-controller" json:"congestion-controller,omitempty"`
	MaxIdleTime           *int               `yaml:"max-idle-time" json:"max-idle-time,omitempty"`
	AuthenticationTimeout *int               `yaml:"authentication-timeout" json:"authentication-timeout,omitempty"`
	ALPN                  *[]string          `yaml:"alpn" json:"alpn,omitempty"`
	MaxUdpRelayPacketSize *int               `yaml:"max-udp-relay-packet-size" json:"max-udp-relay-packet-size,omitempty"`
	CWND                  *int               `yaml:"cwnd" json:"cwnd,omitempty"`
	BBRProfile            *string            `yaml:"bbr-profile" json:"bbr-profile,omitempty"`
}

func getConfigs(w http.ResponseWriter, r *http.Request) {
	general := executor.GetGeneral()
	render.JSON(w, r, general)
}

func pointerOrDefault[T any](p *T, def T) T {
	if p != nil {
		return *p
	}
	return def
}

func pointerOrDefaultTun(p *tunSchema, def LC.Tun) LC.Tun {
	if p != nil {
		if p.Enable != nil {
			def.Enable = *p.Enable
		}
		if p.Device != nil {
			def.Device = *p.Device
		}
		if p.Stack != nil {
			def.Stack = *p.Stack
		}
		if p.DNSMode != nil {
			def.DNSMode = *p.DNSMode
		}
		if p.DNSHijack != nil {
			def.DNSHijack = *p.DNSHijack
		}
		if p.AutoRoute != nil {
			def.AutoRoute = *p.AutoRoute
		}
		if p.AutoDetectInterface != nil {
			def.AutoDetectInterface = *p.AutoDetectInterface
		}
		if p.MTU != nil {
			def.MTU = *p.MTU
		}
		if p.GSO != nil {
			def.GSO = *p.GSO
		}
		if p.GSOMaxSize != nil {
			def.GSOMaxSize = *p.GSOMaxSize
		}
		if p.Inet4Address != nil {
			def.Inet4Address = *p.Inet4Address
		}
		if p.Inet6Address != nil {
			def.Inet6Address = *p.Inet6Address
		}
		if p.IPRoute2TableIndex != nil {
			def.IPRoute2TableIndex = *p.IPRoute2TableIndex
		}
		if p.IPRoute2RuleIndex != nil {
			def.IPRoute2RuleIndex = *p.IPRoute2RuleIndex
		}
		if p.AutoRedirect != nil {
			def.AutoRedirect = *p.AutoRedirect
		}
		if p.KernelDirect != nil {
			def.KernelDirect = *p.KernelDirect
		}
		if p.KernelDirectMaxEntries != nil {
			normalized, err := kerneldirect.NormalizeMaxEntries(*p.KernelDirectMaxEntries)
			if err != nil {
				// Keep the requested value so ValidateKernelDirectTun can reject it.
				def.KernelDirectMaxEntries = *p.KernelDirectMaxEntries
			} else {
				def.KernelDirectMaxEntries = normalized
			}
		}
		if p.KernelDirectEBPF != nil {
			def.KernelDirectEBPF = *p.KernelDirectEBPF
		}
		if p.KernelDirectEBPFRequired != nil {
			def.KernelDirectEBPFRequired = *p.KernelDirectEBPFRequired
		}
		if p.KernelDirectEBPFInterfaces != nil {
			def.KernelDirectEBPFInterfaces = *p.KernelDirectEBPFInterfaces
		}
		if p.KernelDirectEBPFMark != nil {
			def.KernelDirectEBPFMark = *p.KernelDirectEBPFMark
		}
		if p.KernelDirectEBPFMaxEntries != nil {
			def.KernelDirectEBPFMaxEntries = *p.KernelDirectEBPFMaxEntries
		}
		if p.KernelDirectEBPFProxy != nil {
			def.KernelDirectEBPFProxy = *p.KernelDirectEBPFProxy
		}
		if p.KernelDirectEBPFProxyRedirect != nil {
			def.KernelDirectEBPFProxyRedirect = *p.KernelDirectEBPFProxyRedirect
		}
		if p.KernelDirectEBPFProxyMark != nil {
			def.KernelDirectEBPFProxyMark = *p.KernelDirectEBPFProxyMark
		}
		if p.KernelDirectEBPFFlowEntries != nil {
			def.KernelDirectEBPFFlowEntries = *p.KernelDirectEBPFFlowEntries
		}
		if p.KernelDirectEBPFDirectPrefixes != nil {
			def.KernelDirectEBPFDirectPrefixes = *p.KernelDirectEBPFDirectPrefixes
		}
		if p.KernelDirectEBPFProxyPrefixes != nil {
			def.KernelDirectEBPFProxyPrefixes = *p.KernelDirectEBPFProxyPrefixes
		}
		if p.AutoRedirectInputMark != nil {
			def.AutoRedirectInputMark = *p.AutoRedirectInputMark
		}
		if p.AutoRedirectOutputMark != nil {
			def.AutoRedirectOutputMark = *p.AutoRedirectOutputMark
		}
		if p.AutoRedirectIPRoute2FallbackRuleIndex != nil {
			def.AutoRedirectIPRoute2FallbackRuleIndex = *p.AutoRedirectIPRoute2FallbackRuleIndex
		}
		if p.LoopbackAddress != nil {
			def.LoopbackAddress = *p.LoopbackAddress
		}
		if p.StrictRoute != nil {
			def.StrictRoute = *p.StrictRoute
		}
		if p.RouteAddress != nil {
			def.RouteAddress = *p.RouteAddress
		}
		if p.RouteAddressSet != nil {
			def.RouteAddressSet = *p.RouteAddressSet
		}
		if p.RouteExcludeAddress != nil {
			def.RouteExcludeAddress = *p.RouteExcludeAddress
		}
		if p.RouteExcludeAddressSet != nil {
			def.RouteExcludeAddressSet = *p.RouteExcludeAddressSet
		}
		if p.Inet4RouteAddress != nil {
			def.Inet4RouteAddress = *p.Inet4RouteAddress
		}
		if p.Inet6RouteAddress != nil {
			def.Inet6RouteAddress = *p.Inet6RouteAddress
		}
		if p.Inet4RouteExcludeAddress != nil {
			def.Inet4RouteExcludeAddress = *p.Inet4RouteExcludeAddress
		}
		if p.Inet6RouteExcludeAddress != nil {
			def.Inet6RouteExcludeAddress = *p.Inet6RouteExcludeAddress
		}
		if p.IncludeInterface != nil {
			def.IncludeInterface = *p.IncludeInterface
		}
		if p.ExcludeInterface != nil {
			def.ExcludeInterface = *p.ExcludeInterface
		}
		if p.IncludeUID != nil {
			def.IncludeUID = *p.IncludeUID
		}
		if p.IncludeUIDRange != nil {
			def.IncludeUIDRange = *p.IncludeUIDRange
		}
		if p.ExcludeUID != nil {
			def.ExcludeUID = *p.ExcludeUID
		}
		if p.ExcludeUIDRange != nil {
			def.ExcludeUIDRange = *p.ExcludeUIDRange
		}
		if p.ExcludeSrcPort != nil {
			def.ExcludeSrcPort = *p.ExcludeSrcPort
		}
		if p.ExcludeSrcPortRange != nil {
			def.ExcludeSrcPortRange = *p.ExcludeSrcPortRange
		}
		if p.ExcludeDstPort != nil {
			def.ExcludeDstPort = *p.ExcludeDstPort
		}
		if p.ExcludeDstPortRange != nil {
			def.ExcludeDstPortRange = *p.ExcludeDstPortRange
		}
		if p.IncludeAndroidUser != nil {
			def.IncludeAndroidUser = *p.IncludeAndroidUser
		}
		if p.IncludePackage != nil {
			def.IncludePackage = *p.IncludePackage
		}
		if p.ExcludePackage != nil {
			def.ExcludePackage = *p.ExcludePackage
		}
		if p.IncludeMACAddress != nil {
			def.IncludeMACAddress = *p.IncludeMACAddress
		}
		if p.ExcludeMACAddress != nil {
			def.ExcludeMACAddress = *p.ExcludeMACAddress
		}
		if p.EndpointIndependentNat != nil {
			def.EndpointIndependentNat = *p.EndpointIndependentNat
		}
		if p.UDPTimeout != nil {
			def.UDPTimeout = *p.UDPTimeout
		}
		if p.ICMPTimeout != nil {
			def.ICMPTimeout = *p.ICMPTimeout
		}
		if p.DisableICMPForwarding != nil {
			def.DisableICMPForwarding = *p.DisableICMPForwarding
		}
		if p.CongestionController != nil {
			def.CongestionController = *p.CongestionController
		}
		if p.FileDescriptor != nil {
			def.FileDescriptor = *p.FileDescriptor
		}
		if p.RecvMsgX != nil {
			def.RecvMsgX = *p.RecvMsgX
		}
		if p.SendMsgX != nil {
			def.SendMsgX = *p.SendMsgX
		}
		if p.ProcessorsPerChannel != nil {
			def.ProcessorsPerChannel = *p.ProcessorsPerChannel
		}
	}
	return def
}

func pointerOrDefaultTuicServer(p *tuicServerSchema, def LC.TuicServer) LC.TuicServer {
	if p != nil {
		if p.Enable != nil {
			def.Enable = *p.Enable
		}
		if p.Listen != nil {
			def.Listen = *p.Listen
		}
		if p.Token != nil {
			def.Token = *p.Token
		}
		if p.Users != nil {
			def.Users = *p.Users
		}
		if p.Certificate != nil {
			def.Certificate = *p.Certificate
		}
		if p.PrivateKey != nil {
			def.PrivateKey = *p.PrivateKey
		}
		if p.CongestionController != nil {
			def.CongestionController = *p.CongestionController
		}
		if p.MaxIdleTime != nil {
			def.MaxIdleTime = *p.MaxIdleTime
		}
		if p.AuthenticationTimeout != nil {
			def.AuthenticationTimeout = *p.AuthenticationTimeout
		}
		if p.ALPN != nil {
			def.ALPN = *p.ALPN
		}
		if p.MaxUdpRelayPacketSize != nil {
			def.MaxUdpRelayPacketSize = *p.MaxUdpRelayPacketSize
		}
		if p.CWND != nil {
			def.CWND = *p.CWND
		}
		if p.BBRProfile != nil {
			def.BBRProfile = *p.BBRProfile
		}
	}
	return def
}

type tunPatchValidationError struct {
	err error
}

func (e *tunPatchValidationError) Error() string { return e.err.Error() }
func (e *tunPatchValidationError) Unwrap() error { return e.err }

// decodeStrictRequestJSON is decodeRequestJSON that rejects unknown fields.
func decodeStrictRequestJSON(w http.ResponseWriter, r *http.Request, value any) error {
	r.Body = http.MaxBytesReader(w, r.Body, requestBodyLimit)
	defer io.Copy(io.Discard, r.Body) //nolint:errcheck
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	return decoder.Decode(value)
}

// patchConfigs changes single settings of the running configuration. A listener
// that cannot be started does not undo the other changes: it is reported in the
// warning header, or as an error when the request asks for strict handling.
func patchConfigs(w http.ResponseWriter, r *http.Request) {
	strict := r.URL.Query().Get("strict") == "true"
	decode := decodeRequestJSON
	if strict {
		decode = decodeStrictRequestJSON
	}
	var general *configSchema
	if err := decode(w, r, &general); err != nil {
		status, bodyErr := decodeJSONError(err)
		if strings.HasPrefix(bodyErr.Detail, "unknown field ") {
			bodyErr.Detail += "; use PUT /configs to replace the full configuration"
		}
		render.Status(r, status)
		render.JSON(w, r, bodyErr)
		return
	}
	// A JSON null body decodes to a nil pointer; reject it instead of
	// dereferencing nil in applyConfigPatch.
	if general == nil {
		bodyErr := newErrorDetail(ErrBadRequest.Message, "request body must be a JSON object")
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, bodyErr)
		return
	}

	// PATCH mutates the same live globals and listeners that a full reload
	// replaces, so it runs under the executor's configuration lock. Taking the
	// lock here rather than around ApplyConfig avoids a self-deadlock.
	var warnings []string
	if err := executor.PatchConfig(func() (err error) {
		warnings, err = applyConfigPatch(general)
		return err
	}); err != nil {
		var validationErr *tunPatchValidationError
		if errors.As(err, &validationErr) {
			render.Status(r, http.StatusBadRequest)
		} else {
			render.Status(r, http.StatusInternalServerError)
		}
		render.JSON(w, r, newError(err.Error()))
		return
	}

	if len(warnings) > 0 {
		text := warningText(warnings)
		if strict {
			render.Status(r, http.StatusInternalServerError)
			render.JSON(w, r, newError(text))
			return
		}
		w.Header().Set(headerWarning, text)
	}
	render.NoContent(w, r)
}

// applyConfigPatch applies the fields that are set in general. An error means
// that nothing was changed. The warnings name the listeners affected by the
// request that could not be started; everything else was applied.
func applyConfigPatch(general *configSchema) (warnings []string, err error) {
	previousInterface := dialer.DefaultInterface.Load()
	if general.InterfaceName != nil {
		dialer.DefaultInterface.Store(*general.InterfaceName)
	}
	if err := listener.PatchTun(func(current LC.Tun) (LC.Tun, error) {
		merged := pointerOrDefaultTun(general.Tun, current)
		if general.Tun != nil {
			if err := config.ValidateTunDNSMode(merged.DNSMode); err != nil {
				return LC.Tun{}, &tunPatchValidationError{err: err}
			}
			if err := LC.ValidateTunCongestionController(merged.Stack, merged.CongestionController); err != nil {
				return LC.Tun{}, &tunPatchValidationError{err: err}
			}
			if err := config.ValidateTunProcessorsPerChannel(merged.ProcessorsPerChannel); err != nil {
				return LC.Tun{}, &tunPatchValidationError{err: err}
			}
			if err := config.ValidateTunGSOMaxSize(merged.GSOMaxSize); err != nil {
				return LC.Tun{}, &tunPatchValidationError{err: err}
			}
			if err := config.ValidateKernelDirectTun(merged); err != nil {
				return LC.Tun{}, &tunPatchValidationError{err: err}
			}
		}
		return merged, nil
	}, tunnel.Tunnel); err != nil {
		if general.InterfaceName != nil {
			dialer.DefaultInterface.Store(previousInterface)
		}
		return nil, err
	}

	if general.AllowLan != nil {
		listener.SetAllowLan(*general.AllowLan)
	}

	if general.SkipAuthPrefixes != nil {
		inbound.SetSkipAuthPrefixes(*general.SkipAuthPrefixes)
	}

	if general.LanAllowedIPs != nil {
		inbound.SetAllowedIPs(*general.LanAllowedIPs)
	}

	if general.LanDisAllowedIPs != nil {
		inbound.SetDisAllowedIPs(*general.LanDisAllowedIPs)
	}

	if general.BindAddress != nil {
		listener.SetBindAddress(*general.BindAddress)
	}

	if general.Sniffing != nil {
		tunnel.SetSniffing(*general.Sniffing)
	}

	if general.TcpConcurrent != nil {
		dialer.SetTcpConcurrent(*general.TcpConcurrent)
	}

	// The listeners log their failures. Only those the request has to do with are
	// reported to the client, not one that already failed before.
	addressChanged := general.AllowLan != nil || general.BindAddress != nil
	report := func(requested bool, err error) {
		if err != nil && (requested || addressChanged) {
			warnings = append(warnings, err.Error())
		}
	}

	// The requested ports include those of listeners that are down, so that a
	// request that does not mention them tries again instead of turning them off.
	current := listener.GetRequestedPorts()
	ports := listener.Ports{
		Port:              pointerOrDefault(general.Port, current.Port),
		SocksPort:         pointerOrDefault(general.SocksPort, current.SocksPort),
		RedirPort:         pointerOrDefault(general.RedirPort, current.RedirPort),
		TProxyPort:        pointerOrDefault(general.TProxyPort, current.TProxyPort),
		MixedPort:         pointerOrDefault(general.MixedPort, current.MixedPort),
		ShadowSocksConfig: pointerOrDefault(general.ShadowSocksConfig, current.ShadowSocksConfig),
		VmessConfig:       pointerOrDefault(general.VmessConfig, current.VmessConfig),
	}
	tuicServer := pointerOrDefaultTuicServer(general.TuicServer, listener.GetLastTuicConf())

	// A listener that is turned off may hold the port another one moves to.
	listener.ReleaseDisabled(ports, tuicServer.Enable, tunnel.Tunnel)

	report(general.Port != nil, listener.ReCreateHTTP(ports.Port, tunnel.Tunnel))
	report(general.SocksPort != nil, listener.ReCreateSocks(ports.SocksPort, tunnel.Tunnel))
	report(general.RedirPort != nil, listener.ReCreateRedir(ports.RedirPort, tunnel.Tunnel))
	report(general.TProxyPort != nil, listener.ReCreateTProxy(ports.TProxyPort, tunnel.Tunnel))
	report(general.MixedPort != nil, listener.ReCreateMixed(ports.MixedPort, tunnel.Tunnel))
	report(general.ShadowSocksConfig != nil, listener.ReCreateShadowSocks(ports.ShadowSocksConfig, tunnel.Tunnel))
	report(general.VmessConfig != nil, listener.ReCreateVmess(ports.VmessConfig, tunnel.Tunnel))
	report(general.TuicServer != nil, listener.ReCreateTuic(tuicServer, tunnel.Tunnel))

	if general.Mode != nil {
		tunnel.SetMode(*general.Mode)
	}

	if general.FindProcessMode != nil {
		tunnel.SetFindProcessMode(*general.FindProcessMode)
	}

	if general.LogLevel != nil {
		log.SetLevel(*general.LogLevel)
	}

	if general.IPv6 != nil {
		resolver.SetDisableIPv6(!*general.IPv6)
	}
	return warnings, nil
}

// updateConfigs handles PUT /configs for a request that is already authenticated.
func updateConfigs(w http.ResponseWriter, r *http.Request) {
	applyConfigRequest(w, r, configAccess{authenticated: true})
}

// applyConfigRequest replaces the running configuration with the payload or the
// file named by the request, as far as access permits it.
func applyConfigRequest(w http.ResponseWriter, r *http.Request, access configAccess) {
	req := struct {
		Path    string `json:"path"`
		Payload string `json:"payload"`
	}{}
	if err := decodeRequestJSONLimit(w, r, &req, configPayloadBodyLimit); err != nil {
		writeDecodeJSONError(w, r, err)
		return
	}

	if !access.allowsReplacement(req.Path, req.Payload) {
		render.Status(r, http.StatusForbidden)
		render.JSON(w, r, newError(errReplacementForbidden.Error()))
		return
	}

	force := r.URL.Query().Get("force") == "true"
	var err error

	if req.Payload != "" {
		err = executor.ApplyFromBytes([]byte(req.Payload), force)
	} else {
		if req.Path == "" { // default path unneeded any safe check
			req.Path = C.Path.Config()
		} else {
			if !filepath.IsAbs(req.Path) {
				render.Status(r, http.StatusBadRequest)
				render.JSON(w, r, newError("path is not a absolute path"))
				return
			}

			if !C.Path.IsSafePath(req.Path) {
				render.Status(r, http.StatusBadRequest)
				render.JSON(w, r, newError(C.Path.ErrNotSafePath(req.Path).Error()))
				return
			}
		}

		if access.authenticated || isCurrentConfigPath(req.Path) {
			err = executor.ApplyFromPath(req.Path, force)
		} else {
			err = applyOtherFile(req.Path, force)
		}
	}

	if err != nil {
		if errors.Is(err, errReplacementForbidden) {
			render.Status(r, http.StatusForbidden)
			render.JSON(w, r, newError(err.Error()))
			return
		}
		var parseErr *executor.ParseError
		if errors.As(err, &parseErr) {
			render.Status(r, http.StatusBadRequest)
			render.JSON(w, r, newError(err.Error()))
			return
		}
		log.Errorln("Apply configuration failed: %v", err)
		render.Status(r, http.StatusInternalServerError)
		render.JSON(w, r, newError(err.Error()))
		return
	}
	if names := executor.PendingControllerChanges(); len(names) > 0 {
		w.Header().Set(headerRestartRequired, strings.Join(names, ","))
	}
	render.NoContent(w, r)
}

func updateGeoDatabases(w http.ResponseWriter, r *http.Request) {
	err := updater.UpdateGeoDatabases()
	if err != nil {
		log.Errorln("[GEO] update GEO databases failed: %v", err)
		render.Status(r, http.StatusInternalServerError)
		render.JSON(w, r, newError(err.Error()))
		return
	}

	render.NoContent(w, r)
}
