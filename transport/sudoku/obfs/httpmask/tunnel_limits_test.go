package httpmask

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Miku0139oao/aster-core/common/pool"
)

var sessionModes = []struct {
	mode  TunnelMode
	codec sessionCodec
}{
	{mode: TunnelModeStream, codec: streamCodec},
	{mode: TunnelModePoll, codec: pollCodec},
}

// tunnelExchange is one HTTP request handled by a TunnelServer over an
// in-memory connection.
type tunnelExchange struct {
	client net.Conn
	done   chan tunnelExchangeResult
}

type tunnelExchangeResult struct {
	conn net.Conn
	err  error
}

func startTunnelExchange(t *testing.T, server *TunnelServer) *tunnelExchange {
	t.Helper()
	client, raw := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	exchange := &tunnelExchange{client: client, done: make(chan tunnelExchangeResult, 1)}
	go func() {
		_, conn, err := server.HandleConn(raw)
		exchange.done <- tunnelExchangeResult{conn: conn, err: err}
	}()
	return exchange
}

func (e *tunnelExchange) send(t *testing.T, data string) {
	t.Helper()
	if _, err := io.WriteString(e.client, data); err != nil {
		t.Fatalf("send request: %v", err)
	}
}

// finish reads the response and returns it with the conn HandleConn handed out.
func (e *tunnelExchange) finish(t *testing.T) (int, string, net.Conn) {
	t.Helper()
	resp, err := http.ReadResponse(bufio.NewReader(e.client), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	_ = e.client.Close()
	result := <-e.done
	if result.err != nil {
		t.Fatalf("handle conn: %v", result.err)
	}
	return resp.StatusCode, string(body), result.conn
}

// testEarlyHandshake accepts any early payload and leaves the pipe unwrapped.
func testEarlyHandshake(onWrap func(raw net.Conn)) *TunnelServerEarlyHandshake {
	return &TunnelServerEarlyHandshake{
		Prepare: func([]byte) (*PreparedServerEarlyHandshake, error) {
			return &PreparedServerEarlyHandshake{
				ResponsePayload: []byte("server hello"),
				UserHash:        "user",
				WrapConn: func(raw net.Conn) (net.Conn, error) {
					if onWrap != nil {
						onWrap(raw)
					}
					return raw, nil
				},
			}, nil
		},
	}
}

func authorizeTestSession(t *testing.T, server *TunnelServer, mode TunnelMode, early bool) (int, string, net.Conn) {
	t.Helper()
	target := "/session"
	if early {
		target += "?" + tunnelEarlyDataQueryKey + "=" + base64.RawURLEncoding.EncodeToString([]byte("client hello"))
	}
	exchange := startTunnelExchange(t, server)
	exchange.send(t, fmt.Sprintf("GET %s HTTP/1.1\r\nHost: example.com\r\nX-Sudoku-Tunnel: %s\r\n\r\n", target, mode))
	return exchange.finish(t)
}

func openTestSession(t *testing.T, server *TunnelServer, mode TunnelMode, early bool) (string, net.Conn) {
	t.Helper()
	status, body, conn := authorizeTestSession(t, server, mode, early)
	if status != http.StatusOK || conn == nil {
		t.Fatalf("authorize = %d %q, want a session", status, body)
	}
	authorized, err := parseAuthorizeResponse([]byte(body))
	if err != nil {
		t.Fatalf("parse authorize response: %v", err)
	}
	t.Cleanup(func() { server.sessionClose(authorized.token) })
	return authorized.token, conn
}

func uploadRequestHeader(mode TunnelMode, token string, sequence, length int) string {
	return fmt.Sprintf("POST /api/v1/upload?token=%s&seq=%d HTTP/1.1\r\nHost: example.com\r\nX-Sudoku-Tunnel: %s\r\nContent-Length: %d\r\n\r\n",
		token, sequence, mode, length)
}

func encodeTestUpload(mode TunnelMode, payload string) string {
	if mode == TunnelModePoll {
		return base64.StdEncoding.EncodeToString([]byte(payload)) + "\n"
	}
	return payload
}

func sendTestUpload(t *testing.T, server *TunnelServer, mode TunnelMode, token string, sequence int, payload string) int {
	t.Helper()
	body := encodeTestUpload(mode, payload)
	exchange := startTunnelExchange(t, server)
	exchange.send(t, uploadRequestHeader(mode, token, sequence, len(body))+body)
	status, _, _ := exchange.finish(t)
	return status
}

// keepPulling issues one pull after another, like a connected client, until the
// session is gone.
func keepPulling(server *TunnelServer, token string, codec sessionCodec) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for server.sessionHas(token) {
			client, raw := net.Pipe()
			go func() { _, _ = io.Copy(io.Discard, client) }()
			_, _, _ = server.pull(raw, token, codec)
			_ = client.Close()
		}
	}()
	return done
}

