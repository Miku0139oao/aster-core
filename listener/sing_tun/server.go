package sing_tun

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	"github.com/Miku0139oao/aster-core/component/dialer"
	"github.com/Miku0139oao/aster-core/component/iface"
	"github.com/Miku0139oao/aster-core/component/kerneldirect"
	"github.com/Miku0139oao/aster-core/component/resolver"
	C "github.com/Miku0139oao/aster-core/constant"
	P "github.com/Miku0139oao/aster-core/constant/provider"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/listener/sing"
	"github.com/Miku0139oao/aster-core/log"

	tun "github.com/metacubex/sing-tun"
	"github.com/metacubex/sing/common"
	"github.com/metacubex/sing/common/control"
	E "github.com/metacubex/sing/common/exceptions"
	F "github.com/metacubex/sing/common/format"
	"github.com/metacubex/sing/common/ranges"
	"go4.org/netipx"
	"golang.org/x/exp/constraints"
	"golang.org/x/exp/maps"
	"golang.org/x/exp/slices"
)

var (
	InterfaceName        = "Meta"
	EnforceBindInterface = false
)

type Listener struct {
	closed  bool
	ctx     context.Context
	cancel  context.CancelFunc
	options LC.Tun
	handler *ListenerHandler
	tunName string
	addrStr string

	tunIf    tun.Tun
	tunStack tun.Stack

	networkUpdateMonitor    tun.NetworkUpdateMonitor
	defaultInterfaceMonitor tun.DefaultInterfaceMonitor
	packageManager          tun.PackageManager
	autoRedirect            tun.AutoRedirect
	autoRedirectOutputMark  int32

	cDialerInterfaceFinder dialer.InterfaceFinder

	ruleProviderTunnel       P.Tunnel
	ruleUpdateCallbackCloser io.Closer
	kernelDirectCloser       io.Closer
	kernelDirectFastPath     kerneldirect.FastPath
	kernelDirectDirectSet    *netipx.IPSet
	kernelDirectDirectRanges []netipx.IPRange
	kernelDirectUpdateTimer  *time.Timer
	ruleUpdateMutex          sync.Mutex
	routeAddressMap          map[string]*netipx.IPSet
	routeExcludeAddressMap   map[string]*netipx.IPSet
	routeAddressSet          []*netipx.IPSet
	routeExcludeAddressSet   []*netipx.IPSet

	dnsServerIp []string
}

type ListenerHandler struct {
	*sing.ListenerHandler
	DnsAddrPorts          []netip.AddrPort
	Inet4Address          []netip.Prefix
	Inet6Address          []netip.Prefix
	DisableICMPForwarding bool
	dnsHijackAny53        bool
	dnsHijackHasNon53     bool
	dnsHijackReady        bool
}

var emptyAddressSet = []*netipx.IPSet{{}}

const kernelDirectRuleSetName = "__aster_kernel_direct__"

// kernelDirectUpdateDebounce coalesces bursts of learned DIRECT addresses into
// one nftables route-exclude set rewrite instead of blocking every DNS answer
// on a full kernel set flush/re-add. Clearing the set stays synchronous.
var kernelDirectUpdateDebounce = 200 * time.Millisecond

type kernelDirectClassifier interface {
	ClassifyKernelDirect(baseMetadata C.Metadata, host string, addr netip.Addr) bool
}

func CalculateInterfaceName(name string) (tunName string) {
	if runtime.GOOS == "darwin" {
		tunName = "utun"
	} else if name != "" {
		tunName = name
		return
	} else {
		tunName = "tun"
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		return
	}
	tunIndex := 0
	indexArr := make([]int, 0, len(interfaces))
	for _, netInterface := range interfaces {
		if strings.HasPrefix(netInterface.Name, tunName) {
			index, parseErr := strconv.ParseInt(netInterface.Name[len(tunName):], 10, 16)
			if parseErr == nil {
				indexArr = append(indexArr, int(index))
			}
		}
	}
	slices.Sort(indexArr)
	indexArr = slices.Compact(indexArr)
	for _, index := range indexArr {
		if index == tunIndex {
			tunIndex += 1
		} else { // indexArr already sorted and distinct, so this tunIndex nobody used
			break
		}
	}
	tunName = F.ToString(tunName, tunIndex)
	return
}

func checkTunName(tunName string) (ok bool) {
	defer func() {
		if !ok {
			log.Warnln("[TUN] Unsupported tunName(%s) in %s, force regenerate by ourselves.", tunName, runtime.GOOS)
		}
	}()
	if runtime.GOOS == "darwin" {
		if len(tunName) <= 4 {
			return false
		}
		if tunName[:4] != "utun" {
			return false
		}
		if _, parseErr := strconv.ParseInt(tunName[4:], 10, 16); parseErr != nil {
			return false
		}
	}
	return true
}

// validateDNSMode reports whether `dns-mode` is one of the values sing-tun
// understands. The empty value preserves sing-tun's DNSModeOrDefault() default:
// "hijack" when auto-route is enabled, "disabled" otherwise (and always
// "disabled" on darwin). sing-tun v0.4.28 gates the Linux system-DNS setup
// (resolvectl registration) on that default, so an older config with
// `auto-route: false` now needs an explicit "hijack" to keep the pre-v0.4.28
// behaviour. "native" registers the address without the port-53 redirect;
// "disabled" opts out entirely.
func validateDNSMode(dnsMode string) error {
	switch dnsMode {
	case "", tun.DNSModeDisabled, tun.DNSModeNative, tun.DNSModeHijack:
		return nil
	default:
		return fmt.Errorf("invalid dns-mode: %s", dnsMode)
	}
}

