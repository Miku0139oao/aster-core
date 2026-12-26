//go:build !no_tsubasa

package tsubasa

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/aster-core/common/net/deadline"
)

// A session carried through a relay chain (protocol section 5.7/5.9, and the
// carried-session channel used by tsubasa's relays). The outer session is made
// to the first relay (or a server's -carry-listen port) under the chain's
// password; inner session packets are passed in bare STREAM frames keyed by a
// two-byte channel number. The inner session is end to end under Password.

const (
	viaCarriedOverhead = 74 // reference hopCost (72) + carryHdr (2)
	viaChannel         = 1
)

type viaOuter struct {
	paths      []net.Conn
	keys       *sessionKeys
	look       lookShaper
	recv       chan []byte
	done       chan struct{}
	closeOne   sync.Once
	writeMu    sync.Mutex
	nextPath   int
	roundRobin atomic.Bool
}

func (o *viaOuter) close() {
	o.closeOne.Do(func() {
		close(o.done)
		for _, c := range o.paths {
			_ = c.Close()
		}
	})
}

func (o *viaOuter) sendFrame(frame []byte) error {
	select {
	case <-o.done:
		return net.ErrClosed
	default:
	}
	o.writeMu.Lock()
	defer o.writeMu.Unlock()
	path := 0
	if len(o.paths) > 1 && o.roundRobin.Load() {
		path = o.nextPath % len(o.paths)
		o.nextPath = (path + 1) % len(o.paths)
	}
	pkt, err := o.keys.seal(byte(path), frame)
	if err == nil && o.look != nil {
		pkt, err = o.look.wrapClient(pkt)
	}
	if err != nil {
		return err
	}
	_, err = o.paths[path].Write(pkt)
	return err
}

func (o *viaOuter) sendInner(pkt []byte) error {
	if len(pkt) > 0xffff {
		return errors.New("tsubasa: carried packet too large")
	}
	frame := make([]byte, 7+len(pkt))
	frame[0] = 0x0f // link STREAM frame
	binary.BigEndian.PutUint16(frame[1:3], uint16(len(pkt)))
	binary.BigEndian.PutUint32(frame[3:7], viaChannel)
	copy(frame[7:], pkt)
	return o.sendFrame(frame)
}

// handleFrame parses one outer link frame. With CapCarry a carried session is
// sent bare in STREAM frames whose token is the channel; a peer that does not
// take bare wraps the two-byte channel in DATA frames.
func (o *viaOuter) handleFrame(frame []byte) {
	if len(frame) == 0 {
		return
	}
	body := frame
	if frame[0]&0x80 != 0 { // fields are behind the frame, length-suffixed
		if len(frame) < 3 {
			return
		}
		end := len(frame) - 2
		l := int(binary.BigEndian.Uint16(frame[end:]))
		start := end - l
		if start < 1 || start > end {
			return
		}
		body = frame[:start]
	}
	for len(body) >= 7 && body[0]&0x3f == 0x07 { // FECDATA: generation u32 | index u16 | inner frame
		body = body[7:]
	}
	if len(body) == 0 {
		return
	}
	switch body[0] & 0x3f {
	case 0x0f: // STREAM: length u16 | token u32 | payload
		if len(body) < 7 {
			return
		}
		n := int(binary.BigEndian.Uint16(body[1:3]))
		token := binary.BigEndian.Uint32(body[3:7])
		if n > len(body)-7 || token != viaChannel || n == 0 {
			return
		}
		data := append([]byte(nil), body[7:7+n]...)
		select {
		case o.recv <- data:
		default:
		}
	case 0x01, 0x14: // DATA / DATA short: fallback channel prefix
		var data []byte
		if body[0]&0x3f == 0x14 {
			if len(body) < 4 {
				return
			}
			data = body[4:]
		} else {
			if len(body) < 7 {
				return
			}
			n := int(binary.BigEndian.Uint16(body[1:3]))
			if n > len(body)-7 {
				return
			}
			data = body[7 : 7+n]
		}
		if len(data) < 2 || binary.BigEndian.Uint16(data[:2]) != viaChannel {
			return
		}
		copyData := append([]byte(nil), data[2:]...)
		select {
		case o.recv <- copyData:
		default:
		}
	}
}

func (o *viaOuter) readLoop(conn net.Conn) {
	defer o.close()
	buf := make([]byte, 65535)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			return
		}
		packet := buf[:n]
		if o.look != nil {
			packet, err = o.look.unwrapServer(packet)
			if err != nil {
				continue
			}
		}
		_, _, frame, err := o.keys.open(packet)
		if err != nil {
			continue
		}
		o.handleFrame(frame)
	}
}

func (o *viaOuter) keepalive() {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-o.done:
			return
		case <-t.C:
			if err := o.sendFrame([]byte{0x43}); err != nil {
				return
			}
		}
	}
}

type viaConn struct {
	outer         *viaOuter
	readDeadline  deadline.PipeDeadline
	writeDeadline deadline.PipeDeadline
	closeOnce     sync.Once
}

func (c *viaConn) Read(b []byte) (int, error) {
	timeout := c.readDeadline.Wait()
	for {
		select {
		case <-timeout:
			return 0, os.ErrDeadlineExceeded
		case <-c.outer.done:
			return 0, net.ErrClosed
		case d := <-c.outer.recv:
			n := copy(b, d)
			return n, nil
		}
	}
}