func testSessionCount(server *TunnelServer) int {
	server.mu.Lock()
	defer server.mu.Unlock()
	return len(server.sessions)
}

func TestTunnelServerLimitsSessions(t *testing.T) {
	for _, tt := range sessionModes {
		t.Run(string(tt.mode), func(t *testing.T) {
			var wrapped net.Conn
			server := NewTunnelServer(TunnelServerOptions{
				Mode:           "auto",
				EarlyHandshake: testEarlyHandshake(func(raw net.Conn) { wrapped = raw }),
			})
			if server.maxSessions != maxTunnelSessions {
				t.Fatalf("default session limit = %d, want %d", server.maxSessions, maxTunnelSessions)
			}
			server.maxSessions = 2

			_, first := openTestSession(t, server, tt.mode, false)
			openTestSession(t, server, tt.mode, false)

			for _, early := range []bool{false, true} {
				status, _, conn := authorizeTestSession(t, server, tt.mode, early)
				if status != http.StatusServiceUnavailable || conn != nil {
					t.Fatalf("early=%v: authorize on a full server = %d (conn %v), want 503", early, status, conn)
				}
			}
			pipe := wrapped.(*halfPipeConn)
			if !pipe.peerClosed() || !isClosedPipeChan(pipe.localReadDone) || !isClosedPipeChan(pipe.localWriteDone) {
				t.Fatal("refused session left its pipe open")
			}
			if n := testSessionCount(server); n != 2 {
				t.Fatalf("sessions = %d, want 2", n)
			}

			first.(HandshakeAborter).AbortHandshake()
			openTestSession(t, server, tt.mode, true)
			if status, _, _ := authorizeTestSession(t, server, tt.mode, false); status != http.StatusServiceUnavailable {
				t.Fatalf("authorize after refilling the server = %d, want 503", status)
			}
		})
	}
}

func TestTunnelServerUploadDeadline(t *testing.T) {
	for _, tt := range sessionModes {
		t.Run(string(tt.mode), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := NewTunnelServer(TunnelServerOptions{Mode: "auto", EarlyHandshake: testEarlyHandshake(nil)})
				token, conn := openTestSession(t, server, tt.mode, true)

				parts := []string{"first ", "second ", "third"}
				want := strings.Join(parts, "")
				received := make(chan string, 1)
				go func() {
					buf := make([]byte, len(want))
					n, _ := io.ReadFull(conn, buf)
					received <- string(buf[:n])
				}()

				// A body that stops arriving ends its request, not the session.
				start := time.Now()
				stalled := startTunnelExchange(t, server)
				stalled.send(t, uploadRequestHeader(tt.mode, token, 1, streamMaxBatchBytes)+"x")
				if status, _, _ := stalled.finish(t); status != http.StatusRequestTimeout {
					t.Fatalf("stalled upload = %d, want 408", status)
				}
				if elapsed := time.Since(start); elapsed < uploadBodyTimeout || elapsed > uploadBodyTimeout+time.Second {
					t.Fatalf("stalled upload ended after %v, want %v", elapsed, uploadBodyTimeout)
				}
				if !server.sessionHas(token) {
					t.Fatal("stalled upload removed the session")
				}

				// The sequence was not used up, and a slow body within the limit is accepted.
				body := encodeTestUpload(tt.mode, parts[0])
				slow := startTunnelExchange(t, server)
				slow.send(t, uploadRequestHeader(tt.mode, token, 1, len(body))+body[:2])
				time.Sleep(uploadBodyTimeout - time.Second)
				slow.send(t, body[2:])
				if status, _, _ := slow.finish(t); status != http.StatusOK {
					t.Fatalf("slow upload = %d, want 200", status)
				}
				for i, part := range parts[1:] {
					if status := sendTestUpload(t, server, tt.mode, token, i+2, part); status != http.StatusOK {
						t.Fatalf("upload %d = %d, want 200", i+2, status)
					}
				}
				if got := <-received; got != want {
					t.Fatalf("tunnel received %q, want %q", got, want)
				}
			})
		})
	}
}