// normalizeDNSMode ignores an unrecognised `dns-mode` instead of aborting
// listener creation (upstream mihomo 7907040f). Aster's config layer still
// rejects unknown values during YAML parsing and PATCH /configs
// (config.ValidateTunDNSMode), so this only relaxes listeners built directly
// through the API; falling back to the empty value keeps sing-tun's default.
func normalizeDNSMode(dnsMode string) string {
	if err := validateDNSMode(dnsMode); err != nil {
		log.Warnln("[TUN] ignored invalid dns-mode: %s", dnsMode)
		return ""
	}
	return dnsMode
}

// closeAllocatedListenerOnErr is deferred from New after Listener allocation.
// allocated is captured by value so explicit `return nil, err` cannot nil the
// Close receiver. On error the captured listener is closed and the named
// result must be set to nil; on success allocated is returned unchanged.
func closeAllocatedListenerOnErr(allocated *Listener, err error) *Listener {
	if err == nil {
		return allocated
	}
	if allocated != nil {
		allocated.Close()
	}
	return nil
}

func New(options LC.Tun, tunnel C.Tunnel, additions ...inbound.Addition) (l *Listener, err error) {
	if err := LC.ValidateTunCongestionController(options.Stack, options.CongestionController); err != nil {
		return nil, err
	}
	if err := validateGSOMaxSize(options.GSOMaxSize); err != nil {
		return nil, err
	}
	if len(additions) == 0 {
		additions = []inbound.Addition{
			inbound.WithInName("DEFAULT-TUN"),
			inbound.WithSpecialRules(""),
		}
	}
	rpTunnel := tunnel.(P.Tunnel)
	var directClassifier kernelDirectClassifier
	kernelDirectMetadata := C.Metadata{Type: C.TUN}
	inbound.ApplyAdditions(&kernelDirectMetadata, additions...)
	if options.KernelDirect {
		if !supportRedirect || !options.AutoRoute || !options.AutoRedirect {
			return nil, E.New("kernel-direct requires Linux auto-route and auto-redirect")
		}
		var ok bool
		directClassifier, ok = tunnel.(kernelDirectClassifier)
		if !ok {
			return nil, E.New("kernel-direct classifier is unavailable")
		}
		if disabled, parseErr := strconv.ParseBool(os.Getenv("DISABLE_NFTABLES")); parseErr == nil && disabled {
			return nil, E.New("kernel-direct requires nftables")
		}
		if err := kernelDirectBackendError(runtime.GOOS, options, kerneldirect.NFTablesAvailable); err != nil {
			return nil, err
		}
		maxEntries, normalizeErr := kerneldirect.NormalizeMaxEntries(options.KernelDirectMaxEntries)
		if normalizeErr != nil {
			return nil, normalizeErr
		}
		options.KernelDirectMaxEntries = maxEntries
	}
	if options.GSOMaxSize == 0 {
		options.GSOMaxSize = 65536
	}
	if !supportRedirect {
		options.AutoRedirect = false
	}
	tunName := options.Device
	if options.FileDescriptor == 0 && (tunName == "" || !checkTunName(tunName)) {
		tunName = CalculateInterfaceName(InterfaceName)
		options.Device = tunName
	}
	forwarderBindInterface := false
	if options.FileDescriptor > 0 {
		if tunnelName, err := getTunnelName(int32(options.FileDescriptor)); err == nil {
			tunName = tunnelName // sing-tun must have the truth tun interface name even it from a fd
			// forwarderBindInterface = true
			log.Debugln("[TUN] use tun name %s for fd %d", tunnelName, options.FileDescriptor)
		} else {
			log.Warnln("[TUN] get tun name failed for fd %d, fallback to use tun interface name %s", options.FileDescriptor, tunName)
		}
	}
	routeAddress := options.RouteAddress
	if len(options.Inet4RouteAddress) > 0 {
		routeAddress = append(routeAddress, options.Inet4RouteAddress...)
	}
	if len(options.Inet6RouteAddress) > 0 {
		routeAddress = append(routeAddress, options.Inet6RouteAddress...)
	}
	inet4RouteAddress := common.Filter(routeAddress, func(it netip.Prefix) bool {
		return it.Addr().Is4()
	})
	inet6RouteAddress := common.Filter(routeAddress, func(it netip.Prefix) bool {
		return it.Addr().Is6()
	})
	routeExcludeAddress := options.RouteExcludeAddress
	if len(options.Inet4RouteExcludeAddress) > 0 {
		routeExcludeAddress = append(routeExcludeAddress, options.Inet4RouteExcludeAddress...)
	}
	if len(options.Inet6RouteExcludeAddress) > 0 {
		routeExcludeAddress = append(routeExcludeAddress, options.Inet6RouteExcludeAddress...)
	}
	inet4RouteExcludeAddress := common.Filter(routeExcludeAddress, func(it netip.Prefix) bool {
		return it.Addr().Is4()
	})
	inet6RouteExcludeAddress := common.Filter(routeExcludeAddress, func(it netip.Prefix) bool {
		return it.Addr().Is6()
	})
	tunMTU := options.MTU
	if tunMTU == 0 {
		tunMTU = 9000
	}
	var udpTimeout time.Duration
	if options.UDPTimeout != 0 {
		udpTimeout = time.Second * time.Duration(options.UDPTimeout)
	} else {
		udpTimeout = sing.UDPTimeout
	}
	var icmpTimeout time.Duration
	if options.ICMPTimeout != 0 {
		icmpTimeout = time.Second * time.Duration(options.ICMPTimeout)
	} else {
		icmpTimeout = sing.ICMPTimeout
	}
	tableIndex := options.IPRoute2TableIndex
	if tableIndex == 0 {
		tableIndex = tun.DefaultIPRoute2TableIndex
	}
	ruleIndex := options.IPRoute2RuleIndex
	if ruleIndex == 0 {
		ruleIndex = tun.DefaultIPRoute2RuleIndex
	}
	autoRedirectFallbackRuleIndex := options.AutoRedirectIPRoute2FallbackRuleIndex
	if autoRedirectFallbackRuleIndex == 0 {
		autoRedirectFallbackRuleIndex = tun.DefaultIPRoute2AutoRedirectFallbackRuleIndex
	}
	inputMark := options.AutoRedirectInputMark
	if inputMark == 0 {
		inputMark = tun.DefaultAutoRedirectInputMark
	}
	outputMark := options.AutoRedirectOutputMark
	if outputMark == 0 {
		outputMark = tun.DefaultAutoRedirectOutputMark
	}
	kernelDirectMark := options.KernelDirectEBPFMark
	if kernelDirectMark == 0 {
		kernelDirectMark = kerneldirect.DefaultEBPFMark
	}
	kernelProxyMark := options.KernelDirectEBPFProxyMark
	if kernelProxyMark == 0 {
		kernelProxyMark = kerneldirect.DefaultEBPFProxyMark
	}
	if options.KernelDirectEBPF && (kernelDirectMark&inputMark != 0 || kernelDirectMark&outputMark != 0) {
		return nil, E.New("kernel-direct eBPF mark overlaps auto-redirect marks")
	}
	if options.KernelDirectEBPFProxy && (kernelProxyMark&kernelDirectMark != 0 || kernelProxyMark&inputMark != 0 || kernelProxyMark&outputMark != 0) {
		return nil, E.New("kernel-direct eBPF proxy mark overlaps DIRECT or auto-redirect marks")
	}
	includeUID := uidToRange(options.IncludeUID)
	if len(options.IncludeUIDRange) > 0 {
		var err error
		includeUID, err = parseRange(includeUID, options.IncludeUIDRange, 32)
		if err != nil {
			return nil, E.Cause(err, "parse include_uid_range")
		}
	}
	excludeUID := uidToRange(options.ExcludeUID)
	if len(options.ExcludeUIDRange) > 0 {
		var err error
		excludeUID, err = parseRange(excludeUID, options.ExcludeUIDRange, 32)
		if err != nil {
			return nil, E.Cause(err, "parse exclude_uid_range")
		}
	}
	excludeSrcPort := uidToRange(options.ExcludeSrcPort)
	if len(options.ExcludeSrcPortRange) > 0 {
		var err error
		excludeSrcPort, err = parseRange(excludeSrcPort, options.ExcludeSrcPortRange, 16)
		if err != nil {
			return nil, E.Cause(err, "parse exclude_src_port_range")
		}
	}
	excludeDstPort := uidToRange(options.ExcludeDstPort)
	if len(options.ExcludeDstPortRange) > 0 {
		var err error
		excludeDstPort, err = parseRange(excludeDstPort, options.ExcludeDstPortRange, 16)
		if err != nil {
			return nil, E.Cause(err, "parse exclude_dst_port_range")
		}
	}
	var includeMACAddress []net.HardwareAddr
	for _, mac := range options.IncludeMACAddress {
		addr, err := net.ParseMAC(mac)
		if err != nil {
			return nil, E.Cause(err, "parse include_mac_address")
		}
		includeMACAddress = append(includeMACAddress, addr)
	}
	var excludeMACAddress []net.HardwareAddr
	for _, mac := range options.ExcludeMACAddress {
		addr, err := net.ParseMAC(mac)
		if err != nil {
			return nil, E.Cause(err, "parse exclude_mac_address")
		}
		excludeMACAddress = append(excludeMACAddress, addr)
	}

	options.DNSMode = normalizeDNSMode(options.DNSMode)
	// gVisor sizes its per-channel processor slices with this value, so a
	// negative count would panic during endpoint creation. Validate here as
	// well: the listener/inbound path does not go through config.parseTun.
	if options.ProcessorsPerChannel < 0 {
		return nil, fmt.Errorf("invalid processors-per-channel %d: must not be negative", options.ProcessorsPerChannel)
	}

	var dnsAdds []netip.AddrPort

	for _, d := range options.DNSHijack {
		if _, after, ok := strings.Cut(d, "://"); ok {
			d = after
		}
		d = strings.Replace(d, "any", "0.0.0.0", 1)
		addrPort, err := netip.ParseAddrPort(d)
		if err != nil {
			return nil, fmt.Errorf("parse dns-hijack url error: %w", err)
		}

		dnsAdds = append(dnsAdds, addrPort)
	}

	var dnsServerIp []string
	for _, a := range options.Inet4Address {
		addrPort := netip.AddrPortFrom(a.Addr().Next(), 53)
		dnsServerIp = append(dnsServerIp, a.Addr().Next().String())
		dnsAdds = append(dnsAdds, addrPort)
	}
	for _, a := range options.Inet6Address {
		addrPort := netip.AddrPortFrom(a.Addr().Next(), 53)
		dnsServerIp = append(dnsServerIp, a.Addr().Next().String())
		dnsAdds = append(dnsAdds, addrPort)
	}

	h, err := sing.NewListenerHandler(sing.ListenerConfig{
		Tunnel:    tunnel,
		Type:      C.TUN,
		Additions: additions,
	})
	if err != nil {
		return nil, err
	}

	handler := &ListenerHandler{
		ListenerHandler:       h,
		DnsAddrPorts:          dnsAdds,
		Inet4Address:          options.Inet4Address,
		Inet6Address:          options.Inet6Address,
		DisableICMPForwarding: options.DisableICMPForwarding,
	}
	handler.prepareDNSHijack()
	l = &Listener{
		closed:             false,
		options:            options,
		handler:            handler,
		ruleProviderTunnel: rpTunnel,
		tunName:            tunName,
	}
	l.ctx, l.cancel = context.WithCancel(context.Background())
	defer func(allocated *Listener) {
		l = closeAllocatedListenerOnErr(allocated, err)
	}(l)

	interfaceFinder := DefaultInterfaceFinder

	var networkUpdateMonitor tun.NetworkUpdateMonitor
	var defaultInterfaceMonitor tun.DefaultInterfaceMonitor
	if options.AutoRoute || options.AutoDetectInterface { // don't start NetworkUpdateMonitor because netlink banned by google on Android14+
		networkUpdateMonitor, err = tun.NewNetworkUpdateMonitor(log.SingLogger)
		if err != nil {
			err = E.Cause(err, "create NetworkUpdateMonitor")
			return
		}
		l.networkUpdateMonitor = networkUpdateMonitor
		err = networkUpdateMonitor.Start()
		if err != nil {
			err = E.Cause(err, "start NetworkUpdateMonitor")
			return
		}

		overrideAndroidVPN := true
		if disable, _ := strconv.ParseBool(os.Getenv("DISABLE_OVERRIDE_ANDROID_VPN")); disable {
			overrideAndroidVPN = false
		}
		defaultInterfaceMonitor, err = tun.NewDefaultInterfaceMonitor(networkUpdateMonitor, log.SingLogger, tun.DefaultInterfaceMonitorOptions{InterfaceFinder: interfaceFinder, OverrideAndroidVPN: overrideAndroidVPN})
		if err != nil {
			err = E.Cause(err, "create DefaultInterfaceMonitor")
			return
		}
		l.defaultInterfaceMonitor = defaultInterfaceMonitor
		defaultInterfaceMonitor.RegisterCallback(func(defaultInterface *control.Interface, event int) {
			if defaultInterface != nil {
				log.Warnln("[TUN] default interface changed by monitor, => %s", defaultInterface.Name)
			} else {
				log.Errorln("[TUN] default interface lost by monitor")
			}
			iface.FlushCache()
			resolver.ResetConnection() // reset resolver's connection after default interface changed
		})
		err = defaultInterfaceMonitor.Start()
		if err != nil {
			err = E.Cause(err, "start DefaultInterfaceMonitor")
			return
		}

		if options.AutoDetectInterface {
			l.cDialerInterfaceFinder = &cDialerInterfaceFinder{
				tunName:                 tunName,
				defaultInterfaceMonitor: defaultInterfaceMonitor,
			}
			if !dialer.DefaultInterfaceFinder.CompareAndSwap(nil, l.cDialerInterfaceFinder) {
				err = E.New("not allowed two tun listener using auto-detect-interface")
				return
			}
		}
	}

	tunOptions := tun.Options{
		Name:                                  tunName,
		MTU:                                   tunMTU,
		GSO:                                   options.GSO,
		Inet4Address:                          options.Inet4Address,
		Inet6Address:                          options.Inet6Address,
		DNSMode:                               options.DNSMode,
		AutoRoute:                             options.AutoRoute,
		IPRoute2TableIndex:                    tableIndex,
		IPRoute2RuleIndex:                     ruleIndex,
		IPRoute2AutoRedirectFallbackRuleIndex: autoRedirectFallbackRuleIndex,
		AutoRedirectInputMark:                 inputMark,
		AutoRedirectOutputMark:                outputMark,
		Inet4LoopbackAddress:                  common.Filter(options.LoopbackAddress, netip.Addr.Is4),
		Inet6LoopbackAddress:                  common.Filter(options.LoopbackAddress, netip.Addr.Is6),
		StrictRoute:                           options.StrictRoute,
		Inet4RouteAddress:                     inet4RouteAddress,
		Inet6RouteAddress:                     inet6RouteAddress,
		Inet4RouteExcludeAddress:              inet4RouteExcludeAddress,
		Inet6RouteExcludeAddress:              inet6RouteExcludeAddress,
		IncludeInterface:                      options.IncludeInterface,
		ExcludeInterface:                      options.ExcludeInterface,
		IncludeUID:                            includeUID,
		ExcludeUID:                            excludeUID,
		ExcludeSrcPort:                        excludeSrcPort,
		ExcludeDstPort:                        excludeDstPort,
		IncludeAndroidUser:                    options.IncludeAndroidUser,
		IncludePackage:                        options.IncludePackage,
		ExcludePackage:                        options.ExcludePackage,
		IncludeMACAddress:                     includeMACAddress,
		ExcludeMACAddress:                     excludeMACAddress,
		FileDescriptor:                        options.FileDescriptor,
		InterfaceMonitor:                      defaultInterfaceMonitor,
		EXP_RecvMsgX:                          options.RecvMsgX,
		EXP_SendMsgX:                          options.SendMsgX,
		EXP_ProcessorsPerChannel:              options.ProcessorsPerChannel,
	}

	if options.AutoRedirect {
		l.routeAddressMap = make(map[string]*netipx.IPSet)
		l.routeExcludeAddressMap = make(map[string]*netipx.IPSet)
		if options.KernelDirect {
			l.routeExcludeAddressMap[kernelDirectRuleSetName] = &netipx.IPSet{}
			l.routeExcludeAddressSet = maps.Values(l.routeExcludeAddressMap)
		}

		if !options.AutoRoute {
			return nil, E.New("`auto-route` is required by `auto-redirect`")
		}
		disableNFTables, dErr := strconv.ParseBool(os.Getenv("DISABLE_NFTABLES"))
		l.autoRedirect, err = tun.NewAutoRedirect(tun.AutoRedirectOptions{
			TunOptions:             &tunOptions,
			Context:                l.ctx,
			Handler:                handler.TypeMutation(C.REDIR),
			Logger:                 log.SingLogger,
			NetworkMonitor:         l.networkUpdateMonitor,
			InterfaceFinder:        interfaceFinder,
			TableName:              "mihomo",
			DisableNFTables:        dErr == nil && disableNFTables,
			RouteAddressSet:        &l.routeAddressSet,
			RouteExcludeAddressSet: &l.routeExcludeAddressSet,
		})
		if err != nil {
			err = E.Cause(err, "initialize auto redirect")
			return
		}

		var markMode bool
		if options.KernelDirect {
			markMode = true
		}
		for _, routeAddressSet := range options.RouteAddressSet {
			rp, loaded := rpTunnel.RuleProviders()[routeAddressSet]
			if !loaded {
				err = E.New("parse route-address-set: rule-set not found: ", routeAddressSet)
				return
			}
			l.updateRule(rp, false, false)
			markMode = true
		}
		for _, routeExcludeAddressSet := range options.RouteExcludeAddressSet {
			rp, loaded := rpTunnel.RuleProviders()[routeExcludeAddressSet]
			if !loaded {
				err = E.New("parse route-exclude_address-set: rule-set not found: ", routeExcludeAddressSet)
				return
			}
			l.updateRule(rp, true, false)
			markMode = true
		}
		if markMode {
			tunOptions.AutoRedirectMarkMode = true
		}

	}

	err = l.buildAndroidRules(&tunOptions)
	if err != nil {
		err = E.Cause(err, "build android rules")
		return
	}
	tunIf, err := tunNew(tunOptions)
	if err != nil {
		err = E.Cause(err, "configure tun interface")
		return
	}

	l.dnsServerIp = dnsServerIp
	// after tun.New sing-tun has set DNS to TUN interface
	resolver.AddSystemDnsBlacklist(dnsServerIp...)

	stackOptions := tun.StackOptions{
		Context:                l.ctx,
		Tun:                    tunIf,
		TunOptions:             tunOptions,
		EndpointIndependentNat: options.EndpointIndependentNat,
		UDPTimeout:             udpTimeout,
		ICMPTimeout:            icmpTimeout,
		Handler:                handler,
		Logger:                 log.SingLogger,
		ForwarderBindInterface: forwarderBindInterface,
		InterfaceFinder:        interfaceFinder,
		TCPCongestionControl:   options.CongestionController,
		EnforceBindInterface:   EnforceBindInterface,
	}
	l.tunIf = tunIf

	tunStack, err := tun.NewStack(strings.ToLower(options.Stack.String()), stackOptions)
	if err != nil {
		return
	}

	err = tunStack.Start()
	if err != nil {
		return
	}
	l.tunStack = tunStack

	if l.autoRedirect != nil {
		if len(l.options.RouteAddressSet) > 0 && len(l.routeAddressSet) == 0 {
			l.routeAddressSet = emptyAddressSet // without this we can't call UpdateRouteAddressSet after Start
		}
		if len(l.options.RouteExcludeAddressSet) > 0 && len(l.routeExcludeAddressSet) == 0 {
			l.routeExcludeAddressSet = emptyAddressSet // without this we can't call UpdateRouteAddressSet after Start
		}
		err = l.autoRedirect.Start()
		if err != nil {
			err = E.Cause(err, "auto redirect")
			return
		}
		if tunOptions.AutoRedirectMarkMode {
			l.autoRedirectOutputMark = int32(outputMark)
			if !dialer.DefaultRoutingMark.CompareAndSwap(0, l.autoRedirectOutputMark) {
				err = E.New("not allowed setting global routing-mark when working with autoRedirectMarkMode")
				return
			}
			l.autoRedirect.UpdateRouteAddressSet()
			l.ruleUpdateCallbackCloser = rpTunnel.RuleUpdateCallback().Register(l.ruleUpdateCallback)
		}
		if options.KernelDirect {
			if options.KernelDirectEBPF {
				log.Warnln("[TUN] experimental TC eBPF classifier enabled; verify OpenWrt flow-offload throughput with a same-server A/B test")
				proxyRedirectInterface := ""
				if options.KernelDirectEBPFProxyRedirect {
					proxyRedirectInterface = tunName
				}
				l.kernelDirectFastPath, err = kerneldirect.NewFastPath(kerneldirect.FastPathOptions{
					Interfaces:             options.KernelDirectEBPFInterfaces,
					ProxyRedirectInterface: proxyRedirectInterface,
					Mark:                   kernelDirectMark,
					ProxyMark:              kernelProxyMark,
					InputMark:              inputMark,
					MaxEntries:             options.KernelDirectEBPFMaxEntries,
					FlowEntries:            options.KernelDirectEBPFFlowEntries,
					ProxySteering:          options.KernelDirectEBPFProxy,
					DirectPrefixes:         options.KernelDirectEBPFDirectPrefixes,
					ProxyPrefixes:          options.KernelDirectEBPFProxyPrefixes,
					TableName:              "mihomo",
				})
				if err != nil {
					if options.KernelDirectEBPFRequired {
						err = E.Cause(err, "initialize required TC eBPF kernel-direct")
						return
					}
					if fallbackErr := kernelDirectEBPFFallbackError(runtime.GOOS, options, kerneldirect.NFTablesAvailable); fallbackErr != nil {
						err = E.Cause(fallbackErr, "TC eBPF kernel-direct unavailable (", err, "); nftables fallback: ")
						return
					}
					log.Warnln("[TUN] TC eBPF kernel-direct unavailable, using nftables fallback: %v", err)
					err = nil
				} else {
					status := l.kernelDirectFastPath.Status()
					log.Infoln("[TUN] TC eBPF LPM/LRU fast path attached to %s with DIRECT mark %#x, PROXY mark %#x", strings.Join(status.Interfaces, ","), status.Mark, status.ProxyMark)
				}
			}
			l.kernelDirectCloser = kerneldirect.Register(func(host string, addr netip.Addr) bool {
				return directClassifier.ClassifyKernelDirect(kernelDirectMetadata, host, addr)
			}, l.updateKernelDirectSet, kerneldirect.ControllerOptions{
				MaxEntries:           options.KernelDirectMaxEntries,
				ConcurrentClassifier: true,
			})
		}
	}

	if !l.options.AutoDetectInterface {
		resolver.ResetConnection()
	}

	if options.FileDescriptor != 0 {
		tunName = fmt.Sprintf("%s(fd=%d)", tunName, options.FileDescriptor)
	}
	l.addrStr = fmt.Sprintf("%s(%s,%s), mtu: %d, auto route: %v, auto redir: %v, ip stack: %s, dns mode: %s",
		tunName, tunOptions.Inet4Address, tunOptions.Inet6Address, tunMTU, options.AutoRoute, options.AutoRedirect, options.Stack, options.DNSMode)
	return
}

