package snell

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	N "github.com/Miku0139oao/aster-core/common/net"
	"github.com/Miku0139oao/aster-core/common/utils"
	C "github.com/Miku0139oao/aster-core/constant"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/listener/jls"
	"github.com/Miku0139oao/aster-core/listener/restls"
	"github.com/Miku0139oao/aster-core/listener/shadowtls"
	"github.com/Miku0139oao/aster-core/log"
	"github.com/Miku0139oao/aster-core/transport/shadowsocks/shadowaead"
	obfs "github.com/Miku0139oao/aster-core/transport/simple-obfs"
	"github.com/Miku0139oao/aster-core/transport/snell"
)

const maxPacketLength = 0x3fff

// handshakeTimeout bounds how long a client may take to send its first request.
var handshakeTimeout = N.HandshakeTimeout

type Listener struct {
	closed    atomic.Bool
	config    LC.SnellServer
	listeners []net.Listener
	v6Mode    snell.V6Mode // only used for version 6
}

func New(config LC.SnellServer, lc C.InboundListenConfig, tunnel C.Tunnel, additions ...inbound.Addition) (C.MultiAddrListener, error) {
	if config.Version == 0 {
		config.Version = snell.Version4
	}
	switch config.Version {
	case snell.Version1, snell.Version2, snell.Version3, snell.Version4, snell.Version5:
		if config.Mode != "" {
			return nil, errors.New("snell inbound mode is only supported on version 6")
		}
	case snell.Version6:
	default:
		return nil, fmt.Errorf("snell inbound version %d is not supported", config.Version)
	}
	if config.Psk == "" {
		return nil, errors.New("snell inbound requires psk")
	}
	switch config.ObfsMode {
	case "", "http", "tls":
	default:
		return nil, fmt.Errorf("snell inbound obfs mode error: %s", config.ObfsMode)
	}

	l := &Listener{config: config}
	if config.Version == snell.Version6 {
		if err := snell.ValidateV6PSK([]byte(config.Psk)); err != nil {
			return nil, fmt.Errorf("snell inbound %w", err)
		}
		if config.ObfsMode != "" {
			// v6 replaced the simple-obfs layer with PSK-derived traffic shaping
			return nil, fmt.Errorf("snell inbound version 6 does not support obfs mode %s", config.ObfsMode)
		}
		var err error
		l.v6Mode, err = snell.ParseV6Mode(config.Mode)
		if err != nil {
			return nil, fmt.Errorf("snell inbound %w", err)
		}
	}

	securityModes := make([]string, 0, 3)
	if config.ShadowTLS.Enable {
		securityModes = append(securityModes, "shadow-tls")
	}
	if config.ResTLS.Enable {
		securityModes = append(securityModes, "res-tls")
	}
	if config.JLSConfig.Enable {
		securityModes = append(securityModes, "jls")
	}
	if len(securityModes) > 1 {
		return nil, errors.New("security modes are mutually exclusive: " + strings.Join(securityModes, ", "))
	}

	var shadowTLSBuilder *shadowtls.Builder
	if config.ShadowTLS.Enable {
		var err error
		shadowTLSBuilder, err = shadowtls.New(config.ShadowTLS, tunnel)
		if err != nil {
			return nil, err
		}
	}
	var restlsBuilder *restls.Builder
	if config.ResTLS.Enable {
		restlsBuilder = restls.New(config.ResTLS, tunnel)
	}
	var jlsBuilder *jls.Builder
	if config.JLSConfig.Enable {
		var err error
		jlsBuilder, err = jls.New(config.JLSConfig, tunnel)
		if err != nil {
			return nil, err
		}
	}
	for _, addr := range strings.Split(config.Listen, ",") {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			continue
		}
		ln, err := lc.Listen(context.Background(), "tcp", addr)
		if err != nil {
			_ = l.Close()
			return nil, err
		}
		if shadowTLSBuilder != nil {
			ln = shadowTLSBuilder.NewListener(ln)
		} else if restlsBuilder != nil {
			ln = restlsBuilder.NewListener(ln)
		} else if jlsBuilder != nil {
			ln = jlsBuilder.NewListener(ln)
		}
		l.listeners = append(l.listeners, ln)
		go func(ln net.Listener) {
			for {
				conn, ok := N.AcceptWithBackoff(ln, func() bool { return l.closed.Load() })
				if !ok {
					return
				}
				go l.HandleConn(conn, tunnel, additions...)
			}
		}(ln)
	}
	return l, nil
}

func (l *Listener) Close() error {
	l.closed.Store(true)
	var retErr error
	for _, ln := range l.listeners {
		if err := ln.Close(); err != nil {
			retErr = err
		}
	}
	return retErr
}

func (l *Listener) Config() string {
	return l.config.String()
}

