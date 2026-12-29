package inbound

import (
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	mierucommon "github.com/enfein/mieru/v3/apis/common"
	mierumodel "github.com/enfein/mieru/v3/apis/model"
	mieruserver "github.com/enfein/mieru/v3/apis/server"
	mierutp "github.com/enfein/mieru/v3/apis/trafficpattern"
	"github.com/enfein/mieru/v3/pkg/appctl/appctlcommon"
	mierucommonpkg "github.com/enfein/mieru/v3/pkg/common"
	"github.com/enfein/mieru/v3/pkg/protocol"
)

// mieruSocks5RequestTimeout matches the read timeout used by mieru's own
// server implementation while reading the client SOCKS5 request.
const mieruSocks5RequestTimeout = 10 * time.Second

// mieruServer drives a mieru protocol.Mux directly instead of using
// apis/server.Server.Accept. Upstream Accept reads the SOCKS5 request inline
// and, when that read fails, returns an error without closing the connection,
// leaking the socket. Owning the mux lets the accept worker close rejected
// connections and keeps the blocked read off any shared goroutine.
type mieruServer struct {
	config  *mieruserver.ServerConfig
	mu      sync.Mutex
	mux     *protocol.Mux
	running atomic.Bool
}

// newMieruServer reuses mieru's config validation through Server.Store and
// keeps the validated config for Start.
func newMieruServer(config *mieruserver.ServerConfig) (*mieruServer, error) {
	if err := mieruserver.NewServer().Store(config); err != nil {
		return nil, err
	}
	return &mieruServer{config: config}, nil
}

func (s *mieruServer) IsRunning() bool {
	return s.running.Load()
}

// Start mirrors mieru's apis/server.Server.Start setup on an owned mux.
func (s *mieruServer) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mux != nil {
		return fmt.Errorf("mieru server is already running")
	}
	pbConfig := s.config.Config
	tcpIdleTimeout, err := appctlcommon.ParseServerTCPIdleTimeout(pbConfig.GetAdvancedSettings().GetTcpIdleTimeout())
	if err != nil {
		return err
	}
	trafficPattern, err := mierutp.NewConfig(pbConfig.TrafficPattern)
	if err != nil {
		return err
	}
	mtu := mierucommonpkg.DefaultMTU
	if pbConfig.GetMtu() != 0 {
		mtu = int(pbConfig.GetMtu())
	}
	endpoints, err := appctlcommon.AddrPortToUnderlayProperties(pbConfig.GetListenIPAddress(), pbConfig.GetPortBindings(), mtu)
	if err != nil {
		return err
	}
	mux := protocol.NewMux(false)
	if s.config.StreamListenerFactory != nil {
		mux.SetStreamListenerFactory(s.config.StreamListenerFactory)
	}
	if s.config.PacketListenerFactory != nil {
		mux.SetPacketListenerFactory(s.config.PacketListenerFactory)
	}
	mux.SetTrafficPattern(trafficPattern).
		SetServerUsers(appctlcommon.UserListToMap(pbConfig.GetUsers())).
		SetServerUserHintIsMandatory(pbConfig.GetAdvancedSettings().GetUserHintIsMandatory()).
		SetServerTCPIdleTimeout(tcpIdleTimeout).
		SetEndpoints(endpoints)
	if err := mux.Start(); err != nil {
		return err
	}
	s.mux = mux
	s.running.Store(true)
	return nil
}

func (s *mieruServer) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running.Store(false)
	mux := s.mux
	s.mux = nil
	if mux == nil {
		return nil
	}
	return mux.Close()
}

// Accept accepts one mieru connection and reads its SOCKS5 request. Unlike the
// upstream implementation, the connection is closed when the request read
// fails so malformed or stalled clients do not leak sockets.
func (s *mieruServer) Accept() (net.Conn, *mierumodel.Request, error) {
	s.mu.Lock()
	mux := s.mux
	s.mu.Unlock()
	if mux == nil {
		return nil, nil, io.ErrClosedPipe
	}
	conn, err := mux.Accept()
	if err != nil {
		return nil, nil, err
	}
	if _, ok := conn.(mierucommon.UserContext); !ok {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("internal error: connection doesn't implement UserContext interface")
	}
	mierucommonpkg.SetReadTimeout(conn, mieruSocks5RequestTimeout)
	req := &mierumodel.Request{}
	err = req.ReadFromSocks5(conn)
	mierucommonpkg.SetReadTimeout(conn, 0)
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, req, nil
}
