package inbound

import (
	"fmt"
	"strings"
	"sync"

	C "github.com/Miku0139oao/aster-core/constant"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/listener/snell"
	"github.com/Miku0139oao/aster-core/log"
)

type SnellOption struct {
	BaseOption
	Psk       string          `inbound:"psk"`
	Version   int             `inbound:"version,omitempty"`
	Mode      string          `inbound:"mode,omitempty"` // v6 only: default / unshaped / unsafe-raw
	UDP       bool            `inbound:"udp,omitempty"`
	ObfsOpts  SnellObfsOption `inbound:"obfs-opts,omitempty"`
	ShadowTLS ShadowTLS       `inbound:"shadow-tls,omitempty"`
	ResTLS    ResTLS          `inbound:"res-tls,omitempty"`
	JLSConfig JLSConfig       `inbound:"jls-config,omitempty"`
}

func (o SnellOption) Equal(config C.InboundConfig) bool {
	return optionToString(o) == optionToString(config)
}

type SnellObfsOption struct {
	Mode string `inbound:"mode,omitempty"`
	Host string `inbound:"host,omitempty"`
}

type Snell struct {
	*Base
	config *SnellOption
	l      C.MultiAddrListener
	snell  LC.SnellServer
	mu     sync.Mutex
}

func NewSnell(options *SnellOption) (*Snell, error) {
	base, err := NewBase(&options.BaseOption)
	if err != nil {
		return nil, err
	}
	if options.Version == 0 {
		options.Version = 4
	}
	if options.Version < 1 || options.Version > 6 {
		return nil, fmt.Errorf("snell inbound version %d is not supported", options.Version)
	}

	return &Snell{
		Base:   base,
		config: options,
		snell: LC.SnellServer{
			Listen:    base.RawAddress(),
			Psk:       options.Psk,
			Version:   options.Version,
			Mode:      options.Mode,
			UDP:       options.UDP,
			ObfsMode:  options.ObfsOpts.Mode,
			ObfsHost:  options.ObfsOpts.Host,
			ShadowTLS: options.ShadowTLS.Build(),
			ResTLS:    options.ResTLS.Build(),
			JLSConfig: options.JLSConfig.Build(),
		},
	}, nil
}

func (s *Snell) Config() C.InboundConfig {
	return s.config
}

func (s *Snell) Address() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addressLocked()
}

func (s *Snell) addressLocked() string {
	var addrList []string
	if s.l != nil {
		for _, addr := range s.l.AddrList() {
			addrList = append(addrList, addr.String())
		}
	}
	return strings.Join(addrList, ",")
}

func (s *Snell) Listen(tunnel C.Tunnel) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, err := snell.New(s.snell, s.ListenConfig(), tunnel, s.Additions()...)
	if err != nil {
		return err
	}
	s.l = l
	log.Infoln("Snell[%s] inbound listening at: %s", s.Name(), s.addressLocked())
	return nil
}

func (s *Snell) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.l
	s.l = nil
	if l == nil {
		return nil
	}
	return l.Close()
}

var _ C.InboundListener = (*Snell)(nil)
