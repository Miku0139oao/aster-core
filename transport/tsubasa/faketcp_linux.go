//go:build linux && !no_tsubasa

package tsubasa

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/hkdf"
	"golang.org/x/sys/unix"
)

// Fake-TCP wire (protocol section 9): Tsubasa datagrams carried in IPv4/TCP
// segments with a synthetic three-way handshake. There is no TCP reliability;
// the layers above handle loss. Linux needs CAP_NET_RAW and a placeholder TCP
// socket so the local kernel does not answer our peer's SYN-ACK with a RST.

const (
	fakeTCPFlagFIN = 1 << 0
	fakeTCPFlagSYN = 1 << 1
	fakeTCPFlagRST = 1 << 2
	fakeTCPFlagPSH = 1 << 3
	fakeTCPFlagACK = 1 << 4

	fakeTCPMaxPayload = 0xffff - 20 - 20
	fakeTCPRecvBuf    = 4 << 20
)

type fakeTCPSegment struct {
	srcIP, dstIP     netip.Addr
	srcPort, dstPort uint16
	seq, ack         uint32
	flags            byte
	payload          []byte
	options          []byte
}

func fakeTCPChecksum(src, dst netip.Addr, data []byte) uint16 {
	sum := uint32(0)
	add := func(b []byte) {
		for i := 0; i+1 < len(b); i += 2 {
			sum += uint32(b[i])<<8 | uint32(b[i+1])
		}
		if len(b)%2 == 1 {
			sum += uint32(b[len(b)-1]) << 8
		}
	}
	var pseudo [40]byte
	var plen int
	if src.Is4() && dst.Is4() {
		s, d := src.As4(), dst.As4()
		copy(pseudo[0:4], s[:])
		copy(pseudo[4:8], d[:])
		pseudo[8] = 0
		pseudo[9] = 6
		binary.BigEndian.PutUint16(pseudo[10:12], uint16(len(data)))
		plen = 12
	} else {
		s, d := src.As16(), dst.As16()
		copy(pseudo[0:16], s[:])
		copy(pseudo[16:32], d[:])
		binary.BigEndian.PutUint32(pseudo[32:36], uint32(len(data)))
		pseudo[39] = 6
		plen = 40
	}
	add(pseudo[:plen])
	add(data)
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}

func buildFakeTCPPacket(srcIP, dstIP netip.Addr, srcPort, dstPort uint16, seq, ack uint32, flags byte, options, payload []byte, ipID uint16, window uint16) []byte {
	ipLen := 20
	if srcIP.Is6() || dstIP.Is6() {
		if !srcIP.Is6() || !dstIP.Is6() {
			return nil
		}
		ipLen = 40
	}
	tcpHdrLen := 20 + len(options)
	total := ipLen + tcpHdrLen + len(payload)
	if total > 0xffff {
		return nil
	}
	pkt := make([]byte, total)
	if ipLen == 20 {
		pkt[0] = 0x45
		binary.BigEndian.PutUint16(pkt[2:4], uint16(total))
		binary.BigEndian.PutUint16(pkt[4:6], ipID)
		binary.BigEndian.PutUint16(pkt[6:8], 0x4000) // DF
		pkt[8] = 64
		pkt[9] = 6
		src, dst := srcIP.As4(), dstIP.As4()
		copy(pkt[12:16], src[:])
		copy(pkt[16:20], dst[:])
		binary.BigEndian.PutUint16(pkt[10:12], checksum16(pkt[:20]))
	} else {
		pkt[0] = 0x60
		binary.BigEndian.PutUint16(pkt[4:6], uint16(tcpHdrLen+len(payload)))
		pkt[6] = 6
		pkt[7] = 64
		src, dst := srcIP.As16(), dstIP.As16()
		copy(pkt[8:24], src[:])
		copy(pkt[24:40], dst[:])
	}
	t := pkt[ipLen:]
	binary.BigEndian.PutUint16(t[0:2], srcPort)
	binary.BigEndian.PutUint16(t[2:4], dstPort)
	binary.BigEndian.PutUint32(t[4:8], seq)
	binary.BigEndian.PutUint32(t[8:12], ack)
	t[12] = byte(tcpHdrLen/4) << 4
	t[13] = flags
	binary.BigEndian.PutUint16(t[14:16], window)
	copy(t[20:], options)
	copy(t[tcpHdrLen:], payload)
	binary.BigEndian.PutUint16(t[16:18], fakeTCPChecksum(srcIP, dstIP, t))
	return pkt
}

