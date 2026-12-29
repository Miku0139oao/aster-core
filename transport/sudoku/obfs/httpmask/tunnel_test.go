package httpmask

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/common/pool"
	"github.com/Miku0139oao/aster-core/component/ca"

	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
	mhttp "github.com/metacubex/http"
	"github.com/metacubex/http/http2"
	"github.com/metacubex/http/httputil"
	"github.com/metacubex/tls"
)

type roundTripFunc func(*mhttp.Request) (*mhttp.Response, error)

func (f roundTripFunc) RoundTrip(req *mhttp.Request) (*mhttp.Response, error) {
	return f(req)
}

func TestEarlyHandshakeConnPreservesHalfClose(t *testing.T) {
	client, peer := newHalfPipe()
	defer client.Close()
	defer peer.Close()

	wrapped := wrapEarlyHandshakeConn(client, "user")
	if err := wrapped.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
		t.Fatalf("close write: %v", err)
	}
	var one [1]byte
	if n, err := peer.Read(one[:]); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("peer read = (%d, %v), want EOF", n, err)
	}

	response := make([]byte, len("response"))
	go func() { _, _ = peer.Write([]byte("response")) }()
	if _, err := io.ReadFull(wrapped, response); err != nil {
		t.Fatalf("read after close write: %v", err)
	}
}

func TestTunnelHalfClosePreservesResponse(t *testing.T) {
	tests := []struct {
		name string
		dial func(context.Context, string, TunnelDialOptions) (net.Conn, error)
	}{
		{name: "stream", dial: dialStream},
		{name: "poll", dial: dialPoll},
		{name: "auto", dial: DialTunnel},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := NewTunnelServer(TunnelServerOptions{
				Mode:            "auto",
				PullReadTimeout: 50 * time.Millisecond,
				SessionTTL:      2 * time.Second,
			})
			addr, stop, tunnels := startTestTunnelServer(t, server)
			defer stop()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, err := tt.dial(ctx, addr, TunnelDialOptions{
				Mode:        tt.name,
				DialContext: (&net.Dialer{}).DialContext,
			})
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer conn.Close()

			tunnel := <-tunnels
			defer tunnel.Close()

			request := []byte("request body")
			response := []byte("response after request EOF")
			serverDone := make(chan error, 1)
			go func() {
				got, err := io.ReadAll(tunnel)
				if err == nil && !bytes.Equal(got, request) {
					err = io.ErrUnexpectedEOF
				}
				if err == nil {
					_, err = tunnel.Write(response)
				}
				if err == nil {
					err = tunnel.(interface{ CloseWrite() error }).CloseWrite()
				}
				serverDone <- err
			}()

			if _, err := conn.Write(request); err != nil {
				t.Fatalf("write request: %v", err)
			}
			if err := conn.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
				t.Fatalf("close write: %v", err)
			}
			got, err := io.ReadAll(conn)
			if err != nil {
				t.Fatalf("read response: %v", err)
			}
			if !bytes.Equal(got, response) {
				t.Fatalf("response mismatch: got %q want %q", got, response)
			}
			if err := <-serverDone; err != nil {
				t.Fatalf("server: %v", err)
			}
		})
	}
}

func TestQueuedConnReadEOFDrainsBufferedPayload(t *testing.T) {
	conn := &queuedConn{
		rxc:     make(chan []byte, 1),
		closed:  make(chan struct{}),
		readEOF: make(chan struct{}),
	}
	conn.rxc <- []byte("final payload")
	conn.markReadEOF()

	got := make([]byte, len("final payload"))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("read final payload: %v", err)
	}
	if string(got) != "final payload" {
		t.Fatalf("final payload = %q", got)
	}
	var one [1]byte
	if n, err := conn.Read(one[:]); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("read after final payload = (%d, %v), want EOF", n, err)
	}
}

func TestUploadURLMatchesQueryEncoding(t *testing.T) {
	for _, token := range []string{"T-k_9", "a+b/c=", "sp ace&x=y", "é"} {
		pushURL := "https://h.test/root/api/v1/upload?token=" + url.QueryEscape(token)
		u, err := url.Parse(pushURL)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		q.Set(tunnelUploadSequenceQuery, "7")
		u.RawQuery = q.Encode()
		if got := uploadURL(pushURL, 7); got != u.String() {
			t.Fatalf("token %q: uploadURL = %q, want %q", token, got, u.String())
		}
	}
}

func TestQueuedConnRecyclesDrainedPooledPayload(t *testing.T) {
	conn := &queuedConn{
		rxc:    make(chan []byte, 1),
		closed: make(chan struct{}),
	}
	conn.rxc <- pool.Get(streamPullChunkBytes)[:100]

	var buf [60]byte
	if _, err := conn.Read(buf[:]); err != nil {
		t.Fatal(err)
	}
	if conn.readPayload == nil {
		t.Fatal("payload released with 40 bytes still unread")
	}
	if n, err := conn.Read(buf[:]); n != 40 || err != nil {
		t.Fatalf("second read = (%d, %v), want 40 bytes", n, err)
	}
	if conn.readPayload != nil {
		t.Fatal("drained payload still held by the conn")
	}
}

func TestSendSessionControlRetriesTransportEOF(t *testing.T) {
	var calls atomic.Int32
	client := &mhttp.Client{Transport: roundTripFunc(func(req *mhttp.Request) (*mhttp.Response, error) {
		if req.Method != mhttp.MethodPost || req.URL.Query().Get("fin") != "1" {
			t.Fatalf("unexpected control request: %s %s", req.Method, req.URL)
		}
		if calls.Add(1) == 1 {
			return nil, io.EOF
		}
		return &mhttp.Response{
			StatusCode: mhttp.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader("OK")),
			Header:     make(mhttp.Header),
		}, nil
	})}

	if err := sendSessionControl(
		client,
		"http://example/api/v1/upload?token=session&fin=1",
		"example",
		TunnelModeStream,
	); err != nil {
		t.Fatalf("send session control: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("control calls = %d, want 2", calls.Load())
	}
}