func (l *Listener) ruleUpdateCallback(ruleProvider P.RuleProvider) {
	if l.ruleProviderTunnel != nil {
		current, active := l.ruleProviderTunnel.RuleProviders()[ruleProvider.Name()]
		if !active || current != ruleProvider {
			return
		}
	}
	if l.options.KernelDirect {
		// Only providers referenced by an active rule can change routing
		// decisions. Flushing all learned state for unreferenced providers
		// (e.g. background updates of unused providers) caused needless
		// relearn storms and nftables rewrites. If the tunnel cannot tell us,
		// keep the conservative unconditional flush.
		referenced := true
		if checker, ok := l.ruleProviderTunnel.(interface{ RuleProviderReferenced(string) bool }); ok {
			referenced = checker.RuleProviderReferenced(ruleProvider.Name())
		}
		if referenced {
			kerneldirect.Flush()
		}
	}
	name := ruleProvider.Name()
	if slices.Contains(l.options.RouteAddressSet, name) {
		l.updateRule(ruleProvider, false, true)
		return
	}
	if slices.Contains(l.options.RouteExcludeAddressSet, name) {
		l.updateRule(ruleProvider, true, true)
		return
	}
}

func (l *Listener) updateKernelDirectSet(sets kerneldirect.DecisionSets) {
	l.ruleUpdateMutex.Lock()
	defer l.ruleUpdateMutex.Unlock()
	if l.closed || l.autoRedirect == nil {
		return
	}
	if l.kernelDirectFastPath != nil {
		if err := l.kernelDirectFastPath.Replace(sets); err != nil {
			// Replace detaches TC before returning an error. Close the failed
			// backend so subsequent updates use only the authoritative nftables
			// fallback and cannot retain an untracked DIRECT key.
			log.Errorln("[TUN] disable TC eBPF kernel-direct after map update failure: %v", err)
			if closeErr := l.kernelDirectFastPath.Close(); closeErr != nil {
				log.Errorln("[TUN] close failed TC eBPF kernel-direct: %v", closeErr)
			}
			l.kernelDirectFastPath = nil
		}
	}
	// Non-eBPF kernel-direct publishes only the DIRECT set through sing-tun's
	// nftables route-exclude set. Rebuilding and flushing that kernel set on
	// every PROXY-only observation made DNS latency scale with the learned-set
	// size under normal browsing, so only touch nftables when DIRECT changed.
	// IPSet.Equal compares the canonical range lists in place, without the
	// per-publish Prefixes allocation a slice diff would need.
	direct := sets.Direct
	if direct == nil {
		direct = &netipx.IPSet{}
	}
	previous := l.kernelDirectDirectSet
	if previous == nil {
		previous = &netipx.IPSet{}
	}
	if !direct.Equal(previous) {
		l.kernelDirectDirectSet = direct
		// sing-tun's AutoRedirect only exposes UpdateRouteAddressSet (a full
		// set rewrite), so the previous set's canonical ranges are cached here
		// instead of copying them through IPSet.Ranges() again on every
		// change; the current set is enumerated once.
		currentRanges := direct.Ranges()
		previousRanges := l.kernelDirectDirectRanges
		if len(previousRanges) == 0 {
			// Fixtures may seed kernelDirectDirectSet without the range cache.
			previousRanges = previous.Ranges()
		}
		l.kernelDirectDirectRanges = currentRanges
		l.routeExcludeAddressMap[kernelDirectRuleSetName] = direct
		l.routeExcludeAddressSet = maps.Values(l.routeExcludeAddressMap)
		if len(currentRanges) == 0 {
			// Flushes and routing changes must revoke stale bypasses immediately.
			if l.kernelDirectUpdateTimer != nil {
				l.kernelDirectUpdateTimer.Stop()
				l.kernelDirectUpdateTimer = nil
			}
			l.autoRedirect.UpdateRouteAddressSet()
		} else if kernelDirectRemovesRanges(previousRanges, currentRanges) {
			// Shrinking the DIRECT set (expiry, proxy-wins revocation, mixed
			// add/remove) must take effect immediately: keeping a stale bypass
			// in the kernel set for even the debounce window would route
			// traffic around the proxy. Only pure additions are coalesced.
			if l.kernelDirectUpdateTimer != nil {
				l.kernelDirectUpdateTimer.Stop()
				l.kernelDirectUpdateTimer = nil
			}
			l.autoRedirect.UpdateRouteAddressSet()
		} else if l.kernelDirectUpdateTimer == nil {
			l.kernelDirectUpdateTimer = time.AfterFunc(kernelDirectUpdateDebounce, l.applyKernelDirectSet)
		}
	}
}

