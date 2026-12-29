package inbound

import (
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	"github.com/Miku0139oao/aster-core/common/utils"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/listener/mieru"
	"github.com/Miku0139oao/aster-core/log"

	mieruserver "github.com/enfein/mieru/v3/apis/server"
	mierutp "github.com/enfein/mieru/v3/apis/trafficpattern"
	mierupb "github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	"google.golang.org/protobuf/proto"
)

// mieruAcceptWorkers bounds the number of concurrent SOCKS5 request reads so a
// single stalled client cannot block other incoming connections.
const mieruAcceptWorkers = 8

type Mieru struct {
	*Base
	option *MieruOption
	server *mieruServer
	stop   chan struct{}
	mu     sync.Mutex
}

type MieruOption struct {
	BaseOption
	Transport            string            `inbound:"transport"`
	Users                map[string]string `inbound:"users"`
	TrafficPattern       string            `inbound:"traffic-pattern,omitempty"`
	UserHintIsMandatory  bool              `inbound:"user-hint-is-mandatory,omitempty"` // accepted for old configurations, has no effect
	TCPIdleTimeoutSecond int               `inbound:"tcp-idle-timeout,omitempty"`
}

func NewMieru(option *MieruOption) (*Mieru, error) {
	base, err := NewBase(&option.BaseOption)
	if err != nil {
		return nil, err
	}

	config, err := buildMieruServerConfig(option, base.ports)
	if err != nil {
		return nil, fmt.Errorf("failed to build mieru server config: %w", err)
	}
	s, err := newMieruServer(config)
	if err != nil {
		return nil, fmt.Errorf("failed to store mieru server config: %w", err)
	}
	if option.UserHintIsMandatory {
		log.Warnln("Mieru[%s] user-hint-is-mandatory is ignored: mieru no longer has this option and always requires the user hint", base.Name())
	}
	// Server is started lazily when Listen() is called for the first time.
	return &Mieru{
		Base:   base,
		option: option,
		server: s,
	}, nil
}

func (m *Mieru) Config() C.InboundConfig {
	return m.option
}

func (m *Mieru) Listen(tunnel C.Tunnel) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.server.IsRunning() {
		if err := m.server.Start(); err != nil {
			return fmt.Errorf("failed to start mieru server: %w", err)
		}
	}

	additions := m.config.Additions()
	if len(additions) == 0 {
		additions = []inbound.Addition{
			inbound.WithInName("DEFAULT-MIERU"),
			inbound.WithSpecialRules(""),
		}
	}

	if m.stop == nil {
		stop := make(chan struct{})
		m.stop = stop
		for i := 0; i < mieruAcceptWorkers; i++ {
			go m.acceptLoop(stop, tunnel, additions)
		}
	}
	log.Infoln("Mieru[%s] proxy listening at: %s", m.Name(), m.Address())
	return nil
}

func (m *Mieru) acceptLoop(stop <-chan struct{}, tunnel C.Tunnel, additions []inbound.Addition) {
	for {
		select {
		case <-stop:
			return
		default:
		}
		c, req, err := m.server.Accept()
		if err != nil {
			select {
			case <-stop:
				return
			default:
			}
			if !m.server.IsRunning() {
				return
			}
			// Avoid a hot loop if the mux is persistently failing while the
			// server still reports as running.
			time.Sleep(10 * time.Millisecond)
			continue
		}
		go mieru.Handle(c, tunnel, req, additions...)
	}
}

func (m *Mieru) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.stop != nil {
		close(m.stop)
		m.stop = nil
	}
	if m.server.IsRunning() {
		return m.server.Stop()
	}

	return nil
}

var _ C.InboundListener = (*Mieru)(nil)

func (o MieruOption) Equal(config C.InboundConfig) bool {
	return optionToString(o) == optionToString(config)
}

func buildMieruServerConfig(option *MieruOption, ports utils.IntRanges[uint16]) (*mieruserver.ServerConfig, error) {
	if err := validateMieruOption(option); err != nil {
		return nil, fmt.Errorf("failed to validate mieru option: %w", err)
	}
	if len(ports) == 0 {
		return nil, fmt.Errorf("port is not set")
	}

	var transportProtocol *mierupb.TransportProtocol
	switch option.Transport {
	case "TCP":
		transportProtocol = mierupb.TransportProtocol_TCP.Enum()
	case "UDP":
		transportProtocol = mierupb.TransportProtocol_UDP.Enum()
	}
	var portBindings []*mierupb.PortBinding
	for _, portRange := range ports {
		if portRange.Start() == portRange.End() {
			portBindings = append(portBindings, &mierupb.PortBinding{
				Port:     proto.Int32(int32(portRange.Start())),
				Protocol: transportProtocol,
			})
		} else {
			portBindings = append(portBindings, &mierupb.PortBinding{
				PortRange: proto.String(fmt.Sprintf("%d-%d", portRange.Start(), portRange.End())),
				Protocol:  transportProtocol,
			})
		}
	}
	var users []*mierupb.User
	for username, password := range option.Users {
		users = append(users, &mierupb.User{
			Name:     proto.String(username),
			Password: proto.String(password),
		})
	}
	var trafficPattern *mierupb.TrafficPattern
	trafficPattern, _ = mierutp.Decode(option.TrafficPattern)
	var advancedSettings *mierupb.ServerAdvancedSettings
	if option.TCPIdleTimeoutSecond != 0 {
		advancedSettings = &mierupb.ServerAdvancedSettings{
			TcpIdleTimeout: proto.String(strconv.Itoa(option.TCPIdleTimeoutSecond) + "s"),
		}
	}
	lc := option.ListenConfig()
	return &mieruserver.ServerConfig{
		Config: &mierupb.ServerConfig{
			// mieru listens on 0.0.0.0 unless a listen IP address is provided.
			ListenIPAddress:  proto.String(option.Listen),
			PortBindings:     portBindings,
			Users:            users,
			TrafficPattern:   trafficPattern,
			AdvancedSettings: advancedSettings,
		},
		StreamListenerFactory: lc,
		PacketListenerFactory: lc,
	}, nil
}

func validateMieruOption(option *MieruOption) error {
	if option.Transport != "TCP" && option.Transport != "UDP" {
		return fmt.Errorf("transport must be TCP or UDP")
	}
	if len(option.Users) == 0 {
		return fmt.Errorf("users is empty")
	}
	for username, password := range option.Users {
		if username == "" {
			return fmt.Errorf("username is empty")
		}
		if password == "" {
			return fmt.Errorf("password is empty")
		}
	}
	if option.TrafficPattern != "" {
		trafficPattern, err := mierutp.Decode(option.TrafficPattern)
		if err != nil {
			return fmt.Errorf("failed to decode traffic pattern %q: %w", option.TrafficPattern, err)
		}
		if err := mierutp.Validate(trafficPattern); err != nil {
			return fmt.Errorf("invalid traffic pattern %q: %w", option.TrafficPattern, err)
		}
	}
	if option.TCPIdleTimeoutSecond != 0 && option.TCPIdleTimeoutSecond < 60 {
		return fmt.Errorf("invalid TCP idle timeout: minimum supported value is 60")
	}
	return nil
}