func TestTunnelServerSessionControlIsIdempotent(t *testing.T) {
	for _, mode := range []TunnelMode{TunnelModeStream, TunnelModePoll} {
		for _, control := range []string{"fin", "close"} {
			t.Run(string(mode)+"/"+control, func(t *testing.T) {
				server := NewTunnelServer(TunnelServerOptions{
					Mode:                "auto",
					PassThroughOnReject: true,
				})
				clientConn, serverConn := net.Pipe()
				defer clientConn.Close()

				done := make(chan struct {
					result HandleResult
					err    error
				}, 1)
				go func() {
					result, _, err := server.HandleConn(serverConn)
					done <- struct {
						result HandleResult
						err    error
					}{result: result, err: err}
				}()

				request := fmt.Sprintf(
					"POST /api/v1/upload?token=already-closed&%s=1 HTTP/1.1\r\n"+
						"Host: example.com\r\n"+
						"X-Sudoku-Tunnel: %s\r\n"+
						"Content-Length: 0\r\n\r\n",
					control, mode,
				)
				if _, err := io.WriteString(clientConn, request); err != nil {
					t.Fatalf("write control request: %v", err)
				}
				response, err := http.ReadResponse(bufio.NewReader(clientConn), &http.Request{Method: http.MethodPost})
				if err != nil {
					t.Fatalf("read control response: %v", err)
				}
				_ = response.Body.Close()
				result := <-done
				if result.err != nil {
					t.Fatalf("handle control request: %v", result.err)
				}
				if result.result != HandleDone {
					t.Fatalf("control result = %v, want HandleDone", result.result)
				}
				if response.StatusCode != http.StatusOK {
					t.Fatalf("control status = %d, want 200", response.StatusCode)
				}
			})
		}
	}
}

func TestTunnelServerPullTakeoverSerializesReaders(t *testing.T) {
	const token = "pull-takeover"

	appConn, sessionConn := newHalfPipe()
	defer appConn.Close()
	defer sessionConn.Close()

	server := NewTunnelServer(TunnelServerOptions{})
	sess, err := server.sessionAdd(token, sessionConn)
	if err != nil {
		t.Fatalf("add session: %v", err)
	}

	firstClient, firstServer := net.Pipe()
	defer firstClient.Close()
	defer firstServer.Close()
	first, ok := server.beginSessionPull(token, sess, firstServer)
	if !ok || first == nil {
		t.Fatal("first pull did not acquire a lease")
	}

	secondClient, secondServer := net.Pipe()
	defer secondClient.Close()
	defer secondServer.Close()
	secondDone := make(chan *sessionPullLease, 1)
	go func() {
		lease, _ := server.beginSessionPull(token, sess, secondServer)
		secondDone <- lease
	}()

	select {
	case lease := <-secondDone:
		if lease != nil {
			t.Fatal("second pull acquired the lease before takeover completed")
		}
	case <-time.After(25 * time.Millisecond):
	}

	server.endSessionPull(token, sess, first)
	select {
	case second := <-secondDone:
		if second == nil {
			t.Fatal("second pull did not acquire the lease after takeover")
		}
		server.endSessionPull(token, sess, second)
	case <-time.After(time.Second):
		t.Fatal("second pull remained blocked after first lease ended")
	}
}

func TestPullFrameMatchesChunkedWriter(t *testing.T) {
	payload := bytes.Repeat([]byte("sudoku"), 1000)
	for _, n := range []int{1, 2, 3, 255, 4096, len(payload)} {
		p := payload[:n]

		var want bytes.Buffer
		cw := httputil.NewChunkedWriter(&want)
		_, _ = cw.Write(p)
		if got := streamCodec.appendPullFrame(nil, p); !bytes.Equal(got, want.Bytes()) {
			t.Fatalf("stream frame for %d bytes = %q, want %q", n, got, want.Bytes())
		}

		want.Reset()
		_, _ = cw.Write([]byte(base64.StdEncoding.EncodeToString(p)))
		_, _ = cw.Write([]byte("\n"))
		got := pollCodec.appendPullFrame(make([]byte, 0, pollCodec.pullFrameSize(n)), p)
		if !bytes.Equal(got, want.Bytes()) {
			t.Fatalf("poll frame for %d bytes = %q, want %q", n, got, want.Bytes())
		}
		if len(got) > pollCodec.pullFrameSize(n) {
			t.Fatalf("poll frame for %d bytes is %d, over its size bound %d", n, len(got), pollCodec.pullFrameSize(n))
		}
	}
}

func TestReadUploadGrowsPastPresize(t *testing.T) {
	want := bytes.Repeat([]byte("0123456789abcdef"), 20000) // 320 KB: more than the pooled classes and the presize
	for _, length := range []int64{-1, 0, 100, int64(len(want))} {
		got, err := readUpload(bytes.NewReader(want), length, maxUploadBytes+1)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("declared length %d: read %d bytes, err %v, want %d bytes", length, len(got), err, len(want))
		}
		_ = pool.Put(got)
	}
	got, err := readUpload(bytes.NewReader(want), -1, 1000)
	if err != nil || len(got) != 1000 {
		t.Fatalf("limit: read %d bytes, err %v, want 1000", len(got), err)
	}
	_ = pool.Put(got)
}

