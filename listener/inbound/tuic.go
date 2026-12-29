package inbound

import (
	"strings"
	"sync"

	C "github.com/Miku0139oao/aster-core/constant"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/listener/tuic"
	"github.com/Miku0139oao/aster-core/log"
)

type TuicOption struct {
	BaseOption
	Token                 []string          `inbound:"token,omitempty"`
	Users                 map[string]string `inbound:"users,omitempty"`
	Certificate           string            `inbound:"certificate"`
	PrivateKey            string            `inbound:"private-key"`
	ClientAuthType        string            `inbound:"client-auth-type,omitempty"`
	ClientAuthCert        string            `inbound:"client-auth-cert,omitempty"`
	EchKey                string            `inbound:"ech-key,omitempty"`
	CongestionController  string            `inbound:"congestion-controller,omitempty"`
	MaxIdleTime           int               `inbound:"max-idle-time,omitempty"`
	AuthenticationTimeout int               `inbound:"authentication-timeout,omitempty"`
	ALPN                  []string          `inbound:"alpn,omitempty"`
	MaxUdpRelayPacketSize int               `inbound:"max-udp-relay-packet-size,omitempty"`
	CWND                  int               `inbound:"cwnd,omitempty"`
	BBRProfile            string            `inbound:"bbr-profile,omitempty"`
	MuxOption             MuxOption         `inbound:"mux-option,omitempty"`
}

func (o TuicOption) Equal(config C.InboundConfig) bool {
	return optionToString(o) == optionToString(config)
}

type Tuic struct {
	*Base
	config *TuicOption
	l      *tuic.Listener
	ts     LC.TuicServer
	mu     sync.Mutex
}

func NewTuic(options *TuicOption) (*Tuic, error) {
	base, err := NewBase(&options.BaseOption)
	if err != nil {
		return nil, err
	}
	return &Tuic{
		Base:   base,
		config: options,
		ts: LC.TuicServer{
			Enable:                true,
			Listen:                base.RawAddress(),
			Token:                 options.Token,
			Users:                 options.Users,
			Certificate:           options.Certificate,
			PrivateKey:            options.PrivateKey,
			ClientAuthType:        options.ClientAuthType,
			ClientAuthCert:        options.ClientAuthCert,
			EchKey:                options.EchKey,
			CongestionController:  options.CongestionController,
			MaxIdleTime:           options.MaxIdleTime,
			AuthenticationTimeout: options.AuthenticationTimeout,
			ALPN:                  options.ALPN,
			MaxUdpRelayPacketSize: options.MaxUdpRelayPacketSize,
			CWND:                  options.CWND,
			BBRProfile:            options.BBRProfile,
			MuxOption:             options.MuxOption.Build(),
		},
	}, nil
}

// Config implements constant.InboundListener
func (t *Tuic) Config() C.InboundConfig {
	return t.config
}

// Address implements constant.InboundListener
func (t *Tuic) Address() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.addressLocked()
}

func (t *Tuic) addressLocked() string {
	var addrList []string
	if t.l != nil {
		for _, addr := range t.l.AddrList() {
			addrList = append(addrList, addr.String())
		}
	}
	return strings.Join(addrList, ",")
}

// Listen implements constant.InboundListener
func (t *Tuic) Listen(tunnel C.Tunnel) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	var err error
	t.l, err = tuic.New(t.ts, t.ListenConfig(), tunnel, t.Additions()...)
	if err != nil {
		return err
	}
	log.Infoln("Tuic[%s] proxy listening at: %s", t.Name(), t.addressLocked())
	return nil
}

// Close implements constant.InboundListener
func (t *Tuic) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	l := t.l
	t.l = nil
	if l == nil {
		return nil
	}
	return l.Close()
}

var _ C.InboundListener = (*Tuic)(nil)