// kernelDirectRemovesAddresses reports whether current drops any address that
// was present in previous.
func kernelDirectRemovesAddresses(previous, current *netipx.IPSet) bool {
	return kernelDirectRemovesRanges(previous.Ranges(), current.Ranges())
}

// kernelDirectRemovesRanges reports whether current drops any address that
// was present in previous. Both slices are canonical sorted ranges, so a
// single merge walk answers it in O(ranges) without per-prefix lookups.
func kernelDirectRemovesRanges(previous, current []netipx.IPRange) bool {
	j := 0
	for _, prev := range previous {
		for j < len(current) && current[j].To().Less(prev.From()) {
			j++
		}
		if j == len(current) {
			return true
		}
		cur := current[j]
		if prev.From().Less(cur.From()) || cur.To().Less(prev.To()) {
			return true
		}
	}
	return false
}

func (l *Listener) applyKernelDirectSet() {
	l.ruleUpdateMutex.Lock()
	defer l.ruleUpdateMutex.Unlock()
	l.kernelDirectUpdateTimer = nil
	if l.closed || l.autoRedirect == nil {
		return
	}
	l.autoRedirect.UpdateRouteAddressSet()
}

type toIpCidr interface {
	ToIpCidr() *netipx.IPSet
}

func (l *Listener) updateRule(ruleProvider P.RuleProvider, exclude bool, update bool) {
	l.ruleUpdateMutex.Lock()
	defer l.ruleUpdateMutex.Unlock()
	name := ruleProvider.Name()
	switch rp := ruleProvider.Strategy().(type) {
	case toIpCidr:
		if !exclude {
			ipCidr := rp.ToIpCidr()
			if ipCidr != nil {
				l.routeAddressMap[name] = ipCidr
			} else {
				delete(l.routeAddressMap, name)
			}
			l.routeAddressSet = maps.Values(l.routeAddressMap)
		} else {
			ipCidr := rp.ToIpCidr()
			if ipCidr != nil {
				l.routeExcludeAddressMap[name] = ipCidr
			} else {
				delete(l.routeExcludeAddressMap, name)
			}
			l.routeExcludeAddressSet = maps.Values(l.routeExcludeAddressMap)
		}
	default:
		return
	}
	if update && !l.closed && l.autoRedirect != nil {
		l.autoRedirect.UpdateRouteAddressSet()
	}
}

