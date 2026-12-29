package outbound

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
)

type sudokuTestAddr string

func (a sudokuTestAddr) Network() string { return "tcp" }
func (a sudokuTestAddr) String() string  { return string(a) }

type sudokuTestConn struct {
	writeErr error
	closes   atomic.Int32
}

func (c *sudokuTestConn) Read([]byte) (int, error) {
	return 0, io.EOF
}

func (c *sudokuTestConn) Write([]byte) (int, error) {
	if c.writeErr != nil {
		return 0, c.writeErr
	}
	return 0, nil
}

func (c *sudokuTestConn) Close() error {
	c.closes.Add(1)
	return nil
}

func (c *sudokuTestConn) LocalAddr() net.Addr              { return sudokuTestAddr("local") }
func (c *sudokuTestConn) RemoteAddr() net.Addr             { return sudokuTestAddr("remote") }
func (c *sudokuTestConn) SetDeadline(time.Time) error      { return nil }
func (c *sudokuTestConn) SetReadDeadline(time.Time) error  { return nil }
func (c *sudokuTestConn) SetWriteDeadline(time.Time) error { return nil }

type sudokuTestDialer struct {
	conn net.Conn
}

func (d *sudokuTestDialer) DialContext(context.Context, string, string) (net.Conn, error) {
	return d.conn, nil
}

func (d *sudokuTestDialer) ListenPacket(context.Context, string, string, netip.AddrPort) (net.PacketConn, error) {
	return nil, errors.New("not supported")
}

func TestSudokuDialAndHandshakeClosesRawConnOnHandshakeFailure(t *testing.T) {
	adapter, err := NewSudoku(SudokuOption{
		Name:   "sudoku-test",
		Server: "127.0.0.1",
		Port:   443,
		Key:    "test-key",
	})
	if err != nil {
		t.Fatalf("NewSudoku: %v", err)
	}
	defer adapter.Close()

	raw := &sudokuTestConn{writeErr: errors.New("write failed")}
	adapter.dialer = &sudokuTestDialer{conn: raw}

	cfg := adapter.baseConf
	cfg.TargetAddress = "example.com:80"
	conn, err := adapter.dialAndHandshake(context.Background(), &cfg)
	if err == nil {
		t.Fatal("dialAndHandshake succeeded, want handshake error")
	}
	if conn != nil {
		t.Fatalf("dialAndHandshake returned conn %v, want nil", conn)
	}
	if got := raw.closes.Load(); got != 1 {
		t.Fatalf("raw conn close count = %d, want 1", got)
	}
}

func TestSudokuNestedHTTPMaskDisablePresence(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }
	newBase := func() SudokuOption {
		return SudokuOption{
			Name:   "sudoku-test",
			Server: "127.0.0.1",
			Port:   443,
			Key:    "test-key",
		}
	}

	// Omitted nested disable must not override the top-level http-mask option.
	option := newBase()
	option.HTTPMask = boolPtr(true)
	option.HTTPMaskOptions = &SudokuHTTPMaskOptions{Mode: "stream"}
	adapter, err := NewSudoku(option)
	if err != nil {
		t.Fatalf("NewSudoku: %v", err)
	}
	if adapter.baseConf.DisableHTTPMask {
		t.Fatal("omitted nested httpmask.disable overrode top-level disable-http-mask")
	}
	_ = adapter.Close()

	// An explicitly set nested disable still wins over the top-level option.
	option = newBase()
	option.HTTPMask = boolPtr(true)
	option.HTTPMaskOptions = &SudokuHTTPMaskOptions{Disable: boolPtr(true)}
	adapter, err = NewSudoku(option)
	if err != nil {
		t.Fatalf("NewSudoku: %v", err)
	}
	if !adapter.baseConf.DisableHTTPMask {
		t.Fatal("explicit nested httpmask.disable=true was ignored")
	}
	_ = adapter.Close()

	option = newBase()
	option.HTTPMask = boolPtr(false)
	option.HTTPMaskOptions = &SudokuHTTPMaskOptions{Disable: boolPtr(false)}
	adapter, err = NewSudoku(option)
	if err != nil {
		t.Fatalf("NewSudoku: %v", err)
	}
	if adapter.baseConf.DisableHTTPMask {
		t.Fatal("explicit nested httpmask.disable=false was ignored")
	}
	_ = adapter.Close()
}
