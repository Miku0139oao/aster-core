package trusttunnel

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/common/httputils"
	N "github.com/Miku0139oao/aster-core/common/net"

	"github.com/metacubex/http"
	"github.com/metacubex/quic-go/http3"
	"github.com/metacubex/sing/common/auth"
	"github.com/metacubex/sing/common/buf"
	"github.com/metacubex/sing/common/bufio"
	E "github.com/metacubex/sing/common/exceptions"
	"github.com/metacubex/sing/common/logger"
	M "github.com/metacubex/sing/common/metadata"
	"github.com/metacubex/sing/common/network"
	"github.com/metacubex/tls"
)

type Handler interface {
	network.TCPConnectionHandler
	network.UDPConnectionHandler
}

type ICMPHandler interface {
	NewICMPConnection(ctx context.Context, conn *IcmpConn)
}

type ServiceOptions struct {
	Ctx                   context.Context
	Logger                logger.ContextLogger
	Handler               Handler
	ICMPHandler           ICMPHandler
	QUICCongestionControl string
	QUICCwnd              int
	QUICBBRProfile        string
}

type Service struct {
	ctx                   context.Context
	logger                logger.ContextLogger
	users                 map[string]string
	handler               Handler
	icmpHandler           ICMPHandler
	quicCongestionControl string
	quicCwnd              int
	quicBBRProfile        string
	handshakeTimeout      time.Duration // how long a TCP connection may stay unauthenticated
	httpServer            *http.Server
	h3Server              *http3.Server
	tcpListener           net.Listener
	tlsListener           net.Listener
	udpConn               net.PacketConn
}

func NewService(options ServiceOptions) *Service {
	return &Service{
		ctx:                   options.Ctx,
		logger:                options.Logger,
		handler:               options.Handler,
		icmpHandler:           options.ICMPHandler,
		quicCongestionControl: options.QUICCongestionControl,
		quicCwnd:              options.QUICCwnd,
		quicBBRProfile:        options.QUICBBRProfile,
		handshakeTimeout:      N.HandshakeTimeout,
	}
}