func TestDecodeUploadLines(t *testing.T) {
	enc := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	got, err := decodeUploadLines([]byte(enc("hello") + "\n\n  \r\n" + enc("w") + "\r\n" + enc("orld")))
	if err != nil || string(got) != "helloworld" {
		t.Fatalf("decode = %q, %v", got, err)
	}
	_ = pool.Put(got)
	if _, err := decodeUploadLines([]byte(enc("ok") + "\n!!!!\n")); err == nil {
		t.Fatal("invalid base64 line was accepted")
	}
}

func TestReadHTTPRequestKeepsReplayAndBody(t *testing.T) {
	raw := "POST /api/v1/upload?token=t HTTP/1.1\r\nHost: x\r\nX-SUDOKU-Tunnel:  poll \r\n" +
		"Content-Length: 5\r\ncontent-length: 9\r\nConnection: keep-alive, Upgrade\r\nUpgrade: WebSocket\r\n\r\nhello"
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	go func() { _, _ = client.Write([]byte(raw)) }()

	br := bufio.NewReader(server)
	req, _, err := readHTTPRequest(server, br, []byte(raw[:4]))
	if err != nil {
		t.Fatalf("readHTTPRequest: %v", err)
	}
	if req.method != "POST" || req.target != "/api/v1/upload?token=t" || req.tunnel != "poll" || req.contentLength != "5" {
		t.Fatalf("parsed request = %+v", req)
	}
	if !req.isWebSocketUpgrade() {
		t.Fatal("upgrade headers were not recognised")
	}
	if got := req.replayPrefix(); !bytes.HasPrefix([]byte(raw), got) || !bytes.HasPrefix(got, []byte(raw[:len(raw)-5])) {
		t.Fatalf("replay prefix = %q", got)
	}
	body, length, err := req.body()
	if err != nil || length != 5 {
		t.Fatalf("body: length %d, err %v", length, err)
	}
	if got, err := io.ReadAll(body); err != nil || string(got) != "hello" {
		t.Fatalf("body = %q, %v", got, err)
	}
}

func TestTunnelServerReapsIdleSession(t *testing.T) {
	const token = "idle-session"

	appConn, sessionConn := newHalfPipe()
	defer appConn.Close()
	defer sessionConn.Close()

	server := NewTunnelServer(TunnelServerOptions{SessionTTL: 20 * time.Millisecond})
	if _, err := server.sessionAdd(token, sessionConn); err != nil {
		t.Fatalf("add session: %v", err)
	}

	// The tunnel read ends once the reaper closes the session pipe.
	readDone := make(chan error, 1)
	go func() {
		_, err := appConn.Read(make([]byte, 1))
		readDone <- err
	}()
	select {
	case <-readDone:
	case <-time.After(5 * time.Second):
		t.Fatal("idle session was not reaped")
	}
	if server.sessionHas(token) {
		t.Fatal("reaped session is still registered")
	}
}

func startTestTunnelServer(t testing.TB, server *TunnelServer) (string, func(), <-chan net.Conn) {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	tunnels := make(chan net.Conn, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			raw, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				result, tunnel, err := server.HandleConn(raw)
				if err != nil {
					_ = raw.Close()
					return
				}
				if result == HandleStartTunnel {
					tunnels <- tunnel
				}
			}()
		}
	}()

	stop := func() {
		_ = listener.Close()
		<-done
	}
	return listener.Addr().String(), stop, tunnels
}