func (c *viaConn) Write(b []byte) (int, error) {
	select {
	case <-c.outer.done:
		return 0, net.ErrClosed
	case <-c.writeDeadline.Wait():
		return 0, os.ErrDeadlineExceeded
	default:
	}
	if err := c.outer.sendInner(b); err != nil {
		return 0, err
	}
	return len(b), nil
}

func (c *viaConn) Close() error {
	c.closeOnce.Do(func() {
		c.outer.close()
		c.readDeadline.Set(time.Time{})
		c.writeDeadline.Set(time.Time{})
	})
	return nil
}

func (c *viaConn) LocalAddr() net.Addr {
	if len(c.outer.paths) > 0 {
		return c.outer.paths[0].LocalAddr()
	}
	return &net.UDPAddr{}
}

func (c *viaConn) RemoteAddr() net.Addr {
	if len(c.outer.paths) > 0 {
		return c.outer.paths[0].RemoteAddr()
	}
	return &net.UDPAddr{}
}

func (c *viaConn) SetDeadline(t time.Time) error {
	c.readDeadline.Set(t)
	c.writeDeadline.Set(t)
	return nil
}

func (c *viaConn) SetReadDeadline(t time.Time) error  { c.readDeadline.Set(t); return nil }
func (c *viaConn) SetWriteDeadline(t time.Time) error { c.writeDeadline.Set(t); return nil }

// dialVia establishes the carried session. paths contains the dialled first-hop
// sockets; hopPSK is the first relay's key and psk the end server's key.
func dialVia(ctx context.Context, cfg *Config, paths []net.Conn, psk, hopPSK []byte) (*Client, error) {
	if len(paths) == 0 {
		return nil, errors.New("tsubasa: no relay path")
	}
	outerCaps := uint64(capKEM | capCarry)
	var keys *sessionKeys
	var look lookShaper
	var err error
	if cfg.Look == "quic" {
		paths, keys, err = handshakeFirstPath(ctx, paths, func(actx context.Context, conn net.Conn) (*sessionKeys, error) {
			return lookQuicHandshakeCaps(actx, conn, hopPSK, cfg.LookName, nil, outerCaps)
		})
		if err != nil {
			return nil, err
		}
		paths, err = joinQuicLookPaths(ctx, paths, hopPSK, cfg.LookName, keys.id, outerCaps)
		if err != nil {
			return nil, err
		}
		look, err = newLookQuicShaper(hopPSK, keys.id)
		if err != nil {
			return nil, err
		}
	} else if cfg.Look == "tls" {
		var tlsLook *lookTLSState
		paths, keys, err = handshakeFirstPath(ctx, paths, func(actx context.Context, conn net.Conn) (k *sessionKeys, e error) {
			k, tlsLook, e = lookTLSHandshakeCaps(actx, conn, hopPSK, cfg.LookName, nil, outerCaps)
			return k, e
		})
		if err != nil {
			return nil, err
		}
		paths, err = joinTLSLookPaths(ctx, paths, hopPSK, cfg.LookName, keys.id, outerCaps)
		if err != nil {
			return nil, err
		}
		look = tlsLook
	} else {
		paths, keys, err = handshakeFirstPath(ctx, paths, func(actx context.Context, conn net.Conn) (*sessionKeys, error) {
			return handshakeWithCaps(actx, conn, hopPSK, cfg.Obfs, cfg.ObfsPrefix, outerCaps)
		})
		if err != nil {
			return nil, err
		}
	}
	if keys.caps&capCarry == 0 {
		return nil, errors.New("tsubasa: relay does not carry sessions (need CapCarry)")
	}
	outer := &viaOuter{
		paths: paths, keys: keys, look: look,
		recv: make(chan []byte, 1024), done: make(chan struct{}),
	}
	for _, conn := range paths {
		go outer.readLoop(conn)
	}
	go outer.keepalive()

	vc := &viaConn{
		outer:         outer,
		readDeadline:  deadline.MakePipeDeadline(),
		writeDeadline: deadline.MakePipeDeadline(),
	}
	innerKeys, err := handshake(ctx, vc, psk, false, "")
	if err != nil {
		_ = vc.Close()
		return nil, err
	}
	if ctx.Err() != nil {
		_ = vc.Close()
		return nil, ctx.Err()
	}
	var token [4]byte
	if _, err := rand.Read(token[:]); err != nil {
		_ = vc.Close()
		return nil, err
	}
	budget := cfg.MTU - viaCarriedOverhead - 28 - 7
	if budget < 256 {
		_ = vc.Close()
		return nil, errors.New("tsubasa: mtu too small for a carried session")
	}
	c := &Client{
		paths: []net.Conn{vc}, keys: innerKeys, token: binary.BigEndian.Uint32(token[:]),
		budget: budget, fec: cfg.FEC,
		done: make(chan struct{}), wake: make(chan struct{}), out: make(chan outgoing, 1024),
		flows: make(map[uint64]*stream), initialMax: streamWindow, connMax: connWindow,
		lastRecv: time.Now(), ackEvery: defaultAckEvery, ackDelay: defaultAckDelay,
	}
	outer.roundRobin.Store(true)
	c.sender.init()
	c.queue(0, []byte{0x43})
	go c.writeLoop()
	go c.maintenance()
	go c.readLoop(vc)
	return c, nil
}