func checksum16(b []byte) uint16 {
	sum := uint32(0)
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(b[i])<<8 | uint32(b[i+1])
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}

func parseFakeTCPPacket(b []byte) (fakeTCPSegment, bool) {
	var s fakeTCPSegment
	if len(b) < 20 {
		return s, false
	}
	var ip, total int
	switch b[0] >> 4 {
	case 4:
		ihl := int(b[0]&0x0f) * 4
		total = int(binary.BigEndian.Uint16(b[2:4]))
		if ihl < 20 || total < ihl+20 || total > len(b) || b[9] != 6 {
			return s, false
		}
		ip = ihl
		s.srcIP = netip.AddrFrom4([4]byte(b[12:16]))
		s.dstIP = netip.AddrFrom4([4]byte(b[16:20]))
	case 6:
		if len(b) < 40 {
			return s, false
		}
		total = 40 + int(binary.BigEndian.Uint16(b[4:6]))
		if total < 60 || total > len(b) || b[6] != 6 {
			return s, false
		}
		ip = 40
		s.srcIP = netip.AddrFrom16([16]byte(b[8:24]))
		s.dstIP = netip.AddrFrom16([16]byte(b[24:40]))
	default:
		return s, false
	}
	t := b[ip:total]
	dataOff := int(t[12]>>4) * 4
	if dataOff < 20 || dataOff > len(t) {
		return s, false
	}
	s.srcPort = binary.BigEndian.Uint16(t[0:2])
	s.dstPort = binary.BigEndian.Uint16(t[2:4])
	s.seq = binary.BigEndian.Uint32(t[4:8])
	s.ack = binary.BigEndian.Uint32(t[8:12])
	s.flags = t[13]
	s.options = t[20:dataOff]
	s.payload = t[dataOff:]
	if fakeTCPChecksum(s.srcIP, s.dstIP, t) != 0 {
		return s, false
	}
	return s, true
}

func fakeTCPSynOptions() []byte {
	var ts [4]byte
	_, _ = rand.Read(ts[:])
	opts := []byte{
		2, 4, 0x05, 0xb4, // MSS 1460
		4, 2, // SACK permitted
		8, 10, ts[0], ts[1], ts[2], ts[3], 0, 0, 0, 0, // timestamps
		1, 3, 3, 7, // NOP, window scale 7
	}
	return opts
}

// fakeTCPSynISN returns the keyed initial sequence number for the SYN token
// (a 16-bit nonce and the first 16 bits of HMAC-SHA256).
func fakeTCPSynISN(psk []byte) (uint32, error) {
	key := make([]byte, 32)
	if _, err := io.ReadFull(hkdf.Expand(sha256.New, psk, []byte("tsubasa fake-TCP SYN")), key); err != nil {
		return 0, err
	}
	var nb [2]byte
	if _, err := rand.Read(nb[:]); err != nil {
		return 0, err
	}
	nonce := binary.BigEndian.Uint16(nb[:])
	var msg [10]byte
	binary.BigEndian.PutUint64(msg[:8], uint64(time.Now().Unix()/60))
	binary.BigEndian.PutUint16(msg[8:], nonce)
	h := hmac.New(sha256.New, key)
	_, _ = h.Write(msg[:])
	sum := h.Sum(nil)
	return uint32(nonce)<<16 | uint32(binary.BigEndian.Uint16(sum[:2])), nil
}

type fakeTCPConn struct {
	six        bool
	oob        [128]byte
	raw        *net.IPConn
	rc         syscall.RawConn
	holdFD     int
	localIP    netip.Addr
	localPort  uint16
	remoteIP   netip.Addr
	remotePort uint16

	mu          sync.Mutex
	sndSeq      uint32
	rcvSeq      uint32
	ipID        uint16
	established bool
	closed      bool
	closeOnce   sync.Once

	readMu  sync.Mutex
	pending []byte
	buf     []byte
}