func TestDialSessionRetryBuildsFreshEarlyHandshake(t *testing.T) {
	const respEarly = "resp-early"
	var (
		mu       sync.Mutex
		eds      []string
		attempts int
		handled  [][]byte
	)
	transport := roundTripFunc(func(req *mhttp.Request) (*mhttp.Response, error) {
		mu.Lock()
		attempts++
		n := attempts
		eds = append(eds, req.URL.Query().Get(tunnelEarlyDataQueryKey))
		mu.Unlock()
		if n == 1 {
			return nil, io.EOF
		}
		body := "token=tok\ned=" + base64.RawURLEncoding.EncodeToString([]byte(respEarly)) + "\ncap=" + tunnelUploadSequenceCap
		return &mhttp.Response{
			StatusCode: mhttp.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     make(mhttp.Header),
		}, nil
	})
	client := &mhttp.Client{Transport: transport}
	target := httpClientTarget{scheme: "http", urlHost: "example.test:80", headerHost: "example.test"}
	var created []*ClientEarlyHandshake
	opts := TunnelDialOptions{
		Mode: "stream",
		EarlyHandshakeFactory: func() (*ClientEarlyHandshake, error) {
			hs := &ClientEarlyHandshake{
				RequestPayload: []byte(fmt.Sprintf("payload-%d", len(created)+1)),
				HandleResponse: func(p []byte) error {
					mu.Lock()
					handled = append(handled, append([]byte(nil), p...))
					mu.Unlock()
					return nil
				},
				Ready: func() bool { return true },
			}
			created = append(created, hs)
			return hs, nil
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	info, err := dialSessionWithClient(ctx, client, nil, target, TunnelModeStream, opts, 0)
	if err != nil {
		t.Fatalf("dialSessionWithClient: %v", err)
	}
	if len(created) != 2 {
		t.Fatalf("factory calls = %d, want 2", len(created))
	}
	ed := func(payload string) string { return base64.RawURLEncoding.EncodeToString([]byte(payload)) }
	mu.Lock()
	defer mu.Unlock()
	if len(eds) != 2 || eds[0] != ed("payload-1") || eds[1] != ed("payload-2") {
		t.Fatalf("ed query values = %q, want distinct per-attempt payloads", eds)
	}
	if len(handled) != 1 || string(handled[0]) != respEarly {
		t.Fatalf("handled early responses = %q, want one %q", handled, respEarly)
	}
	if info.earlyHandshake != created[1] {
		t.Fatal("session dial info does not reference the successful attempt's early handshake")
	}
}

func TestDialTunnelAutoFallbackBuildsFreshEarlyHandshake(t *testing.T) {
	var (
		mu           sync.Mutex
		sessionCalls []string
	)
	transport := roundTripFunc(func(req *mhttp.Request) (*mhttp.Response, error) {
		if req.Method == mhttp.MethodGet && strings.HasSuffix(req.URL.Path, "/session") {
			mu.Lock()
			sessionCalls = append(sessionCalls, req.URL.Query().Get(tunnelEarlyDataQueryKey))
			n := len(sessionCalls)
			mu.Unlock()
			if n == 1 {
				return &mhttp.Response{
					StatusCode: mhttp.StatusInternalServerError,
					Status:     "500 Internal Server Error",
					Body:       io.NopCloser(strings.NewReader("boom")),
					Header:     make(mhttp.Header),
				}, nil
			}
			return &mhttp.Response{
				StatusCode: mhttp.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader("token=tok\ncap=" + tunnelUploadSequenceCap)),
				Header:     make(mhttp.Header),
			}, nil
		}
		if req.Method == mhttp.MethodGet {
			return &mhttp.Response{
				StatusCode: mhttp.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader("")),
				Header:     make(mhttp.Header),
			}, nil
		}
		return &mhttp.Response{
			StatusCode: mhttp.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader("OK")),
			Header:     make(mhttp.Header),
		}, nil
	})
	client := &TunnelClient{
		client: &tunnelHTTPClient{client: &mhttp.Client{Transport: transport}, transport: &tunnelHTTPTransport{}},
		target: httpClientTarget{scheme: "http", urlHost: "example.test:80", headerHost: "example.test"},
	}
	var created []*ClientEarlyHandshake
	opts := TunnelDialOptions{
		Mode: "auto",
		EarlyHandshakeFactory: func() (*ClientEarlyHandshake, error) {
			hs := &ClientEarlyHandshake{
				RequestPayload: []byte(fmt.Sprintf("payload-%d", len(created)+1)),
				HandleResponse: func([]byte) error { return nil },
				Ready:          func() bool { return true },
				WrapConn:       func(raw net.Conn) (net.Conn, error) { return raw, nil },
			}
			created = append(created, hs)
			return hs, nil
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := client.DialTunnel(ctx, opts)
	if err != nil {
		t.Fatalf("auto DialTunnel: %v", err)
	}
	_ = conn.Close()

	if len(created) != 2 {
		t.Fatalf("factory calls = %d, want one for stream and one for poll", len(created))
	}
	ed := func(payload string) string { return base64.RawURLEncoding.EncodeToString([]byte(payload)) }
	mu.Lock()
	defer mu.Unlock()
	if len(sessionCalls) != 2 || sessionCalls[0] != ed("payload-1") || sessionCalls[1] != ed("payload-2") {
		t.Fatalf("ed query values = %q, want distinct per-attempt payloads", sessionCalls)
	}
}

func TestDialTunnelAutoFallbackConsumesLegacyEarlyHandshake(t *testing.T) {
	var (
		mu           sync.Mutex
		sessionCalls []string
	)
	transport := roundTripFunc(func(req *mhttp.Request) (*mhttp.Response, error) {
		if req.Method == mhttp.MethodGet && strings.HasSuffix(req.URL.Path, "/session") {
			mu.Lock()
			sessionCalls = append(sessionCalls, req.URL.Query().Get(tunnelEarlyDataQueryKey))
			n := len(sessionCalls)
			mu.Unlock()
			if n == 1 {
				return &mhttp.Response{
					StatusCode: mhttp.StatusInternalServerError,
					Status:     "500 Internal Server Error",
					Body:       io.NopCloser(strings.NewReader("boom")),
					Header:     make(mhttp.Header),
				}, nil
			}
			return &mhttp.Response{
				StatusCode: mhttp.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader("token=tok\ncap=" + tunnelUploadSequenceCap)),
				Header:     make(mhttp.Header),
			}, nil
		}
		if req.Method == mhttp.MethodGet {
			return &mhttp.Response{
				StatusCode: mhttp.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader("")),
				Header:     make(mhttp.Header),
			}, nil
		}
		return &mhttp.Response{
			StatusCode: mhttp.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader("OK")),
			Header:     make(mhttp.Header),
		}, nil
	})
	client := &TunnelClient{
		client: &tunnelHTTPClient{client: &mhttp.Client{Transport: transport}, transport: &tunnelHTTPTransport{}},
		target: httpClientTarget{scheme: "http", urlHost: "example.test:80", headerHost: "example.test"},
	}
	opts := TunnelDialOptions{
		Mode:           "auto",
		EarlyHandshake: &ClientEarlyHandshake{RequestPayload: []byte("single-use")},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := client.DialTunnel(ctx, opts)
	if err != nil {
		t.Fatalf("auto DialTunnel: %v", err)
	}
	_ = conn.Close()

	mu.Lock()
	defer mu.Unlock()
	wantEarly := base64.RawURLEncoding.EncodeToString([]byte("single-use"))
	if len(sessionCalls) != 2 || sessionCalls[0] != wantEarly || sessionCalls[1] != "" {
		t.Fatalf("ed query values = %q, want the legacy handshake only on the stream attempt", sessionCalls)
	}
}