func (l *Listener) OnReload() {
	if l.autoRedirectOutputMark != 0 {
		dialer.DefaultRoutingMark.CompareAndSwap(0, l.autoRedirectOutputMark)
	}
	if l.cDialerInterfaceFinder != nil {
		dialer.DefaultInterfaceFinder.CompareAndSwap(nil, l.cDialerInterfaceFinder)
	}
}

type cDialerInterfaceFinder struct {
	tunName                 string
	defaultInterfaceMonitor tun.DefaultInterfaceMonitor
}

func (d *cDialerInterfaceFinder) DefaultInterfaceName(destination netip.Addr) string {
	if netInterface, _ := DefaultInterfaceFinder.ByAddr(destination); netInterface != nil {
		return netInterface.Name
	}
	if netInterface := d.defaultInterfaceMonitor.DefaultInterface(); netInterface != nil {
		return netInterface.Name
	}
	return ""
}

func (d *cDialerInterfaceFinder) FindInterfaceName(destination netip.Addr) string {
	if name := d.pickInterfaceName(destination, destination); name != "" {
		return name
	}
	if name := d.pickInterfaceName(netip.IPv4Unspecified(), destination); name != "" {
		return name
	}
	if name := d.pickInterfaceName(netip.IPv6Unspecified(), destination); name != "" {
		return name
	}
	log.Warnln("[TUN] Auto detect interface for %s failed, return '<invalid>' to avoid lookback", destination)
	return "<invalid>"
}