func holdFakeTCPPort(ip netip.Addr, port uint16) (int, error) {
	family := unix.AF_INET
	var at unix.Sockaddr
	if ip.Is6() {
		family = unix.AF_INET6
		at = &unix.SockaddrInet6{Port: int(port), Addr: ip.As16()}
	} else {
		at = &unix.SockaddrInet4{Port: int(port), Addr: ip.As4()}
	}
	fd, err := unix.Socket(family, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	none := unix.SockFilter{Code: 0x06} // BPF_RET|BPF_K: accept nothing
	prog := unix.SockFprog{Len: 1, Filter: &none}
	if err = unix.SetsockoptSockFprog(fd, unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &prog); err == nil && family == unix.AF_INET6 {
		err = unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 1)
	}
	if err == nil {
		err = unix.Bind(fd, at)
	}
	if err == nil {
		err = unix.Listen(fd, 1)
	}
	if err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

func openFakeTCPRaw(localPort uint16, six bool) (*net.IPConn, syscall.RawConn, error) {
	network := "ip4:tcp"
	if six {
		network = "ip6:tcp"
	}
	c, err := net.ListenIP(network, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("tsubasa: fake-TCP socket (need CAP_NET_RAW/root): %w", err)
	}
	rc, err := c.SyscallConn()
	if err != nil {
		c.Close()
		return nil, nil, err
	}
	var ctlErr error
	err = rc.Control(func(fd uintptr) {
		var filters []unix.SockFilter
		if six {
			if e := unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_HDRINCL, 1); e != nil {
				ctlErr = e
				return
			}
			if e := unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_RECVPKTINFO, 1); e != nil {
				ctlErr = e
				return
			}
			// IPv6 raw TCP sockets are handed the TCP segment alone.
			filters = []unix.SockFilter{
				{Code: 0x01, K: 0}, // LDX #0
				{Code: 0x48, K: 2}, // LDH [X+2] = TCP dest port
				{Code: 0x15, Jt: 0, Jf: 1, K: uint32(localPort)},
				{Code: 0x06, K: 0xffff},
				{Code: 0x06, K: 0},
			}
		} else {
			if e := unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_HDRINCL, 1); e != nil {
				ctlErr = e
				return
			}
			filters = []unix.SockFilter{
				{Code: 0xb1, K: 0},
				{Code: 0x48, K: 2},
				{Code: 0x15, Jt: 0, Jf: 1, K: uint32(localPort)},
				{Code: 0x06, K: 0xffff},
				{Code: 0x06, K: 0},
			}
		}
		prog := unix.SockFprog{Len: uint16(len(filters)), Filter: &filters[0]}
		if e := unix.SetsockoptSockFprog(int(fd), unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &prog); e != nil {
			ctlErr = e
			return
		}
		for opt, force := range map[int]int{unix.SO_RCVBUF: unix.SO_RCVBUFFORCE, unix.SO_SNDBUF: unix.SO_SNDBUFFORCE} {
			if e := unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, force, fakeTCPRecvBuf); e != nil {
				_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, opt, fakeTCPRecvBuf)
			}
		}
	})
	if err != nil {
		c.Close()
		return nil, nil, err
	}
	if ctlErr != nil {
		c.Close()
		return nil, nil, fmt.Errorf("tsubasa: fake-TCP socket setup: %w", ctlErr)
	}
	return c, rc, nil
}

func resolveFakeTCPTarget(target string) (remote netip.AddrPort, local netip.Addr, err error) {
	ua, err := net.ResolveUDPAddr("udp", target)
	if err != nil {
		return remote, local, err
	}
	ip, ok := netip.AddrFromSlice(ua.IP)
	if !ok {
		return remote, local, errors.New("tsubasa: invalid remote address")
	}
	ip = ip.Unmap()
	remote = netip.AddrPortFrom(ip, uint16(ua.Port))
	network := "udp4"
	if ip.Is6() {
		network = "udp6"
	}
	probe, err := net.Dial(network, remote.String())
	if err != nil {
		return remote, local, err
	}
	uaLocal := probe.LocalAddr().(*net.UDPAddr)
	_ = probe.Close()
	if v4 := uaLocal.IP.To4(); v4 != nil {
		lip, _ := netip.AddrFromSlice(v4)
		local = lip.Unmap()
	} else {
		lip, _ := netip.AddrFromSlice(uaLocal.IP)
		local = lip
	}
	if local.Is4() != remote.Addr().Is4() || !local.IsValid() {
		return remote, local, errors.New("tsubasa: address family mismatch")
	}
	return remote, local, nil
}

