//go:build !no_tsubasa

package tsubasa

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// stubConn is a minimal net.Conn whose Read can run a callback (for example to
// cancel the dial context) and whose Close records that it was called.
type stubConn struct {
	closed  atomic.Bool
	onRead  func()
	readErr error
}

func (c *stubConn) Read([]byte) (int, error) {
	if c.onRead != nil {
		c.onRead()
		c.onRead = nil
	}
	if c.readErr != nil {
		return 0, c.readErr
	}
	return 0, io.EOF
}

func (c *stubConn) Write(b []byte) (int, error)      { return len(b), nil }
func (c *stubConn) Close() error                     { c.closed.Store(true); return nil }
func (c *stubConn) LocalAddr() net.Addr              { return &net.UDPAddr{} }
func (c *stubConn) RemoteAddr() net.Addr             { return &net.UDPAddr{} }
func (c *stubConn) SetDeadline(time.Time) error      { return nil }
func (c *stubConn) SetReadDeadline(time.Time) error  { return nil }
func (c *stubConn) SetWriteDeadline(time.Time) error { return nil }

func TestHandshakeFirstPathCancelClosesRemaining(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	conns := []*stubConn{{}, {}, {}}
	paths, keys, err := handshakeFirstPath(ctx, []net.Conn{conns[0], conns[1], conns[2]}, func(context.Context, net.Conn) (*sessionKeys, error) {
		return nil, context.Canceled
	})
	if paths != nil || keys != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: paths=%v keys=%v err=%v", paths, keys, err)
	}
	for i, conn := range conns {
		if !conn.closed.Load() {
			t.Fatalf("path %d left open after context cancellation", i)
		}
	}
}

func TestDialWithFailureClosesAllPaths(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var conns []*stubConn
	dial := func(context.Context, string) (net.Conn, error) {
		conn := &stubConn{readErr: context.Canceled}
		conn.onRead = cancel
		conns = append(conns, conn)
		return conn, nil
	}
	cfg := &Config{
		Password: "dial-cancel-test", Paths: 3, MTU: 1200,
		Look: "quic", LookName: "www.example.org", Transport: "udp",
	}
	c, err := cfg.dialWith(ctx, cfg.Paths, nil, dial)
	if c != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("dial: client=%v err=%v", c, err)
	}
	if len(conns) != cfg.Paths {
		t.Fatalf("dialled %d paths, want %d", len(conns), cfg.Paths)
	}
	for i, conn := range conns {
		if !conn.closed.Load() {
			t.Fatalf("path %d leaked after cancelled dial", i)
		}
	}
}

func TestJoinLookPathsCancelClosesKept(t *testing.T) {
	psk := []byte("join-look-cancel-psk-0123456789")
	for _, tc := range []struct {
		name string
		join func(context.Context, []net.Conn, []byte, string, uint32, uint64) ([]net.Conn, error)
	}{
		{"quic", joinQuicLookPaths},
		{"tls", joinTLSLookPaths},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			kept := &stubConn{}
			fail := &stubConn{readErr: context.Canceled}
			fail.onRead = cancel
			rest := &stubConn{}
			paths, err := tc.join(ctx, []net.Conn{kept, fail, rest}, psk, "www.example.org", 9, clientCaps)
			if paths != nil || !errors.Is(err, context.Canceled) {
				t.Fatalf("join: paths=%v err=%v", paths, err)
			}
			for name, conn := range map[string]*stubConn{"kept": kept, "fail": fail, "rest": rest} {
				if !conn.closed.Load() {
					t.Fatalf("%s path leaked after context cancellation", name)
				}
			}
		})
	}
}