func TestAbortHandshakeRemovesSession(t *testing.T) {
	for _, tt := range sessionModes {
		for _, early := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/early=%v", tt.mode, early), func(t *testing.T) {
				server := NewTunnelServer(TunnelServerOptions{Mode: "auto", EarlyHandshake: testEarlyHandshake(nil)})
				token, conn := openTestSession(t, server, tt.mode, early)
				other, _ := openTestSession(t, server, tt.mode, early)

				if userHash, ok := EarlyHandshakeUserHash(conn); ok != early || (early && userHash != "user") {
					t.Fatalf("early handshake user = (%q, %v)", userHash, ok)
				}
				if _, ok := conn.(interface{ CloseRead() error }); !ok {
					t.Fatal("conn lost CloseRead")
				}
				if _, ok := conn.(interface{ CloseWrite() error }); !ok {
					t.Fatal("conn lost CloseWrite")
				}
				if err := conn.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
					t.Fatalf("set read deadline: %v", err)
				}
				if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("read past the deadline = %v", err)
				}

				if err := conn.Close(); err != nil {
					t.Fatalf("close: %v", err)
				}
				if !server.sessionHas(token) {
					t.Fatal("Close removed the session")
				}

				aborter, ok := conn.(interface{ AbortHandshake() })
				if !ok {
					t.Fatal("conn does not implement AbortHandshake")
				}
				for range 2 {
					aborter.AbortHandshake()
					if server.sessionHas(token) {
						t.Fatal("AbortHandshake kept the session")
					}
				}
				if !server.sessionHas(other) {
					t.Fatal("AbortHandshake removed another session")
				}
			})
		}
	}
}

func TestAbortHandshakeEndsPull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := NewTunnelServer(TunnelServerOptions{Mode: "stream"})
		token, conn := openTestSession(t, server, TunnelModeStream, false)
		start := time.Now()
		pulls := keepPulling(server, token, streamCodec)
		synctest.Wait()

		conn.(HandshakeAborter).AbortHandshake()
		<-pulls
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("pull ended %v after the abort", elapsed)
		}
	})
}

func TestAbortHandshakeWithoutSession(t *testing.T) {
	client, peer := newHalfPipe()
	defer client.Close()
	defer peer.Close()

	wrapEarlyHandshakeConn(client, "user").(HandshakeAborter).AbortHandshake()
	if peer.peerClosed() {
		t.Fatal("AbortHandshake closed a conn that has no session")
	}
}

func TestUnfinishedHandshakeExpires(t *testing.T) {
	for _, tt := range sessionModes {
		t.Run(string(tt.mode), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := NewTunnelServer(TunnelServerOptions{Mode: "auto"})
				start := time.Now()
				token, conn := openTestSession(t, server, tt.mode, false)
				pulls := keepPulling(server, token, tt.codec)
				received := make(chan struct{})
				go func() {
					defer close(received)
					_, _ = io.Copy(io.Discard, conn)
				}()

				// Neither the pulls nor steady uploads extend the limit.
				for sequence := 1; server.sessionHas(token) && sequence <= 60; sequence++ {
					status := sendTestUpload(t, server, tt.mode, token, sequence, "x")
					if status != http.StatusOK && time.Since(start) < handshakeSessionTTL {
						t.Fatalf("upload %d = %d, want 200", sequence, status)
					}
					time.Sleep(time.Second)
				}
				if elapsed := time.Since(start); elapsed < handshakeSessionTTL || elapsed > handshakeSessionTTL+2*time.Second {
					t.Fatalf("unfinished session lasted %v, want %v", elapsed, handshakeSessionTTL)
				}
				<-pulls
				<-received
			})
		})
	}
}