func dialFakeTCP(ctx context.Context, target string, psk []byte, timeout time.Duration) (*fakeTCPConn, error) {
	remote, localIP, err := resolveFakeTCPTarget(target)
	if err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	if d, ok := ctx.Deadline(); ok {
		if remain := time.Until(d); remain < timeout {
			timeout = remain
		}
	}
	six := remote.Addr().Is6()
	var localPort uint16
	var holdFD int
	for tries := 0; tries < 32; tries++ {
		var rb [2]byte
		if _, err := rand.Read(rb[:]); err != nil {
			return nil, err
		}
		localPort = 49152 + binary.BigEndian.Uint16(rb[:])%16384
		holdFD, err = holdFakeTCPPort(localIP, localPort)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EADDRINUSE) {
			return nil, fmt.Errorf("tsubasa: fake-TCP local port: %w", err)
		}
	}
	if holdFD < 0 {
		return nil, errors.New("tsubasa: no free fake-TCP local port")
	}
	raw, rc, err := openFakeTCPRaw(localPort, six)
	if err != nil {
		unix.Close(holdFD)
		return nil, err
	}
	isn, err := fakeTCPSynISN(psk)
	if err != nil {
		_ = raw.Close()
		unix.Close(holdFD)
		return nil, err
	}
	c := &fakeTCPConn{
		six: six, raw: raw, rc: rc, holdFD: holdFD,
		localIP: localIP, localPort: localPort,
		remoteIP: remote.Addr(), remotePort: remote.Port(),
		sndSeq: isn, ipID: uint16(isn >> 16), buf: make([]byte, 65536),
	}
	stopCancel := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stopCancel()
	syn := buildFakeTCPPacket(localIP, remote.Addr(), localPort, remote.Port(), isn, 0, fakeTCPFlagSYN, fakeTCPSynOptions(), nil, c.ipID, 65535)
	if syn == nil {
		c.Close()
		return nil, errors.New("tsubasa: failed to build fake-TCP SYN")
	}
	writePacket := func(pkt []byte) error {
		_, err := c.raw.WriteToIP(pkt, &net.IPAddr{IP: remote.Addr().AsSlice()})
		return err
	}
	wait := 300 * time.Millisecond
	deadline := time.Now().Add(timeout)
	for {
		if err := writePacket(syn); err != nil {
			c.Close()
			return nil, err
		}
		next := time.Now().Add(wait)
		if next.After(deadline) {
			next = deadline
		}
		_ = c.raw.SetReadDeadline(next)
		for {
			b, err := c.readRaw()
			if err != nil {
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					break
				}
				if errors.Is(err, os.ErrDeadlineExceeded) {
					break
				}
				if ctx.Err() != nil {
					c.Close()
					return nil, ctx.Err()
				}
				c.Close()
				return nil, err
			}
			s, ok := parseFakeTCPPacket(b)
			if !ok || s.srcIP != remote.Addr() || s.srcPort != remote.Port() || s.dstPort != localPort {
				continue
			}
			if s.flags&fakeTCPFlagRST != 0 {
				if s.flags&fakeTCPFlagACK != 0 && s.ack == isn+1 {
					c.Close()
					return nil, errors.New("tsubasa: fake-TCP connection reset")
				}
				continue
			}
			if s.flags&fakeTCPFlagSYN != 0 && s.flags&fakeTCPFlagACK != 0 && s.ack == isn+1 {
				c.mu.Lock()
				c.rcvSeq = s.seq + 1
				c.sndSeq = isn + 1
				c.established = true
				ack := buildFakeTCPPacket(localIP, remote.Addr(), localPort, remote.Port(), c.sndSeq, c.rcvSeq, fakeTCPFlagACK, nil, nil, c.nextIDLocked(), 65535)
				c.mu.Unlock()
				if ack != nil {
					_ = writePacket(ack)
				}
				_ = c.raw.SetReadDeadline(time.Time{})
				return c, nil
			}
		}
		if time.Now().After(deadline) {
			c.Close()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errors.New("tsubasa: fake-TCP handshake timed out")
		}
		wait *= 2
		if wait > 2*time.Second {
			wait = 2 * time.Second
		}
	}
}