func (d *cDialerInterfaceFinder) pickInterfaceName(query, destination netip.Addr) string {
	name := d.DefaultInterfaceName(query)
	switch {
	case name == d.tunName:
		log.Warnln("[TUN] Auto detect interface for %s get same name with tun", destination)
		return ""
	case name == "" || name == "<nil>":
		log.Warnln("[TUN] Auto detect interface for %s get empty name.", destination)
		return ""
	default:
		if log.Enabled(log.DEBUG) {
			log.Debugln("[TUN] Auto detect interface for %s --> %s", destination, name)
		}
		return name
	}
}

// validateGSOMaxSize rejects non-default gso-max-size values. sing-tun v0.4.29
// hard-codes its GSO segment buffer size at 65536 and exposes no option to
// change it, so accepting another value would silently ignore the knob.
func validateGSOMaxSize(gsoMaxSize uint32) error {
	if gsoMaxSize != 0 && gsoMaxSize != 65536 {
		return fmt.Errorf("gso-max-size %d is not supported: sing-tun uses a fixed 65536-byte GSO size", gsoMaxSize)
	}
	return nil
}

func uidToRange[T constraints.Integer](uidList []T) []ranges.Range[T] {
	return common.Map(uidList, func(uid T) ranges.Range[T] {
		return ranges.NewSingle(uid)
	})
}