func (s *Service) Start(tcpListener net.Listener, udpConn net.PacketConn, tlsConfig *tls.Config) error {
	s.tcpListener = tcpListener
	s.udpConn = udpConn
	if tcpListener != nil {
		protocols := new(http.Protocols)
		protocols.SetHTTP1(true)
		protocols.SetHTTP2(true)
		// Enable HTTP/2 support unconditionally on the server.
		//
		// Note that this usage is limited to our own net/http fork
		// The standard library also needs to mask the tls.Conn type for the conn returned by the Listener.
		// see: https://github.com/golang/go/issues/79293#issuecomment-4426393534
		protocols.SetUnencryptedHTTP2(true)
		// Do not add a ReadTimeout or WriteTimeout: one request carries a whole
		// tunnelled session.
		s.httpServer = &http.Server{
			Handler:           s,
			ReadHeaderTimeout: N.ReadHeaderTimeout,
			IdleTimeout:       DefaultSessionTimeout,
			BaseContext: func(net.Listener) context.Context {
				return s.ctx
			},
			ConnContext: N.HandshakeConnContext(s.handshakeTimeout, nil),
			Protocols:   protocols,
		}
		listener := tcpListener
		if tlsConfig != nil {
			listener = tls.NewListener(listener, tlsConfig)
			s.tlsListener = listener
		}
		httpServer := s.httpServer
		go func() {
			sErr := httpServer.Serve(listener)
			if sErr != nil && !errors.Is(sErr, http.ErrServerClosed) {
				s.logger.ErrorContext(s.ctx, "HTTP server close: ", sErr)
			}
		}()
	}
	if udpConn != nil {
		err := s.configHTTP3Server(tlsConfig, udpConn)
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) UpdateUsers(users map[string]string) {
	s.users = users
}

func (s *Service) Close() error {
	httpServer := s.httpServer
	h3Server := s.h3Server
	tcpListener := s.tcpListener
	tlsListener := s.tlsListener
	udpConn := s.udpConn
	s.httpServer = nil
	s.h3Server = nil
	s.tcpListener = nil
	s.tlsListener = nil
	s.udpConn = nil

	var shutdownErr error
	var forceCloseErr error
	if httpServer != nil {
		const shutdownTimeout = 5 * time.Second
		ctx, cancel := context.WithTimeout(s.ctx, shutdownTimeout)
		shutdownErr = httpServer.Shutdown(ctx)
		cancel()
		if errors.Is(shutdownErr, http.ErrServerClosed) || errors.Is(shutdownErr, net.ErrClosed) {
			shutdownErr = nil
		} else if shutdownErr != nil {
			forceCloseErr = httpServer.Close()
			if errors.Is(forceCloseErr, http.ErrServerClosed) || errors.Is(forceCloseErr, net.ErrClosed) {
				forceCloseErr = nil
			}
		}
	} else if tlsListener != nil {
		forceCloseErr = tlsListener.Close()
	} else if tcpListener != nil {
		forceCloseErr = tcpListener.Close()
	}
	if errors.Is(forceCloseErr, net.ErrClosed) {
		forceCloseErr = nil
	}
	var tcpCloseErr error
	if tcpListener != nil {
		tcpCloseErr = tcpListener.Close()
		if errors.Is(tcpCloseErr, net.ErrClosed) {
			tcpCloseErr = nil
		}
	}

	var h3CloseErr error
	if h3Server != nil {
		h3CloseErr = h3Server.Close()
		if errors.Is(h3CloseErr, http.ErrServerClosed) || errors.Is(h3CloseErr, net.ErrClosed) {
			h3CloseErr = nil
		}
	}
	var udpCloseErr error
	if udpConn != nil {
		udpCloseErr = udpConn.Close()
		if errors.Is(udpCloseErr, net.ErrClosed) {
			udpCloseErr = nil
		}
	}
	return errors.Join(shutdownErr, forceCloseErr, tcpCloseErr, h3CloseErr, udpCloseErr)
}

func (s *Service) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	authorization := request.Header.Get("Proxy-Authorization")
	username, loaded := s.verify(authorization)
	if !loaded {
		writer.WriteHeader(http.StatusProxyAuthRequired)
		s.badRequest(request.Context(), request, E.New("authorization failed"))
		return
	}
	// Only an authenticated request ends the handshake, so a connection that
	// never presents valid credentials is still closed when the timeout expires.
	N.FinishHandshake(request.Context())
	if request.Method != http.MethodConnect {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		s.badRequest(request.Context(), request, E.New("unexpected HTTP method ", request.Method))
		return
	}
	ctx := request.Context()
	ctx = auth.ContextWithUser(ctx, username)
	s.logger.DebugContext(ctx, "[", username, "] ", "request from ", request.RemoteAddr)
	s.logger.DebugContext(ctx, "[", username, "] ", "request to ", request.Host)
	switch request.Host {
	case UDPMagicAddress:
		writer.WriteHeader(http.StatusOK)
		flusher, isFlusher := writer.(http.Flusher)
		if isFlusher {
			flusher.Flush()
		}
		conn := &serverPacketConn{
			packetConn: packetConn{
				httpConn: httpConn{
					writer:  writer,
					flusher: flusher,
					created: make(chan struct{}),
				},
			},
		}
		httputils.SetAddrFromRequest(&conn.NetAddr, request)
		conn.setup(request.Body, nil)
		firstPacket := buf.NewPacket()
		destination, err := conn.ReadPacket(firstPacket)
		if err != nil {
			firstPacket.Release()
			_ = conn.Close()
			s.logger.ErrorContext(ctx, E.Cause(err, "read first packet of ", request.RemoteAddr))
			return
		}
		destination = destination.Unwrap()
		cachedConn := bufio.NewCachedPacketConn(conn, firstPacket, destination)
		_ = s.handler.NewPacketConnection(ctx, cachedConn, M.Metadata{
			Protocol:    "trusttunnel",
			Source:      M.ParseSocksaddr(request.RemoteAddr),
			Destination: destination,
		})
	case ICMPMagicAddress:
		flusher, isFlusher := writer.(http.Flusher)
		if s.icmpHandler == nil {
			writer.WriteHeader(http.StatusNotImplemented)
			if isFlusher {
				flusher.Flush()
			}
			_ = request.Body.Close()
		} else {
			writer.WriteHeader(http.StatusOK)
			if isFlusher {
				flusher.Flush()
			}
			conn := &IcmpConn{
				httpConn{
					writer:  writer,
					flusher: flusher,
					created: make(chan struct{}),
				},
			}
			httputils.SetAddrFromRequest(&conn.NetAddr, request)
			conn.setup(request.Body, nil)
			s.icmpHandler.NewICMPConnection(ctx, conn)
		}
	case HealthCheckMagicAddress:
		writer.WriteHeader(http.StatusOK)
		if flusher, isFlusher := writer.(http.Flusher); isFlusher {
			flusher.Flush()
		}
		_ = request.Body.Close()
	default:
		writer.WriteHeader(http.StatusOK)
		flusher, isFlusher := writer.(http.Flusher)
		if isFlusher {
			flusher.Flush()
		}
		conn := &tcpConn{
			httpConn{
				writer:  writer,
				flusher: flusher,
				created: make(chan struct{}),
			},
		}
		httputils.SetAddrFromRequest(&conn.NetAddr, request)
		conn.setup(request.Body, nil)
		wrapper := &h2ConnWrapper{
			ExtendedConn: N.NewDeadlineConn(conn),
		}
		_ = s.handler.NewConnection(ctx, wrapper, M.Metadata{
			Protocol:    "trusttunnel",
			Source:      M.ParseSocksaddr(request.RemoteAddr),
			Destination: M.ParseSocksaddr(request.Host).Unwrap(),
		})
		wrapper.CloseWrapper()
	}
}