func (l *Listener) AddrList() (addrList []net.Addr) {
	for _, ln := range l.listeners {
		addrList = append(addrList, ln.Addr())
	}
	return
}

func (l *Listener) HandleConn(rawConn net.Conn, tunnel C.Tunnel, additions ...inbound.Addition) {
	defer rawConn.Close()
	// Only the first request is bounded. A client that reuses the stream may
	// leave it idle for as long as it likes between two requests.
	finishHandshake := N.SetHandshakeDeadline(rawConn, handshakeTimeout)
	user, loaded := shadowtls.UserFromConn(rawConn)
	if jlsUser, jlsLoaded := jls.UserFromConn(rawConn); jlsLoaded {
		user, loaded = jlsUser, true
	}
	if loaded {
		additions = append(append([]inbound.Addition(nil), additions...), inbound.WithInUser(user))
	}
	conn := rawConn
	switch l.config.ObfsMode {
	case "http":
		conn = obfs.NewHTTPObfsServer(conn)
	case "tls":
		conn = obfs.NewTLSObfsServer(conn)
	case "":
	default:
		return
	}
	var stream *snell.Snell
	if l.config.Version == snell.Version6 {
		stream = snell.ServerStreamConnV6(conn, []byte(l.config.Psk), l.v6Mode)
	} else {
		stream = snell.ServerStreamConn(conn, []byte(l.config.Psk), l.config.Version)
	}
	for {
		reuse, err := l.handleRequest(stream, finishHandshake, tunnel, additions...)
		if err != nil || !reuse {
			return
		}
	}
}

// handleRequest serves one request and reports whether the stream can carry
// another one. finishHandshake is called as soon as the request is parsed and
// before anything is relayed.
func (l *Listener) handleRequest(stream *snell.Snell, finishHandshake func(), tunnel C.Tunnel, additions ...inbound.Addition) (bool, error) {
	br := bufio.NewReader(stream)
	version, err := br.ReadByte()
	if err != nil {
		return false, err
	}
	if version != snell.Version {
		return false, fmt.Errorf("snell invalid protocol version: %d", version)
	}

	command, err := br.ReadByte()
	if err != nil {
		return false, err
	}
	if command == snell.CommandPing {
		_, _ = stream.Write([]byte{snell.CommandPong})
		return false, nil
	}

	clientID, err := readClientID(br)
	if err != nil {
		return false, err
	}

	switch command {
	case snell.CommandConnect, snell.CommandConnectV2:
		return l.handleTCP(stream, br, command == snell.CommandConnectV2, clientID, finishHandshake, tunnel, additions...)
	case snell.CommandUDP:
		if !l.config.UDP {
			return false, errors.New("snell UDP is disabled")
		}
		return false, l.handleUDP(stream, clientID, finishHandshake, tunnel, additions...)
	default:
		return false, fmt.Errorf("snell unknown command: %d", command)
	}
}

func readClientID(r *bufio.Reader) (string, error) {
	length, err := r.ReadByte()
	if err != nil {
		return "", err
	}
	if length == 0 {
		return "", nil
	}
	id := make([]byte, int(length))
	if _, err := io.ReadFull(r, id); err != nil {
		return "", err
	}
	return string(id), nil
}

func (l *Listener) handleTCP(stream *snell.Snell, br *bufio.Reader, reuse bool, clientID string, finishHandshake func(), tunnel C.Tunnel, additions ...inbound.Addition) (bool, error) {
	hostLen, err := br.ReadByte()
	if err != nil {
		return false, err
	}
	if hostLen == 0 {
		return false, errors.New("snell connect host is empty")
	}

	hostBytes := make([]byte, int(hostLen))
	if _, err := io.ReadFull(br, hostBytes); err != nil {
		return false, err
	}
	var portBytes [2]byte
	if _, err := io.ReadFull(br, portBytes[:]); err != nil {
		return false, err
	}
	finishHandshake()

	metadata := l.metadata(C.TCP, string(hostBytes), binary.BigEndian.Uint16(portBytes[:]), stream, clientID, additions...)
	requestConn := &tcpRequestConn{
		Conn:   stream,
		reader: br,
		reuse:  reuse,
	}
	// The record layer is stateful: its nonce advances as soon as a record
	// header is opened, so a read deadline that expires while the body is still
	// in flight would desynchronize the whole stream. N.NewDeadlineConn only
	// gives up waiting and lets the underlying read finish.
	tunnel.HandleTCPConn(N.NewDeadlineConn(requestConn), metadata)

	// That read may outlive HandleTCPConn, for example after a failed dial. The
	// stream can only be handed to the next request once this one was read up to
	// its end marker.
	return reuse && requestConn.readEOF.Load(), nil
}