func parseRange[T constraints.Integer](uidRanges []ranges.Range[T], rangeList []string, bitSize int) ([]ranges.Range[T], error) {
	for _, uidRange := range rangeList {
		if !strings.Contains(uidRange, ":") {
			return nil, E.New("missing ':' in range: ", uidRange)
		}
		subIndex := strings.Index(uidRange, ":")
		if subIndex == 0 {
			return nil, E.New("missing range start: ", uidRange)
		} else if subIndex == len(uidRange)-1 {
			return nil, E.New("missing range end: ", uidRange)
		}
		var start, end uint64
		var err error
		start, err = strconv.ParseUint(uidRange[:subIndex], 0, bitSize)
		if err != nil {
			return nil, E.Cause(err, "parse range start")
		}
		end, err = strconv.ParseUint(uidRange[subIndex+1:], 0, bitSize)
		if err != nil {
			return nil, E.Cause(err, "parse range end")
		}
		if start > end {
			return nil, E.New("range start is greater than range end: ", uidRange)
		}
		uidRanges = append(uidRanges, ranges.New(T(start), T(end)))
	}
	return uidRanges, nil
}

func (l *Listener) Close() error {
	l.ruleUpdateMutex.Lock()
	l.closed = true
	if l.kernelDirectUpdateTimer != nil {
		l.kernelDirectUpdateTimer.Stop()
		l.kernelDirectUpdateTimer = nil
	}
	l.ruleUpdateMutex.Unlock()
	if l.cancel != nil {
		l.cancel()
	}
	resolver.RemoveSystemDnsBlacklist(l.dnsServerIp...)
	if l.autoRedirectOutputMark != 0 {
		dialer.DefaultRoutingMark.CompareAndSwap(l.autoRedirectOutputMark, 0)
	}
	if l.cDialerInterfaceFinder != nil {
		dialer.DefaultInterfaceFinder.CompareAndSwap(l.cDialerInterfaceFinder, nil)
	}
	return common.Close(
		l.ruleUpdateCallbackCloser,
		l.kernelDirectCloser,
		l.kernelDirectFastPath,
		l.tunStack,
		l.tunIf,
		l.autoRedirect,
		l.defaultInterfaceMonitor,
		l.networkUpdateMonitor,
		l.packageManager,
	)
}

func (l *Listener) Config() LC.Tun {
	return l.options
}

func (l *Listener) Address() string {
	return l.addrStr
}