func TestFinishedHandshakeOutlivesShortLimit(t *testing.T) {
	for _, tt := range sessionModes {
		for _, early := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/early=%v", tt.mode, early), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					server := NewTunnelServer(TunnelServerOptions{Mode: "auto", EarlyHandshake: testEarlyHandshake(nil)})
					token, conn := openTestSession(t, server, tt.mode, early)
					if !early {
						client, raw := net.Pipe()
						go func() { _, _ = io.Copy(io.Discard, client) }()
						pulled := make(chan struct{})
						go func() {
							defer close(pulled)
							_, _, _ = server.pull(raw, token, tt.codec)
						}()
						if _, err := conn.Write([]byte("server hello")); err != nil {
							t.Fatalf("write server hello: %v", err)
						}
						<-pulled
					}

					time.Sleep(handshakeSessionTTL + time.Second)
					if !server.sessionHas(token) {
						t.Fatal("session with a finished handshake was removed by the handshake limit")
					}
					time.Sleep(server.sessionTTL)
					if server.sessionHas(token) {
						t.Fatal("idle session was not removed after the session TTL")
					}
				})
			})
		}
	}
}

func TestHandshakeTimeoutExtendsUnfinishedSession(t *testing.T) {
	tests := []struct {
		timeout time.Duration
		want    time.Duration
	}{
		{timeout: 0, want: 20 * time.Second},
		{timeout: 5 * time.Second, want: 20 * time.Second},
		{timeout: 15 * time.Second, want: 20 * time.Second},
		{timeout: time.Minute, want: 65 * time.Second},
		{timeout: 3 * time.Minute, want: 185 * time.Second}, // beyond the idle TTL
	}
	for _, tt := range tests {
		t.Run(tt.timeout.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := NewTunnelServer(TunnelServerOptions{Mode: "stream", HandshakeTimeout: tt.timeout})
				token, _ := openTestSession(t, server, TunnelModeStream, false)
				pulls := keepPulling(server, token, streamCodec)

				time.Sleep(tt.want - time.Second)
				if !server.sessionHas(token) {
					t.Fatalf("session was removed before %v", tt.want)
				}
				time.Sleep(2 * time.Second)
				if server.sessionHas(token) {
					t.Fatalf("session was kept past %v", tt.want)
				}
				<-pulls
			})
		})
	}
}

type uploadReaderFunc func(p []byte) (int, error)

func (f uploadReaderFunc) Read(p []byte) (int, error) { return f(p) }

func TestReadUploadPresizeIsBounded(t *testing.T) {
	for _, length := range []int64{presizedUploadBytes - 1, presizedUploadBytes, streamMaxBatchBytes, maxUploadBytes, math.MaxInt64} {
		offered := 0
		buf, err := readUpload(uploadReaderFunc(func(p []byte) (int, error) {
			offered = len(p)
			return 0, io.EOF
		}), length, maxUploadBytes+1)
		if err != nil || len(buf) != 0 {
			t.Fatalf("declared length %d: read %d bytes, err %v", length, len(buf), err)
		}
		if offered == 0 || offered > 16<<10 {
			t.Fatalf("declared length %d: %d bytes allocated before any arrived, want at most 16 KiB", length, offered)
		}
		_ = pool.Put(buf)
	}
}

func TestReadUploadFullBatchGrowsOnce(t *testing.T) {
	want := bytes.Repeat([]byte("0123456789abcdef"), streamMaxBatchBytes/16)
	got, err := readUpload(bytes.NewReader(want), int64(len(want)), maxUploadBytes+1)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("read %d bytes, err %v, want %d bytes", len(got), err, len(want))
	}
	if cap(got) >= 2*len(want) {
		t.Fatalf("buffer grew to %d bytes to find the end of a %d byte body", cap(got), len(want))
	}
	_ = pool.Put(got)
}