func (l *Listener) handleUDP(stream *snell.Snell, clientID string, finishHandshake func(), tunnel C.Tunnel, additions ...inbound.Addition) error {
	if _, err := stream.Write([]byte{snell.CommandTunnel}); err != nil {
		return err
	}
	finishHandshake()

	connID := utils.NewUUIDV4().String()
	localAddr := N.NewCustomAddr(C.SNELL.String(), connID, stream.RemoteAddr())
	writeMu := &sync.Mutex{}
	buf := make([]byte, maxPacketLength)
	for {
		frame, err := stream.ReadPacketFrameInto(buf)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, shadowaead.ErrZeroChunk) {
				return nil
			}
			return err
		}
		request, err := snell.ParseUDPRequest(frame)
		if err != nil {
			// Drop the malformed datagram instead of tearing down the whole
			// UDP association; the stream framing is still intact.
			log.Debugln("[Snell] drop malformed UDP datagram from %s: %v", stream.RemoteAddr(), err)
			continue
		}
		metadata := l.metadata(C.UDP, request.Host, request.Port, stream, clientID, additions...)
		if request.Ip.IsValid() {
			metadata.Host = ""
			metadata.DstIP = request.Ip
		}

		payload := append([]byte(nil), request.Payload...)
		packet := &udpPacket{
			data:      payload,
			conn:      stream,
			writeMu:   writeMu,
			localAddr: localAddr,
			dstAddr:   metadata.UDPAddr(),
		}
		tunnel.HandleUDPPacket(packet, metadata)
	}
}

func (l *Listener) metadata(network C.NetWork, host string, port uint16, conn net.Conn, clientID string, additions ...inbound.Addition) *C.Metadata {
	metadata := &C.Metadata{
		NetWork: network,
		Type:    C.SNELL,
		DstPort: port,
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		metadata.DstIP = ip.Unmap()
	} else {
		metadata.Host = host
	}
	inbound.ApplyAdditions(metadata, inbound.WithSrcAddr(conn.RemoteAddr()), inbound.WithInAddr(conn.LocalAddr()))
	inbound.ApplyAdditions(metadata, additions...)
	if clientID != "" {
		inbound.ApplyAdditions(metadata, inbound.WithInUser(clientID))
	}
	return metadata
}

func writeCommandError(w io.Writer, code byte, message string) error {
	msg := []byte(message)
	if len(msg) > 255 {
		msg = msg[:255]
	}
	buf := make([]byte, 0, 3+len(msg))
	buf = append(buf, snell.CommandError, code, byte(len(msg)))
	buf = append(buf, msg...)
	_, err := w.Write(buf)
	return err
}

type tcpRequestConn struct {
	net.Conn
	reader       *bufio.Reader
	reuse        bool
	writeMu      sync.Mutex
	closeOnce    sync.Once
	replyWritten bool
	readEOF      atomic.Bool // the client's end marker for this request was read
}

func (c *tcpRequestConn) Read(p []byte) (int, error) {
	if c.readEOF.Load() {
		return 0, io.EOF // whatever follows belongs to the next request
	}
	n, err := c.reader.Read(p)
	if errors.Is(err, shadowaead.ErrZeroChunk) {
		c.readEOF.Store(true)
		err = io.EOF
	}
	return n, err
}

func (c *tcpRequestConn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	if !c.replyWritten {
		payload := make([]byte, 1+len(p))
		payload[0] = snell.CommandTunnel
		copy(payload[1:], p)
		if _, err := c.Conn.Write(payload); err != nil {
			return 0, err
		}
		c.replyWritten = true
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func (c *tcpRequestConn) CloseWrite() error {
	return c.Close()
}

func (c *tcpRequestConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		c.writeMu.Lock()
		defer c.writeMu.Unlock()

		if !c.replyWritten {
			err = writeCommandError(c.Conn, 0x65, "Remote EOF")
			if !c.reuse {
				err = errors.Join(err, c.Conn.Close())
			}
			return
		}
		if c.reuse {
			_, err = c.Conn.Write(nil)
			return
		}
		err = c.Conn.Close()
	})
	return err
}

type udpPacket struct {
	data      []byte
	conn      *snell.Snell
	writeMu   *sync.Mutex
	localAddr net.Addr
	dstAddr   net.Addr
}

func (p *udpPacket) Data() []byte {
	return p.data
}

func (p *udpPacket) WriteBack(b []byte, addr net.Addr) (int, error) {
	if addr == nil {
		addr = p.dstAddr
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	return snell.WritePacketResponse(p.conn, addr, b)
}

func (p *udpPacket) Drop() {
	p.data = nil
}

func (p *udpPacket) LocalAddr() net.Addr {
	return p.localAddr
}

var (
	_ C.MultiAddrListener = (*Listener)(nil)
	_ C.UDPPacket         = (*udpPacket)(nil)
)
