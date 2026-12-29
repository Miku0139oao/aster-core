package inbound

import (
	"strings"
	"sync"

	C "github.com/Miku0139oao/aster-core/constant"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/listener/trusttunnel"
	"github.com/Miku0139oao/aster-core/log"
)

type TrustTunnelOption struct {
	BaseOption
	Users                AuthUsers `inbound:"users,omitempty"`
	Certificate          string    `inbound:"certificate"`
	PrivateKey           string    `inbound:"private-key"`
	ClientAuthType       string    `inbound:"client-auth-type,omitempty"`
	ClientAuthCert       string    `inbound:"client-auth-cert,omitempty"`
	EchKey               string    `inbound:"ech-key,omitempty"`
	Network              []string  `inbound:"network,omitempty"`
	CongestionController string    `inbound:"congestion-controller,omitempty"`
	CWND                 int       `inbound:"cwnd,omitempty"`
	BBRProfile           string    `inbound:"bbr-profile,omitempty"`
}

func (o TrustTunnelOption) Equal(config C.InboundConfig) bool {
	return optionToString(o) == optionToString(config)
}

type TrustTunnel struct {
	*Base
	config *TrustTunnelOption
	l      C.MultiAddrListener
	vs     LC.TrustTunnelServer
	mu     sync.Mutex
}

func NewTrustTunnel(options *TrustTunnelOption) (*TrustTunnel, error) {
	base, err := NewBase(&options.BaseOption)
	if err != nil {
		return nil, err
	}
	users := make(map[string]string)
	for _, user := range options.Users {
		users[user.Username] = user.Password
	}
	return &TrustTunnel{
		Base:   base,
		config: options,
		vs: LC.TrustTunnelServer{
			Enable:               true,
			Listen:               base.RawAddress(),
			Users:                users,
			Certificate:          options.Certificate,
			PrivateKey:           options.PrivateKey,
			ClientAuthType:       options.ClientAuthType,
			ClientAuthCert:       options.ClientAuthCert,
			EchKey:               options.EchKey,
			Network:              options.Network,
			CongestionController: options.CongestionController,
			CWND:                 options.CWND,
			BBRProfile:           options.BBRProfile,
		},
	}, nil
}

// Config implements constant.InboundListener
func (v *TrustTunnel) Config() C.InboundConfig {
	return v.config
}

// Address implements constant.InboundListener
func (v *TrustTunnel) Address() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.addressLocked()
}

func (v *TrustTunnel) addressLocked() string {
	var addrList []string
	if v.l != nil {
		for _, addr := range v.l.AddrList() {
			addrList = append(addrList, addr.String())
		}
	}
	return strings.Join(addrList, ",")
}

// Listen implements constant.InboundListener
func (v *TrustTunnel) Listen(tunnel C.Tunnel) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	l, err := trusttunnel.New(v.vs, v.ListenConfig(), tunnel, v.Additions()...)
	if err != nil {
		return err
	}
	v.l = l
	log.Infoln("TrustTunnel[%s] proxy listening at: %s", v.Name(), v.addressLocked())
	return nil
}

// Close implements constant.InboundListener
func (v *TrustTunnel) Close() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	l := v.l
	v.l = nil
	if l == nil {
		return nil
	}
	return l.Close()
}

var _ C.InboundListener = (*TrustTunnel)(nil)
