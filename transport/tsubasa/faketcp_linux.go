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

// Fake-TCP wire (protocol section 9): Tsubasa datagrams ride in IPv4/TCP
// segments and we fabricate the handshake instead of using a kernel TCP
// connection. This layer provides no retransmission and no ordering; the
// tsubasa stream layer above supplies both. On Linux the raw socket needs
// CAP_NET_RAW, and holdFakeTCPPort keeps a listener armed with a drop-all
// BPF so incoming SYN-ACKs do not provoke a kernel RST.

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

func sumWords(acc uint32, data []byte) uint32 {
	for i := 0; i+1 < len(data); i += 2 {
		acc += uint32(binary.BigEndian.Uint16(data[i:]))
	}
	if len(data)&1 != 0 {
		acc += uint32(data[len(data)-1]) << 8
	}
	return acc
}

func fold16(sum uint32) uint16 {
	for sum > 0xffff {
		sum = sum>>16 + sum&0xffff
	}
	return uint16(sum)
}

func fakeTCPChecksum(src, dst netip.Addr, segment []byte) uint16 {
	var pseudo []byte
	if src.Is4() && dst.Is4() {
		a, b := src.As4(), dst.As4()
		pseudo = make([]byte, 12)
		copy(pseudo[0:4], a[:])
		copy(pseudo[4:8], b[:])
		pseudo[9] = 6
		binary.BigEndian.PutUint16(pseudo[10:12], uint16(len(segment)))
	} else {
		a, b := src.As16(), dst.As16()
		pseudo = make([]byte, 40)
		copy(pseudo[0:16], a[:])
		copy(pseudo[16:32], b[:])
		pseudo[39] = 6
		binary.BigEndian.PutUint32(pseudo[32:36], uint32(len(segment)))
	}
	return ^fold16(sumWords(0, pseudo) + sumWords(0, segment))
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

func checksum16(data []byte) uint16 {
	return ^fold16(sumWords(0, data))
}

func parseFakeTCPPacket(raw []byte) (seg fakeTCPSegment, ok bool) {
	if len(raw) < 20 {
		return seg, false
	}
	var tcpStart, ipEnd int
	switch raw[0] >> 4 {
	case 4:
		hdrLen := int(raw[0]&0x0f) << 2
		ipEnd = int(binary.BigEndian.Uint16(raw[2:4]))
		if hdrLen < 20 || ipEnd < hdrLen+20 || ipEnd > len(raw) || raw[9] != 6 {
			return seg, false
		}
		tcpStart = hdrLen
		seg.srcIP = netip.AddrFrom4([4]byte(raw[12:16]))
		seg.dstIP = netip.AddrFrom4([4]byte(raw[16:20]))
	case 6:
		if len(raw) < 40 {
			return seg, false
		}
		ipEnd = 40 + int(binary.BigEndian.Uint16(raw[4:6]))
		if ipEnd < 60 || ipEnd > len(raw) || raw[6] != 6 {
			return seg, false
		}
		tcpStart = 40
		seg.srcIP = netip.AddrFrom16([16]byte(raw[8:24]))
		seg.dstIP = netip.AddrFrom16([16]byte(raw[24:40]))
	default:
		return seg, false
	}
	tcp := raw[tcpStart:ipEnd]
	dataOffset := int(tcp[12]>>4) << 2
	if dataOffset < 20 || dataOffset > len(tcp) {
		return seg, false
	}
	seg.srcPort = binary.BigEndian.Uint16(tcp[0:2])
	seg.dstPort = binary.BigEndian.Uint16(tcp[2:4])
	seg.seq = binary.BigEndian.Uint32(tcp[4:8])
	seg.ack = binary.BigEndian.Uint32(tcp[8:12])
	seg.flags = tcp[13]
	seg.options = tcp[20:dataOffset]
	seg.payload = tcp[dataOffset:]
	if fakeTCPChecksum(seg.srcIP, seg.dstIP, tcp) != 0 {
		return fakeTCPSegment{}, false
	}
	return seg, true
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

// rejectAllFilter 是回傳 0（丟棄）的經典 BPF 指令。掛在佔位 socket 上，
// 核心看不到任何送達的封包，也就不會替它回 RST。
var rejectAllFilter = unix.SockFilter{Code: 0x06, K: 0}

// bindSockaddr 依位址族別建出要 bind 的 sockaddr。
func bindSockaddr(ip netip.Addr, port uint16) (int, unix.Sockaddr) {
	if ip.Is4() {
		sa := &unix.SockaddrInet4{Port: int(port)}
		sa.Addr = ip.As4()
		return unix.AF_INET, sa
	}
	sa := &unix.SockaddrInet6{Port: int(port)}
	sa.Addr = ip.As16()
	return unix.AF_INET6, sa
}

func holdFakeTCPPort(ip netip.Addr, port uint16) (int, error) {
	family, bindAt := bindSockaddr(ip, port)
	fd, err := unix.Socket(family, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	cleanup := func(err error) (int, error) {
		_ = unix.Close(fd)
		return -1, err
	}
	filter := rejectAllFilter
	prog := unix.SockFprog{Len: 1, Filter: &filter}
	if err := unix.SetsockoptSockFprog(fd, unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &prog); err != nil {
		return cleanup(err)
	}
	if family == unix.AF_INET6 {
		if err := unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 1); err != nil {
			return cleanup(err)
		}
	}
	if err := unix.Bind(fd, bindAt); err != nil {
		return cleanup(err)
	}
	if err := unix.Listen(fd, 1); err != nil {
		return cleanup(err)
	}
	return fd, nil
}

// fakeTCPPortBPF 建立經典 BPF 程式，只讓 TCP 目的埠等於 port 的封包
// 通過。IPv6 raw socket 的封包從 TCP header 起算，故 X 固定為 0；IPv4
// socket 則會拿到 IP header，先用 MSH 指令把 IHL 放進 X，再從 [X+2] 讀
// 目的埠。
func fakeTCPPortBPF(port uint16, six bool) []unix.SockFilter {
	var prefix unix.SockFilter
	if six {
		prefix = unix.SockFilter{Code: 0x01, K: 0} // LDX #0
	} else {
		prefix = unix.SockFilter{Code: 0xb1, K: 0} // LDX MSH: IP 標頭長度
	}
	return []unix.SockFilter{
		prefix,
		{Code: 0x48, K: 2}, // LDH [X+2]: TCP 目的埠
		{Code: 0x15, Jt: 0, Jf: 1, K: uint32(port)}, // JEQ port → 收下，否則跳過
		{Code: 0x06, K: 0xffff},                     // RET -1: 收下整包
		{Code: 0x06, K: 0},                          // RET 0: 丟棄
	}
}

func fakeTCPRawNetwork(six bool) string {
	if six {
		return "ip6:tcp"
	}
	return "ip4:tcp"
}

func openFakeTCPRaw(localPort uint16, six bool) (*net.IPConn, syscall.RawConn, error) {
	conn, err := net.ListenIP(fakeTCPRawNetwork(six), nil)
	if err != nil {
		return nil, nil, fmt.Errorf("tsubasa: raw TCP socket unavailable, grant CAP_NET_RAW (or run as root): %w", err)
	}
	rc, err := conn.SyscallConn()
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	var ctlErr error
	note := func(e error) {
		if e != nil && ctlErr == nil {
			ctlErr = e
		}
	}
	err = rc.Control(func(fd uintptr) {
		sock := int(fd)
		if six {
			note(unix.SetsockoptInt(sock, unix.IPPROTO_IPV6, unix.IPV6_HDRINCL, 1))
			note(unix.SetsockoptInt(sock, unix.IPPROTO_IPV6, unix.IPV6_RECVPKTINFO, 1))
		} else {
			note(unix.SetsockoptInt(sock, unix.IPPROTO_IP, unix.IP_HDRINCL, 1))
		}
		if ctlErr != nil {
			return
		}
		bpf := fakeTCPPortBPF(localPort, six)
		prog := unix.SockFprog{Len: uint16(len(bpf)), Filter: &bpf[0]}
		note(unix.SetsockoptSockFprog(sock, unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &prog))
		if ctlErr != nil {
			return
		}
		buffers := []struct{ plain, forced int }{
			{unix.SO_RCVBUF, unix.SO_RCVBUFFORCE},
			{unix.SO_SNDBUF, unix.SO_SNDBUFFORCE},
		}
		for _, b := range buffers {
			if forceErr := unix.SetsockoptInt(sock, unix.SOL_SOCKET, b.forced, fakeTCPRecvBuf); forceErr != nil {
				note(unix.SetsockoptInt(sock, unix.SOL_SOCKET, b.plain, fakeTCPRecvBuf))
			}
		}
	})
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	if ctlErr != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("tsubasa: fake-TCP socket setup: %w", ctlErr)
	}
	return conn, rc, nil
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
	// 用一個不會實際送出封包的 UDP dial 取得路由選出的來源位址。
	family := "udp4"
	if ip.Is6() {
		family = "udp6"
	}
	dialed, err := net.Dial(family, remote.String())
	if err != nil {
		return remote, local, err
	}
	source, ok := dialed.LocalAddr().(*net.UDPAddr)
	if !ok {
		_ = dialed.Close()
		return remote, local, errors.New("tsubasa: unexpected local address type")
	}
	sourceIP := append(net.IP(nil), source.IP...)
	_ = dialed.Close()
	parsed, ok := netip.AddrFromSlice(sourceIP)
	if !ok || !parsed.IsValid() {
		return remote, local, errors.New("tsubasa: invalid local address")
	}
	local = parsed.Unmap()
	if local.Is4() != remote.Addr().Is4() {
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

// tlsRecordLen 回傳 b 開頭那段完整 TLS 應用資料 record 的總長度（含 5 位元組
// 標頭）；不是應用資料、長度為零或整個 buffer 還沒收完整時回傳 0。
func tlsRecordLen(b []byte) int {
	if len(b) < 5 || b[0] != 0x17 || binary.BigEndian.Uint16(b[1:3]) != 0x0303 {
		return 0
	}
	body := int(binary.BigEndian.Uint16(b[3:5]))
	if body == 0 || 5+body >= len(b) {
		return 0
	}
	return 5 + body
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
	data := c.pending
	if size := tlsRecordLen(data); size > 0 {
		data = data[:size]
	}
	n := copy(b, data)
	if n < len(data) {
		c.pending = c.pending[n:]
	} else if len(data) < len(c.pending) {
		c.pending = c.pending[len(data):]
	} else {
		c.pending = nil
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
