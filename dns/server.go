package dns

import (
	"context"
	"net"
	"sync"
	"sync/atomic"

	"github.com/Miku0139oao/aster-core/common/sockopt"
	"github.com/Miku0139oao/aster-core/component/resolver"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"

	D "github.com/miekg/dns"
)

var (
	serverMux sync.Mutex

	address string
	server  = &Server{}

	dnsDefaultTTL uint32 = 600
)

// Server holds the active resolver service for one listener generation. The
// service is swapped atomically so in-flight ServeDNS handlers keep serving
// across a same-address reload without a data race.
type Server struct {
	service   atomic.Pointer[resolver.Service]
	tcpServer *D.Server
	udpServer *D.Server
}

type serverHandler struct {
	*Server
	isUDP bool
}

func (s *Server) getService() resolver.Service {
	if p := s.service.Load(); p != nil {
		return *p
	}
	return nil
}

// ServeDNS implement D.Handler ServeDNS
func (s serverHandler) ServeDNS(w D.ResponseWriter, r *D.Msg) {
	service := s.getService()
	if service == nil {
		m := new(D.Msg)
		m.SetRcode(r, D.RcodeServerFailure)
		// does not matter if this write fails
		w.WriteMsg(m)
		return
	}
	msg, err := service.ServeMsg(context.Background(), r)
	if err != nil {
		m := new(D.Msg)
		m.SetRcode(r, D.RcodeServerFailure)
		// does not matter if this write fails
		w.WriteMsg(m)
		return
	}
	if s.isUDP {
		// RFC 6891: fit the reply into the client's advertised buffer size,
		// setting the TC bit if records must be dropped; 512 when no OPT present
		msg.Truncate(resolver.RequestUDPSize(r))
	}
	msg.Compress = true
	w.WriteMsg(msg)
}

func (s *Server) UDPHandler() D.Handler {
	return serverHandler{Server: s, isUDP: true}
}

func (s *Server) TCPHandler() D.Handler {
	return serverHandler{Server: s, isUDP: false}
}

func (s *Server) SetService(service resolver.Service) {
	if service == nil {
		s.service.Store(nil)
		return
	}
	s.service.Store(&service)
}

// shutdownServer stops ds and ensures its underlying socket is closed even
// when ActivateAndServe has not marked the server started yet: in that state
// D.Server.Shutdown returns an error without closing anything.
func shutdownServer(ds *D.Server) {
	if err := ds.Shutdown(); err == nil {
		return
	}
	if ds.PacketConn != nil {
		_ = ds.PacketConn.Close()
	}
	if ds.Listener != nil {
		_ = ds.Listener.Close()
	}
}

func stopServerLocked() {
	if server.tcpServer != nil {
		shutdownServer(server.tcpServer)
		server.tcpServer = nil
	}

	if server.udpServer != nil {
		shutdownServer(server.udpServer)
		server.udpServer = nil
	}

	server.SetService(nil)
	address = ""
}

func ReCreateServer(addr string, lc C.InboundListenConfig, service resolver.Service) {
	serverMux.Lock()
	defer serverMux.Unlock()

	if addr == address && service != nil {
		server.SetService(service)
		return
	}

	stopServerLocked()

	if addr == "" || lc == nil || service == nil {
		return
	}

	if _, port, err := net.SplitHostPort(addr); err != nil || port == "0" || port == "" {
		return
	}

	address = addr
	s := &Server{}
	s.SetService(service)
	server = s

	if p, err := lc.ListenPacket(context.Background(), "udp", addr); err != nil {
		log.Errorln("Start DNS server(UDP) error: %s", err.Error())
	} else {
		if err := sockopt.UDPReuseaddr(p); err != nil {
			log.Warnln("Failed to Reuse UDP Address: %s", err)
		}
		log.Infoln("DNS server(UDP) listening at: %s", p.LocalAddr().String())
		udpServer := &D.Server{Addr: addr, PacketConn: p, Handler: s.UDPHandler()}
		s.udpServer = udpServer
		go func() {
			_ = udpServer.ActivateAndServe()
		}()
	}

	if l, err := lc.Listen(context.Background(), "tcp", addr); err != nil {
		log.Errorln("Start DNS server(TCP) error: %s", err.Error())
	} else {
		log.Infoln("DNS server(TCP) listening at: %s", l.Addr().String())
		tcpServer := &D.Server{Addr: addr, Listener: l, Handler: s.TCPHandler()}
		s.tcpServer = tcpServer
		go func() {
			_ = tcpServer.ActivateAndServe()
		}()
	}
}
