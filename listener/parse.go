package listener

import (
	"fmt"

	"github.com/Miku0139oao/aster-core/common/structure"
	C "github.com/Miku0139oao/aster-core/constant"
	IN "github.com/Miku0139oao/aster-core/listener/inbound"
)

type parseOption struct {
	onUnusedKey structure.UnusedKeyFunc
}

// ParseOption customizes ParseListener.
type ParseOption func(opt *parseOption)

// WithUnusedKeyReporter reports configuration keys the listener type ignores.
func WithUnusedKeyReporter(report structure.UnusedKeyFunc) ParseOption {
	return func(opt *parseOption) {
		opt.onUnusedKey = report
	}
}

// reportUnusedKey leaves out "type", which ParseListener reads from the mapping
// itself and no option struct declares.
func (o parseOption) reportUnusedKey() structure.UnusedKeyFunc {
	if o.onUnusedKey == nil {
		return nil
	}
	return func(path, key string, known []string) {
		if path == "" && key == "type" {
			return
		}
		o.onUnusedKey(path, key, known)
	}
}

func ParseListener(mapping map[string]any, options ...ParseOption) (C.InboundListener, error) {
	opt := parseOption{}
	for _, o := range options {
		o(&opt)
	}
	decoder := structure.NewDecoder(structure.Option{TagName: "inbound", WeaklyTypedInput: true, KeyReplacer: structure.DefaultKeyReplacer, OnUnusedKey: opt.reportUnusedKey()})
	proxyType, existType := mapping["type"].(string)
	if !existType {
		return nil, fmt.Errorf("missing type")
	}

	var (
		listener C.InboundListener
		err      error
	)
	switch proxyType {
	case "socks":
		socksOption := &IN.SocksOption{UDP: true}
		err = decoder.Decode(mapping, socksOption)
		if err != nil {
			return nil, err
		}
		listener, err = IN.NewSocks(socksOption)
	case "http":
		httpOption := &IN.HTTPOption{}
		err = decoder.Decode(mapping, httpOption)
		if err != nil {
			return nil, err
		}
		listener, err = IN.NewHTTP(httpOption)
	case "tproxy":
		tproxyOption := &IN.TProxyOption{UDP: true}
		err = decoder.Decode(mapping, tproxyOption)
		if err != nil {
			return nil, err
		}
		listener, err = IN.NewTProxy(tproxyOption)
	case "redir":
		redirOption := &IN.RedirOption{}
		err = decoder.Decode(mapping, redirOption)
		if err != nil {
			return nil, err
		}
		listener, err = IN.NewRedir(redirOption)
	case "mixed":
		mixedOption := &IN.MixedOption{UDP: true}
		err = decoder.Decode(mapping, mixedOption)
		if err != nil {
			return nil, err
		}
		listener, err = IN.NewMixed(mixedOption)
	case "tunnel":
		tunnelOption := &IN.TunnelOption{}
		err = decoder.Decode(mapping, tunnelOption)
		if err != nil {
			return nil, err
		}
		listener, err = IN.NewTunnel(tunnelOption)
	case "tun":
		tunOption := &IN.TunOption{
			Stack:     C.TunGvisor,
			DNSHijack: []string{"0.0.0.0:53"}, // default hijack all dns query
			// Match DefaultRawConfig's gVisor memory default so a listener-style
			// TUN does not silently fall back to GOMAXPROCS goroutines per channel.
			ProcessorsPerChannel: 1,
		}
		err = decoder.Decode(mapping, tunOption)
		if err != nil {
			return nil, err
		}
		listener, err = IN.NewTun(tunOption)
	case "shadowsocks":
		shadowsocksOption := &IN.ShadowSocksOption{UDP: true}
		err = decoder.Decode(mapping, shadowsocksOption)
		if err != nil {
			return nil, err
		}
		listener, err = IN.NewShadowSocks(shadowsocksOption)
	case "snell":
		snellOption := &IN.SnellOption{UDP: true}
		err = decoder.Decode(mapping, snellOption)
		if err != nil {
			return nil, err
		}
		listener, err = IN.NewSnell(snellOption)
	case "vmess":
		vmessOption := &IN.VmessOption{}
		err = decoder.Decode(mapping, vmessOption)
		if err != nil {
			return nil, err
		}
		listener, err = IN.NewVmess(vmessOption)
	case "vless":
		vlessOption := &IN.VlessOption{}
		err = decoder.Decode(mapping, vlessOption)
		if err != nil {
			return nil, err
		}
		listener, err = IN.NewVless(vlessOption)
	case "trojan":
		trojanOption := &IN.TrojanOption{}
		err = decoder.Decode(mapping, trojanOption)
		if err != nil {
			return nil, err
		}
		listener, err = IN.NewTrojan(trojanOption)
	case "hysteria2":
		hysteria2Option := &IN.Hysteria2Option{}
		err = decoder.Decode(mapping, hysteria2Option)
		if err != nil {
			return nil, err
		}
		listener, err = IN.NewHysteria2(hysteria2Option)
	case "hysteria2-realm":
		hysteria2RealmOption := IN.DefaultHysteria2RealmServerOption()
		err = decoder.Decode(mapping, hysteria2RealmOption)
		if err != nil {
			return nil, err
		}
		listener, err = IN.NewHysteria2RealmServer(hysteria2RealmOption)
	case "tuic":
		tuicOption := &IN.TuicOption{
			MaxIdleTime:           15000,
			AuthenticationTimeout: 1000,
			ALPN:                  []string{"h3"},
			MaxUdpRelayPacketSize: 1500,
			CongestionController:  "bbr",
		}
		err = decoder.Decode(mapping, tuicOption)
		if err != nil {
			return nil, err
		}
		listener, err = IN.NewTuic(tuicOption)
	case "shadowquic":
		shadowQuicOption := &IN.ShadowQuicOption{
			MaxIdleTime:          30000,
			ALPN:                 []string{"h3"},
			MaxDatagramFrameSize: 1400,
			CongestionController: "bbr",
			ZeroRTT:              true,
		}
		err = decoder.Decode(mapping, shadowQuicOption)
		if err != nil {
			return nil, err
		}
		listener, err = IN.NewShadowQuic(shadowQuicOption)
	case "anytls":
		anytlsOption := &IN.AnyTLSOption{}
		err = decoder.Decode(mapping, anytlsOption)
		if err != nil {
			return nil, err
		}
		listener, err = IN.NewAnyTLS(anytlsOption)
	case "mieru":
		mieruOption := &IN.MieruOption{}
		err = decoder.Decode(mapping, mieruOption)
		if err != nil {
			return nil, err
		}
		listener, err = IN.NewMieru(mieruOption)
	case "sudoku":
		sudokuOption := &IN.SudokuOption{}
		err = decoder.Decode(mapping, sudokuOption)
		if err != nil {
			return nil, err
		}
		listener, err = IN.NewSudoku(sudokuOption)
	case "trusttunnel":
		trusttunnelOption := &IN.TrustTunnelOption{}
		err = decoder.Decode(mapping, trusttunnelOption)
		if err != nil {
			return nil, err
		}
		listener, err = IN.NewTrustTunnel(trusttunnelOption)
	default:
		return nil, fmt.Errorf("unsupport proxy type: %s", proxyType)
	}
	return listener, err
}
