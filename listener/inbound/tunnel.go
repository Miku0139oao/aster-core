package inbound

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	C "github.com/Miku0139oao/aster-core/constant"
	LT "github.com/Miku0139oao/aster-core/listener/tunnel"
	"github.com/Miku0139oao/aster-core/log"
)

type TunnelOption struct {
	BaseOption
	Network []string `inbound:"network"`
	Target  string   `inbound:"target"`
}

func (o TunnelOption) Equal(config C.InboundConfig) bool {
	return optionToString(o) == optionToString(config)
}

type Tunnel struct {
	*Base
	config *TunnelOption
	ttl    []*LT.Listener
	tul    []*LT.PacketConn
	mu     sync.Mutex
}

func NewTunnel(options *TunnelOption) (*Tunnel, error) {
	base, err := NewBase(&options.BaseOption)
	if err != nil {
		return nil, err
	}
	return &Tunnel{
		Base:   base,
		config: options,
	}, nil
}

// Config implements constant.InboundListener
func (t *Tunnel) Config() C.InboundConfig {
	return t.config
}

// Close implements constant.InboundListener
func (t *Tunnel) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	tcpListeners, udpListeners := t.ttl, t.tul
	t.ttl, t.tul = nil, nil
	return closeTunnelListeners(tcpListeners, udpListeners)
}

func closeTunnelListeners(tcpListeners []*LT.Listener, udpListeners []*LT.PacketConn) error {
	var errs []error
	for _, l := range tcpListeners {
		err := l.Close()
		if err != nil {
			errs = append(errs, fmt.Errorf("close tcp listener %s err: %w", l.Address(), err))
		}
	}
	for _, l := range udpListeners {
		err := l.Close()
		if err != nil {
			errs = append(errs, fmt.Errorf("close udp listener %s err: %w", l.Address(), err))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// Address implements constant.InboundListener
func (t *Tunnel) Address() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.addressLocked()
}

func (t *Tunnel) addressLocked() string {
	var addrList []string
	for _, l := range t.ttl {
		addrList = append(addrList, "tcp://"+l.Address())
	}
	for _, l := range t.tul {
		addrList = append(addrList, "udp://"+l.Address())
	}
	return strings.Join(addrList, ",")
}

// Listen implements constant.InboundListener
func (t *Tunnel) Listen(tunnel C.Tunnel) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	lc := t.ListenConfig()
	var tcpListeners []*LT.Listener
	var udpListeners []*LT.PacketConn
	for _, addr := range strings.Split(t.RawAddress(), ",") {
		for _, network := range t.config.Network {
			switch network {
			case "tcp":
				ttl, err := LT.New(addr, t.config.Target, t.config.SpecialProxy, lc, tunnel, t.Additions()...)
				if err != nil {
					return errors.Join(err, closeTunnelListeners(tcpListeners, udpListeners))
				}
				tcpListeners = append(tcpListeners, ttl)
			case "udp":
				tul, err := LT.NewUDP(addr, t.config.Target, t.config.SpecialProxy, lc, tunnel, t.Additions()...)
				if err != nil {
					return errors.Join(err, closeTunnelListeners(tcpListeners, udpListeners))
				}
				udpListeners = append(udpListeners, tul)
			default:
				log.Warnln("unknown network type: %s, passed", network)
				continue
			}
		}
	}
	t.ttl = tcpListeners
	t.tul = udpListeners
	log.Infoln("Tunnel[%s](%s)proxy listening at: %s", t.Name(), t.config.Target, t.addressLocked())
	return nil
}

var _ C.InboundListener = (*Tunnel)(nil)