// unknownUserHash replaces the hash of the recorded password for names that are
// not configured.
var unknownUserHash [sha256.Size]byte

// verify does the same amount of work for an unknown name as for a wrong
// password, so the response time does not tell the two apart.
func (s *Service) verify(authorization string) (username string, loaded bool) {
	username, password, loaded := parseBasicAuth(authorization)
	if !loaded {
		return "", false
	}
	recordedPassword, loaded := s.users[username]
	passwordHash := sha256.Sum256([]byte(password))
	recordedHash := sha256.Sum256([]byte(recordedPassword))
	if !loaded {
		recordedHash = unknownUserHash
	}
	matched := subtle.ConstantTimeCompare(passwordHash[:], recordedHash[:]) == 1
	if !loaded || !matched {
		return "", false
	}
	return username, true
}

func (s *Service) badRequest(ctx context.Context, request *http.Request, err error) {
	s.logger.ErrorContext(ctx, E.Cause(err, "process connection from ", request.RemoteAddr))
}

// h2ConnWrapper used to avoid "panic: Write called after Handler finished" for gun.Conn
type h2ConnWrapper struct {
	N.ExtendedConn
	access sync.Mutex
	closed bool
}

func (w *h2ConnWrapper) Write(p []byte) (n int, err error) {
	w.access.Lock()
	defer w.access.Unlock()
	if w.closed {
		return 0, net.ErrClosed
	}
	return w.ExtendedConn.Write(p)
}

func (w *h2ConnWrapper) WriteBuffer(buffer *buf.Buffer) error {
	w.access.Lock()
	defer w.access.Unlock()
	if w.closed {
		return net.ErrClosed
	}
	return w.ExtendedConn.WriteBuffer(buffer)
}

func (w *h2ConnWrapper) CloseWrapper() {
	w.access.Lock()
	defer w.access.Unlock()
	w.closed = true
}

func (w *h2ConnWrapper) Upstream() any {
	return w.ExtendedConn
}