func TestTunnelServerDownlinkHalfCloseKeepsUplink(t *testing.T) {
	tests := []struct {
		name     string
		codec    sessionCodec
		pushBody string
	}{
		{
			name:     "stream",
			codec:    streamCodec,
			pushBody: "tail",
		},
		{
			name:     "poll",
			codec:    pollCodec,
			pushBody: base64.StdEncoding.EncodeToString([]byte("tail")) + "\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const token = "half-closed-session"

			appConn, sessionConn := newHalfPipe()
			// Keep the idle-pull timeout generous: on loaded Windows CI runners a short
			// scheduling pause after the writer half-closes could expire the deadline
			// first and replace the EOF trailer with a plain keepalive terminator.
			server := NewTunnelServer(TunnelServerOptions{PullReadTimeout: time.Second})
			if _, err := server.sessionAdd(token, sessionConn); err != nil {
				t.Fatalf("add session: %v", err)
			}
			t.Cleanup(func() {
				_ = appConn.Close()
				server.sessionClose(token)
			})

			appDone := make(chan error, 1)
			go func() {
				if _, err := appConn.Write([]byte("response")); err != nil {
					appDone <- err
					return
				}
				if err := appConn.CloseWrite(); err != nil {
					appDone <- err
					return
				}
				tail, err := io.ReadAll(appConn)
				if err == nil && string(tail) != "tail" {
					err = fmt.Errorf("tail = %q", tail)
				}
				appDone <- err
			}()

			clientConn, serverConn := net.Pipe()
			done := make(chan error, 1)
			go func() {
				_, _, err := server.pull(serverConn, token, tt.codec)
				done <- err
			}()

			resp, err := http.ReadResponse(bufio.NewReader(clientConn), &http.Request{Method: http.MethodGet})
			if err != nil {
				t.Fatalf("read response: %v", err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			_ = clientConn.Close()
			if err := <-done; err != nil {
				t.Fatalf("poll pull: %v", err)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status: got %d want %d", resp.StatusCode, http.StatusOK)
			}
			if got := resp.Trailer.Get(tunnelStreamEOFHeader); got != "1" {
				t.Fatalf("EOF trailer = %q, want 1", got)
			}
			if !server.sessionHas(token) {
				t.Fatal("session removed after downlink EOF")
			}

			clientConn, serverConn = net.Pipe()
			done = make(chan error, 1)
			go func() {
				_, _, err := server.push(serverConn, token, 1, strings.NewReader(tt.pushBody), -1, tt.codec)
				done <- err
			}()
			resp, err = http.ReadResponse(bufio.NewReader(clientConn), &http.Request{Method: http.MethodPost})
			if err != nil {
				t.Fatalf("read push response: %v", err)
			}
			_ = resp.Body.Close()
			_ = clientConn.Close()
			if err := <-done; err != nil {
				t.Fatalf("push: %v", err)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("push status: got %d want %d", resp.StatusCode, http.StatusOK)
			}

			server.sessionCloseWrite(token)
			if err := <-appDone; err != nil {
				t.Fatalf("application: %v", err)
			}
			if server.sessionHas(token) {
				t.Fatal("session retained after both directions closed")
			}
		})
	}
}

type deadlineTimeoutError struct{}

func (deadlineTimeoutError) Error() string   { return "net/http: timeout awaiting response headers" }
func (deadlineTimeoutError) Timeout() bool   { return true }
func (deadlineTimeoutError) Temporary() bool { return true }
func (deadlineTimeoutError) Is(target error) bool {
	return target == context.DeadlineExceeded
}

func TestIsRetryableHTTPTransportErrorClassifiesHTTP2(t *testing.T) {
	liveCtx := context.Background()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	expiredCtx, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()

	cases := []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{name: "h2 stream reset", ctx: liveCtx, err: &url.Error{Op: "Post", URL: "https://example.test", Err: http2.StreamError{StreamID: 3}}, want: true},
		{name: "h2 stream reset raw", ctx: liveCtx, err: http2.StreamError{StreamID: 1}, want: true},
		{name: "h2 goaway", ctx: liveCtx, err: &url.Error{Op: "Get", URL: "https://example.test", Err: http2.GoAwayError{LastStreamID: 1}}, want: true},
		{name: "per-request deadline", ctx: liveCtx, err: &url.Error{Op: "Post", URL: "https://example.test", Err: context.DeadlineExceeded}, want: true},
		{name: "transport header timeout", ctx: liveCtx, err: deadlineTimeoutError{}, want: true},
		{name: "caller deadline elapsed", ctx: expiredCtx, err: &url.Error{Op: "Get", URL: "https://example.test", Err: context.DeadlineExceeded}, want: false},
		{name: "caller canceled", ctx: canceledCtx, err: context.Canceled, want: false},
		{name: "goaway sentinel", ctx: liveCtx, err: errors.New("http2: Transport received Server's graceful shutdown GOAWAY"), want: true},
		{name: "client conn unusable", ctx: liveCtx, err: errors.New("http2: client conn not usable"), want: true},
		{name: "client conn closed", ctx: liveCtx, err: errors.New("http2: client conn is closed"), want: true},
		{name: "goaway frame", ctx: liveCtx, err: errors.New("http2: server sent GOAWAY and closed the connection; LastStreamID=1, ErrCode=NO_ERROR"), want: true},
		{name: "plain eof", ctx: liveCtx, err: io.EOF, want: true},
	}
	for _, tc := range cases {
		if got := isRetryableHTTPTransportError(tc.ctx, tc.err); got != tc.want {
			t.Errorf("%s: isRetryableHTTPTransportError = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The error types of the HTTP/2 client are internal to the HTTP library, so this
// checks the error that a real stream reset ends in.
func TestIsRetryableHTTPTransportErrorRealStreamReset(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	protocols := new(mhttp.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	server := &mhttp.Server{
		Protocols: protocols,
		Handler:   mhttp.HandlerFunc(func(mhttp.ResponseWriter, *mhttp.Request) { panic(mhttp.ErrAbortHandler) }),
	}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()

	transport := &mhttp.Transport{Protocols: protocols}
	defer transport.CloseIdleConnections()
	client := &mhttp.Client{Transport: transport, Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + listener.Addr().String())
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("request succeeded, want a stream reset")
	}
	if !strings.Contains(err.Error(), "stream error") {
		t.Fatalf("error = %v, want a stream reset", err)
	}
	if !isRetryableHTTPTransportError(context.Background(), err) {
		t.Fatalf("stream reset %v is not retryable", err)
	}
}

func TestDialSessionRetryDropsConsumedEarlyHandshake(t *testing.T) {
	var (
		mu  sync.Mutex
		eds []string
	)
	transport := roundTripFunc(func(req *mhttp.Request) (*mhttp.Response, error) {
		mu.Lock()
		eds = append(eds, req.URL.Query().Get(tunnelEarlyDataQueryKey))
		n := len(eds)
		mu.Unlock()
		if n == 1 {
			// The server may already have consumed the nonce before the response was lost.
			return nil, io.EOF
		}
		return &mhttp.Response{
			StatusCode: mhttp.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader("token=tok\ncap=" + tunnelUploadSequenceCap)),
			Header:     make(mhttp.Header),
		}, nil
	})
	opts := TunnelDialOptions{
		Mode:           "stream",
		EarlyHandshake: &ClientEarlyHandshake{RequestPayload: []byte("single-use")},
	}
	info, err := dialSessionWithClient(
		context.Background(),
		&mhttp.Client{Transport: transport},
		nil,
		httpClientTarget{scheme: "http", urlHost: "example.test:80", headerHost: "example.test"},
		TunnelModeStream,
		opts,
		0,
	)
	if err != nil {
		t.Fatalf("dialSessionWithClient: %v", err)
	}
	if info.earlyHandshake != nil {
		t.Fatal("consumed early handshake was reused after a failed authorization attempt")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(eds) != 2 || eds[0] == "" || eds[1] != "" {
		t.Fatalf("ed query values = %q, want the early payload only on the first attempt", eds)
	}
}

func TestRetryPersistentRetriesInternalDeadline(t *testing.T) {
	closed := make(chan struct{})
	attempts := 0
	err := retryPersistent(context.Background(), closed, nil, time.Millisecond, time.Millisecond, func() error {
		attempts++
		if attempts == 1 {
			return &url.Error{Op: "Post", URL: "https://example.test", Err: context.DeadlineExceeded}
		}
		return nil
	})
	if err != nil || attempts != 2 {
		t.Fatalf("internal deadline: err=%v attempts=%d, want nil and 2 attempts", err, attempts)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	attempts = 0
	err = retryPersistent(canceledCtx, closed, nil, time.Millisecond, time.Millisecond, func() error {
		attempts++
		return &url.Error{Op: "Post", URL: "https://example.test", Err: context.DeadlineExceeded}
	})
	if err == nil || attempts != 1 {
		t.Fatalf("caller deadline: err=%v attempts=%d, want error and 1 attempt", err, attempts)
	}
}

func TestTunnelServerUploadReadTimeout(t *testing.T) {
	const token = "upload-timeout"

	appConn, sessionConn := newHalfPipe()
	defer appConn.Close()
	defer sessionConn.Close()

	server := NewTunnelServer(TunnelServerOptions{Mode: "auto"})
	server.uploadBodyTimeout = 50 * time.Millisecond
	if _, err := server.sessionAdd(token, sessionConn); err != nil {
		t.Fatalf("add session: %v", err)
	}

	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()

	done := make(chan error, 1)
	go func() {
		result, _, err := server.HandleConn(serverConn)
		if err == nil && result != HandleDone {
			err = fmt.Errorf("result = %v, want HandleDone", result)
		}
		done <- err
	}()

	request := "POST /api/v1/upload?token=" + token + "&seq=1 HTTP/1.1\r\n" +
		"Host: example.com\r\n" +
		"X-Sudoku-Tunnel: stream\r\n" +
		"Content-Length: 100\r\n\r\n" +
		"x"
	if _, err := io.WriteString(clientConn, request); err != nil {
		t.Fatalf("write request: %v", err)
	}
	_ = clientConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(clientConn), &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	_ = resp.Body.Close()
	// 408 rather than 400: the client may send the same batch again.
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusRequestTimeout)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("HandleConn: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("HandleConn did not return after the upload read deadline")
	}
}

func TestPullWriteFailureClosesSession(t *testing.T) {
	const token = "pull-write-failure"

	appConn, sessionConn := newHalfPipe()
	defer appConn.Close()
	defer sessionConn.Close()

	server := NewTunnelServer(TunnelServerOptions{PullReadTimeout: time.Second})
	if _, err := server.sessionAdd(token, sessionConn); err != nil {
		t.Fatalf("add session: %v", err)
	}
	t.Cleanup(func() { server.sessionClose(token) })

	clientConn, serverConn := net.Pipe()
	done := make(chan error, 1)
	go func() {
		_, _, err := server.pull(serverConn, token, streamCodec)
		done <- err
	}()

	if _, err := http.ReadResponse(bufio.NewReader(clientConn), &http.Request{Method: http.MethodGet}); err != nil {
		t.Fatalf("read response header: %v", err)
	}
	// Drop the response connection so the first downlink frame cannot be written whole.
	_ = clientConn.Close()

	writeDone := make(chan error, 1)
	go func() {
		_, err := appConn.Write([]byte("downlink payload"))
		writeDone <- err
	}()
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("application write: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("application write did not complete")
	}

	deadline := time.Now().Add(2 * time.Second)
	for server.sessionHas(token) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if server.sessionHas(token) {
		t.Fatal("session survived a failed pull response write")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("pull handler did not return")
	}
}

func TestPullTakeoverAfterUnconfirmedDownlinkClosesSession(t *testing.T) {
	const token = "pull-takeover-unconfirmed"

	appConn, sessionConn := newHalfPipe()
	defer appConn.Close()
	defer sessionConn.Close()

	server := NewTunnelServer(TunnelServerOptions{PullReadTimeout: 5 * time.Second})
	if _, err := server.sessionAdd(token, sessionConn); err != nil {
		t.Fatalf("add session: %v", err)
	}
	t.Cleanup(func() { server.sessionClose(token) })

	firstClient, firstServer := net.Pipe()
	firstDone := make(chan error, 1)
	go func() {
		_, _, err := server.pull(firstServer, token, streamCodec)
		firstDone <- err
	}()

	resp, err := http.ReadResponse(bufio.NewReader(firstClient), &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read first pull header: %v", err)
	}
	payload := []byte("downlink frame")
	writeDone := make(chan error, 1)
	go func() {
		_, err := appConn.Write(payload)
		writeDone <- err
	}()
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(resp.Body, got); err != nil {
		t.Fatalf("read downlink payload: %v", err)
	}
	if err := <-writeDone; err != nil {
		t.Fatalf("application write: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("downlink payload = %q, want %q", got, payload)
	}
	// Drop the response without consuming its terminator: the client's receipt is unconfirmed.
	_ = firstClient.Close()

	secondClient, secondServer := net.Pipe()
	defer secondClient.Close()
	defer secondServer.Close()
	secondDone := make(chan error, 1)
	go func() {
		_, _, err := server.pull(secondServer, token, streamCodec)
		secondDone <- err
	}()

	_ = secondClient.SetReadDeadline(time.Now().Add(2 * time.Second))
	secondResp, err := http.ReadResponse(bufio.NewReader(secondClient), &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read second pull response: %v", err)
	}
	_ = secondResp.Body.Close()
	if secondResp.StatusCode != http.StatusForbidden {
		t.Fatalf("second pull status = %d, want %d", secondResp.StatusCode, http.StatusForbidden)
	}
	if server.sessionHas(token) {
		t.Fatal("session survived a takeover after unconfirmed downlink bytes")
	}
	for _, ch := range []chan error{firstDone, secondDone} {
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatal("pull handler did not return")
		}
	}
}

type wsBlockingConn struct {
	net.Conn
	mu      sync.Mutex
	buf     bytes.Buffer
	writes  atomic.Int32
	started chan struct{}
	release chan struct{}
	src     *bytes.Reader
}

func (c *wsBlockingConn) Read(p []byte) (int, error) { return c.src.Read(p) }

func (c *wsBlockingConn) Write(p []byte) (int, error) {
	n := c.writes.Add(1)
	c.mu.Lock()
	_, _ = c.buf.Write(p)
	c.mu.Unlock()
	if n == 1 {
		close(c.started)
		<-c.release
	}
	return len(p), nil
}

func TestWSStreamConnSerializesControlReplies(t *testing.T) {
	conn := &wsBlockingConn{
		started: make(chan struct{}),
		release: make(chan struct{}),
		src:     bytes.NewReader([]byte{0x89, 0x00}), // unmasked server Ping, empty payload
	}
	c := newWSStreamConn(conn, ws.StateClientSide)

	payload := bytes.Repeat([]byte("p"), 64)
	writeDone := make(chan error, 1)
	go func() {
		_, err := c.Write(payload)
		writeDone <- err
	}()
	select {
	case <-conn.started:
	case <-time.After(2 * time.Second):
		t.Fatal("data write did not start")
	}

	readDone := make(chan error, 1)
	go func() {
		var b [1]byte
		_, err := c.Read(b[:])
		readDone <- err
	}()
	// Without the write mutex the Pong is written while the data frame is half sent.
	time.Sleep(50 * time.Millisecond)
	close(conn.release)

	if err := <-writeDone; err != nil {
		t.Fatalf("data write: %v", err)
	}
	if err := <-readDone; err != nil {
		t.Fatalf("read: %v", err)
	}

	conn.mu.Lock()
	recorded := append([]byte(nil), conn.buf.Bytes()...)
	conn.mu.Unlock()

	rd := wsutil.NewReader(bytes.NewReader(recorded), ws.StateServerSide)
	hdr, err := rd.NextFrame()
	if err != nil {
		t.Fatalf("next data frame: %v", err)
	}
	if hdr.OpCode != ws.OpBinary || hdr.Length != int64(len(payload)) {
		t.Fatalf("first frame = %+v, want binary frame of %d bytes", hdr, len(payload))
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(rd, got); err != nil {
		t.Fatalf("read data payload: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("data frame payload corrupted by interleaved control frame")
	}
	hdr, err = rd.NextFrame()
	if err != nil {
		t.Fatalf("next pong frame: %v", err)
	}
	if hdr.OpCode != ws.OpPong {
		t.Fatalf("second frame opcode = %v, want pong", hdr.OpCode)
	}
}

func TestWSStreamConnStalledControlPayloadDoesNotBlockWriteOrClose(t *testing.T) {
	peer, raw := net.Pipe()
	defer peer.Close()
	go func() { _, _ = io.Copy(io.Discard, peer) }()
	c := newWSStreamConn(raw, ws.StateClientSide)

	// Send only the header of a Ping frame; the payload is withheld.
	headerWritten := make(chan struct{})
	go func() {
		_, _ = peer.Write([]byte{0x89, 125}) // FIN + Ping, length 125
		close(headerWritten)
	}()
	readDone := make(chan error, 1)
	go func() {
		var b [1]byte
		_, err := c.Read(b[:])
		readDone <- err
	}()
	select {
	case <-headerWritten:
	case <-time.After(2 * time.Second):
		t.Fatal("ping header was not consumed")
	}
	// Let Read block on the withheld payload while it would previously have held writeMu.
	time.Sleep(50 * time.Millisecond)

	writeDone := make(chan error, 1)
	go func() {
		_, err := c.Write([]byte("downlink"))
		writeDone <- err
	}()
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("Write: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Write blocked behind a stalled control frame read")
	}

	closed := make(chan error, 1)
	go func() { closed <- c.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close blocked behind a stalled control frame read")
	}

	select {
	case err := <-readDone:
		if err == nil {
			t.Fatal("Read returned nil after Close")
		}
	case <-time.After(time.Second):
		t.Fatal("Read did not unblock after Close")
	}
}

type wsCloseBlockingConn struct {
	net.Conn
	deadlineOnce sync.Once
	deadlineSet  chan struct{}
}

func (c *wsCloseBlockingConn) SetWriteDeadline(t time.Time) error {
	if !t.IsZero() {
		c.deadlineOnce.Do(func() { close(c.deadlineSet) })
	}
	return nil
}

func (c *wsCloseBlockingConn) Write(p []byte) (int, error) {
	// Simulate a full send buffer: block until a write deadline is set.
	<-c.deadlineSet
	return 0, os.ErrDeadlineExceeded
}

func (c *wsCloseBlockingConn) Close() error { return nil }

func TestWSStreamConnCloseBoundsCloseFrame(t *testing.T) {
	c := newWSStreamConn(&wsCloseBlockingConn{deadlineSet: make(chan struct{})}, ws.StateClientSide)

	closed := make(chan error, 1)
	go func() { closed <- c.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close blocked on a full send buffer")
	}
}

func TestBodyConnWriteReportsFlushError(t *testing.T) {
	bw := bufio.NewWriterSize(failingWriteConn{}, 4096)
	conn := &bodyConn{
		writer: httputil.NewChunkedWriter(bw),
		tail:   bw,
		flush:  bw.Flush,
	}
	if n, err := conn.Write([]byte("payload")); err == nil {
		t.Fatalf("Write = (%d, nil), want the flush error", n)
	}
}

func TestBodyConnWriteAfterCloseWrite(t *testing.T) {
	var out bytes.Buffer
	bw := bufio.NewWriterSize(&out, 4096)
	conn := &bodyConn{
		writer: httputil.NewChunkedWriter(bw),
		tail:   bw,
		flush:  bw.Flush,
	}
	if err := conn.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	if _, err := conn.Write([]byte("late")); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("Write after CloseWrite error = %v, want io.ErrClosedPipe", err)
	}
}

type failingWriteConn struct{ net.Conn }

func (failingWriteConn) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestReadHTTPRequestReplaysOversizedHeaderLine(t *testing.T) {
	raw := "GET /session HTTP/1.1\r\nHost: example.com\r\n"
	for i := 0; len(raw) < maxHTTPHeaderBytes-100; i++ {
		raw += fmt.Sprintf("X-Pad-%03d: %s\r\n", i, strings.Repeat("a", 1000))
	}
	raw += "X-Overflow-Line: " + strings.Repeat("b", 1500) + "\r\n"
	raw += "X-After: tail\r\n\r\n"

	br := bufio.NewReaderSize(strings.NewReader(raw), 64*1024)
	req, unparsed, err := readHTTPRequest(nil, br, []byte(raw[:4]))
	if err == nil {
		t.Fatal("oversized header was accepted")
	}
	if req != nil {
		t.Fatal("oversized header returned a request")
	}
	if !bytes.HasPrefix([]byte(raw), unparsed) {
		t.Fatalf("replay prefix lost bytes: got %d of %d bytes", len(unparsed), len(raw))
	}
}

func wsAcceptKey(key string) string {
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func TestDialWSUsesCAConfig(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "aster-httpmask-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := ca.SetTrustCertificates([]string{string(certPEM)}); err != nil {
		t.Fatalf("trust test certificate: %v", err)
	}
	t.Cleanup(ca.ResetCertificate)

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	serverDone := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			serverDone <- err
			return
		}
		defer conn.Close()
		if err := conn.(*tls.Conn).Handshake(); err != nil {
			serverDone <- err
			return
		}
		br := bufio.NewReader(conn)
		req, err := http.ReadRequest(br)
		if err != nil {
			serverDone <- err
			return
		}
		accept := wsAcceptKey(req.Header.Get("Sec-WebSocket-Key"))
		_, err = fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
		if err != nil {
			serverDone <- err
			return
		}
		var one [1]byte
		_, _ = br.Read(one[:])
		serverDone <- nil
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dialWS(ctx, ln.Addr().String(), TunnelDialOptions{
		Mode:        string(TunnelModeWS),
		TLSEnabled:  true,
		DialContext: (&net.Dialer{}).DialContext,
	})
	if err != nil {
		t.Fatalf("dialWS with CA-trusted certificate: %v", err)
	}
	_ = conn.Close()

	select {
	case err := <-serverDone:
		if err != nil {
			t.Fatalf("test ws server: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("test ws server did not finish")
	}
}
