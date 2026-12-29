package inbound

import (
	"errors"
	"strings"
	"sync"

	C "github.com/Miku0139oao/aster-core/constant"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/listener/sing_shadowsocks"
	"github.com/Miku0139oao/aster-core/log"
)

type ShadowSocksOption struct {
	BaseOption
	Password   string            `inbound:"password,omitempty"`
	Users      map[string]string `inbound:"users,omitempty"`
	Cipher     string            `inbound:"cipher"`
	UDP        bool              `inbound:"udp,omitempty"`
	MuxOption  MuxOption         `inbound:"mux-option,omitempty"`
	ShadowTLS  ShadowTLS         `inbound:"shadow-tls,omitempty"`
	ResTLS     ResTLS            `inbound:"res-tls,omitempty"`
	JLSConfig  JLSConfig         `inbound:"jls-config,omitempty"`
	KcpTun     KcpTun            `inbound:"kcp-tun,omitempty"`
	SimpleObfs SimpleObfs        `inbound:"simple-obfs,omitempty"`
}

type SimpleObfs struct {
	Enable bool   `inbound:"enable,omitempty"`
	Mode   string `inbound:"mode,omitempty"`
}

func (o SimpleObfs) Build() LC.SimpleObfs {
	return LC.SimpleObfs{
		Enable: o.Enable,
		Mode:   o.Mode,
	}
}

func (o ShadowSocksOption) Equal(config C.InboundConfig) bool {
	return optionToString(o) == optionToString(config)
}

type ShadowSocks struct {
	*Base
	config *ShadowSocksOption
	l      C.MultiAddrListener
	ss     LC.ShadowsocksServer
	mu     sync.Mutex
}

func NewShadowSocks(options *ShadowSocksOption) (*ShadowSocks, error) {
	base, err := NewBase(&options.BaseOption)
	if err != nil {
		return nil, err
	}
	// cipher "none" carries no key at all, so it is the one method allowed to
	// have neither a password nor users.
	if options.Password == "" && len(options.Users) == 0 && !strings.EqualFold(options.Cipher, "none") {
		return nil, errors.New("shadowsocks: missing password")
	}
	return &ShadowSocks{
		Base:   base,
		config: options,
		ss: LC.ShadowsocksServer{
			Enable:     true,
			Listen:     base.RawAddress(),
			Password:   options.Password,
			Users:      options.Users,
			Cipher:     options.Cipher,
			Udp:        options.UDP,
			MuxOption:  options.MuxOption.Build(),
			ShadowTLS:  options.ShadowTLS.Build(),
			ResTLS:     options.ResTLS.Build(),
			JLSConfig:  options.JLSConfig.Build(),
			KcpTun:     options.KcpTun.Build(),
			SimpleObfs: options.SimpleObfs.Build(),
		},
	}, nil
}

// Config implements constant.InboundListener
func (s *ShadowSocks) Config() C.InboundConfig {
	return s.config
}

// Address implements constant.InboundListener
func (s *ShadowSocks) Address() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addressLocked()
}

func (s *ShadowSocks) addressLocked() string {
	var addrList []string
	if s.l != nil {
		for _, addr := range s.l.AddrList() {
			addrList = append(addrList, addr.String())
		}
	}
	return strings.Join(addrList, ",")
}

// Listen implements constant.InboundListener
func (s *ShadowSocks) Listen(tunnel C.Tunnel) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, err := sing_shadowsocks.New(s.ss, s.ListenConfig(), tunnel, s.Additions()...)
	if err != nil {
		return err
	}
	s.l = l
	log.Infoln("ShadowSocks[%s] proxy listening at: %s", s.Name(), s.addressLocked())
	return nil
}

// Close implements constant.InboundListener
func (s *ShadowSocks) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.l
	s.l = nil
	if l == nil {
		return nil
	}
	return l.Close()
}

var _ C.InboundListener = (*ShadowSocks)(nil)