func (c *fakeTCPConn) nextIDLocked() uint16 {
	c.ipID++
	return c.ipID
}

func (c *fakeTCPConn) readRaw() ([]byte, error) {
	if c.six {
		var n, oobn int
		var rerr error
		var from unix.Sockaddr
		err := c.rc.Read(func(fd uintptr) bool {
			n, oobn, _, from, rerr = unix.Recvmsg(int(fd), c.buf[40:], c.oob[:], 0)
			if rerr == unix.EAGAIN || rerr == unix.EINTR {
				return false
			}
			return true
		})
		if err != nil {
			return nil, err
		}
		if rerr != nil {
			return nil, rerr
		}
		sa, ok := from.(*unix.SockaddrInet6)
		if !ok {
			return nil, nil
		}
		var dest [16]byte
		found := false
		msgs, _ := unix.ParseSocketControlMessage(c.oob[:oobn])
		for _, m := range msgs {
			if m.Header.Level == unix.IPPROTO_IPV6 && m.Header.Type == unix.IPV6_PKTINFO && len(m.Data) >= 16 {
				copy(dest[:], m.Data[:16])
				found = true
				break
			}
		}
		if !found {
			return nil, nil
		}
		hdr := c.buf[:40]
		for i := range hdr {
			hdr[i] = 0
		}
		hdr[0] = 0x60
		binary.BigEndian.PutUint16(hdr[4:6], uint16(n))
		hdr[6] = 6
		hdr[7] = 64
		copy(hdr[8:24], sa.Addr[:])
		copy(hdr[24:40], dest[:])
		return c.buf[:40+n], nil
	}
	var n int
	var rerr error
	err := c.rc.Read(func(fd uintptr) bool {
		n, rerr = unix.Read(int(fd), c.buf)
		if rerr == unix.EAGAIN || rerr == unix.EINTR {
			return false
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	if rerr != nil {
		return nil, rerr
	}
	if n <= 0 {
		return nil, nil
	}
	return c.buf[:n], nil
}

func (c *fakeTCPConn) sendSegment(payload []byte) error {
	c.mu.Lock()
	if !c.established || c.closed {
		c.mu.Unlock()
		return net.ErrClosed
	}
	seq := c.sndSeq
	ack := c.rcvSeq
	flags := byte(fakeTCPFlagACK)
	if len(payload) > 0 {
		flags |= fakeTCPFlagPSH
	}
	id := c.nextIDLocked()
	pkt := buildFakeTCPPacket(c.localIP, c.remoteIP, c.localPort, c.remotePort, seq, ack, flags, nil, payload, id, 65535)
	if pkt != nil {
		c.sndSeq += uint32(len(payload))
	}
	c.mu.Unlock()
	if pkt == nil {
		return errors.New("tsubasa: fake-TCP packet too large")
	}
	_, err := c.raw.WriteToIP(pkt, &net.IPAddr{IP: c.remoteIP.AsSlice()})
	return err
}

func (c *fakeTCPConn) Write(b []byte) (int, error) {
	if len(b) > fakeTCPMaxPayload {
		return 0, errors.New("tsubasa: fake-TCP payload too large")
	}
	if err := c.sendSegment(b); err != nil {
		return 0, err
	}
	return len(b), nil
}

func cutTLSRecord(b []byte) (first, rest []byte) {
	if len(b) >= 5 && b[0] == 0x17 && b[1] == 3 && b[2] == 3 {
		n := 5 + int(binary.BigEndian.Uint16(b[3:5]))
		if n > 5 && n < len(b) {
			return b[:n], b[n:]
		}
	}
	return b, nil
}

func (c *fakeTCPConn) Read(b []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	for len(c.pending) == 0 {
		var payload []byte
		for payload == nil {
			raw, err := c.readRaw()
			if err != nil {
				if errors.Is(err, os.ErrDeadlineExceeded) {
					return 0, os.ErrDeadlineExceeded
				}
				return 0, err
			}
			if c.isClosed() {
				return 0, net.ErrClosed
			}
			s, ok := parseFakeTCPPacket(raw)
			if !ok || s.srcIP != c.remoteIP || s.srcPort != c.remotePort || s.dstPort != c.localPort {
				continue
			}
			if s.flags&fakeTCPFlagRST != 0 {
				var challenge []byte
				closed := false
				c.mu.Lock()
				switch delta := int32(s.seq - c.rcvSeq); {
				case delta == 0:
					c.closed = true
					closed = true
				case delta > 0 && delta < 0xffff:
					// In-window reset: answer with a challenge ACK per RFC 5961.
					challenge = buildFakeTCPPacket(c.localIP, c.remoteIP, c.localPort, c.remotePort, c.sndSeq, c.rcvSeq, fakeTCPFlagACK, nil, nil, c.nextIDLocked(), 65535)
				}
				c.mu.Unlock()
				if closed {
					return 0, net.ErrClosed
				}
				if challenge != nil {
					_, _ = c.raw.WriteToIP(challenge, &net.IPAddr{IP: c.remoteIP.AsSlice()})
				}
				continue
			}
			if s.flags&fakeTCPFlagSYN != 0 {
				// Retransmitted SYN-ACK: acknowledge again.
				c.mu.Lock()
				if c.established {
					ack := buildFakeTCPPacket(c.localIP, c.remoteIP, c.localPort, c.remotePort, c.sndSeq, c.rcvSeq, fakeTCPFlagACK, nil, nil, c.nextIDLocked(), 65535)
					c.mu.Unlock()
					if ack != nil {
						_, _ = c.raw.WriteToIP(ack, &net.IPAddr{IP: c.remoteIP.AsSlice()})
					}
				} else {
					c.mu.Unlock()
				}
				continue
			}
			if len(s.payload) > 0 {
				payload = append([]byte(nil), s.payload...)
				c.mu.Lock()
				if end := s.seq + uint32(len(s.payload)); fakeTCPSeqAfter(end, c.rcvSeq) {
					c.rcvSeq = end
				}
				c.mu.Unlock()
			}
		}
		c.pending = payload
	}
	data, rest := cutTLSRecord(c.pending)
	n := copy(b, data)
	if n < len(data) {
		c.pending = c.pending[n:]
	} else {
		c.pending = rest
	}
	return n, nil
}

func fakeTCPSeqAfter(a, b uint32) bool {
	return int32(a-b) > 0
}

func (c *fakeTCPConn) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *fakeTCPConn) Close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		if c.established && !c.closed {
			rst := buildFakeTCPPacket(c.localIP, c.remoteIP, c.localPort, c.remotePort, c.sndSeq, c.rcvSeq, fakeTCPFlagRST, nil, nil, c.nextIDLocked(), 0)
			if rst != nil {
				_, _ = c.raw.WriteToIP(rst, &net.IPAddr{IP: c.remoteIP.AsSlice()})
			}
		}
		c.closed = true
		c.mu.Unlock()
		_ = c.raw.Close()
		_ = unix.Close(c.holdFD)
	})
	return nil
}

func (c *fakeTCPConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: c.localIP.AsSlice(), Port: int(c.localPort)}
}

func (c *fakeTCPConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: c.remoteIP.AsSlice(), Port: int(c.remotePort)}
}

func (c *fakeTCPConn) SetDeadline(t time.Time) error {
	return c.SetReadDeadline(t)
}

func (c *fakeTCPConn) SetReadDeadline(t time.Time) error {
	return c.raw.SetReadDeadline(t)
}
func (c *fakeTCPConn) SetWriteDeadline(t time.Time) error { return nil }
