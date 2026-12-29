package xhttp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/metacubex/http"
	"github.com/metacubex/http/httptest"
	"github.com/stretchr/testify/require"
)

const (
	serverLimitSource  = "198.51.100.7:1000"
	serverLimitOther   = "203.0.113.9:1000"
	serverLimitPrivate = "10.0.0.2:1000"
)

var serverLimitConfig = Config{Path: "/xhttp", Mode: "packet-up"}

func serverLimitHandler(t *testing.T, connHandler func(net.Conn)) *requestHandler {
	t.Helper()
	handler, err := NewServerHandler(ServerOption{Config: serverLimitConfig, ConnHandler: connHandler})
	require.NoError(t, err)
	return handler.(*requestHandler)
}

func serverLimitRequest(t *testing.T, remoteAddr, sessionID, seq string, payload []byte) *http.Request {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "https://example.com/xhttp/", http.NoBody)
	require.NoError(t, serverLimitConfig.FillPacketRequest(request, sessionID, seq, payload))
	request.RemoteAddr = remoteAddr
	return request
}

// serverLimitUpload uploads one complete packet and returns the status code.
func serverLimitUpload(t *testing.T, handler *requestHandler, remoteAddr, sessionID, seq string) int {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, serverLimitRequest(t, remoteAddr, sessionID, seq, []byte("x")))
	return recorder.Code
}

// serverLimitResponse applies read deadlines to the connection that carries the
// request body, like an HTTP server does.
type serverLimitResponse struct {
	*httptest.ResponseRecorder
	conn     net.Conn
	deadline time.Time // last deadline set by the handler
}

func (w *serverLimitResponse) SetReadDeadline(deadline time.Time) error {
	w.deadline = deadline
	return w.conn.SetReadDeadline(deadline)
}

// serverLimitPending is an upload whose client is still sending the body.
type serverLimitPending struct {
	client   net.Conn
	response *serverLimitResponse
	done     chan struct{} // closed when the handler has returned
}

func serverLimitStart(t *testing.T, handler *requestHandler, remoteAddr, sessionID, seq string) *serverLimitPending {
	t.Helper()
	client, server := net.Pipe()
	request := serverLimitRequest(t, remoteAddr, sessionID, seq, nil)
	request.Body = server
	request.ContentLength = -1
	upload := &serverLimitPending{
		client:   client,
		response: &serverLimitResponse{ResponseRecorder: httptest.NewRecorder(), conn: server},
		done:     make(chan struct{}),
	}
	go func() {
		defer close(upload.done)
		handler.ServeHTTP(upload.response, request)
	}()
	return upload
}

// finish ends the body and returns the status code.
func (u *serverLimitPending) finish() int {
	_ = u.client.Close()
	<-u.done
	return u.response.Code
}

// serverLimitDownload opens the download side of a session. The returned
// function closes it and waits for the handler.
func serverLimitDownload(t *testing.T, handler *requestHandler, remoteAddr, sessionID string) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	request := httptest.NewRequest(http.MethodGet, "https://example.com/xhttp/", http.NoBody).WithContext(ctx)
	require.NoError(t, serverLimitConfig.FillDownloadRequest(request, sessionID))
	request.RemoteAddr = remoteAddr
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(httptest.NewRecorder(), request)
	}()
	return func() {
		cancel()
		<-done
	}
}

// serverLimitListen serves handler over HTTP/1 and unencrypted HTTP/2.
func serverLimitListen(t *testing.T, handler http.Handler) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{Handler: handler, Protocols: protocols}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Serve(listener)
	}()
	t.Cleanup(func() {
		_ = server.Close()
		<-done
	})
	return listener.Addr().String()
}

// serverLimitProtocols lists the HTTP versions that the socket tests cover.
var serverLimitProtocols = []struct {
	name   string
	enable func(*http.Protocols, bool)
}{
	{name: "HTTP1", enable: (*http.Protocols).SetHTTP1},
	{name: "H2C", enable: (*http.Protocols).SetUnencryptedHTTP2},
}

func serverLimitClient(t *testing.T, enable func(*http.Protocols, bool)) *http.Client {
	t.Helper()
	protocols := new(http.Protocols)
	enable(protocols, true)
	transport := &http.Transport{Protocols: protocols}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 10 * time.Second}
}

func serverLimitPost(t *testing.T, client *http.Client, address, seq string, body io.ReadCloser) int {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, "http://"+address+"/xhttp/", nil)
	require.NoError(t, err)
	require.NoError(t, serverLimitConfig.FillPacketRequest(request, "session", seq, nil))
	request.Body = body
	request.ContentLength = -1 // each write reaches the server at once
	response, err := client.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	_, err = io.Copy(io.Discard, response.Body)
	require.NoError(t, err)
	return response.StatusCode
}

func TestUploadTimesOutWithoutProgress(t *testing.T) {
	for _, protocol := range serverLimitProtocols {
		t.Run(protocol.name, func(t *testing.T) {
			handler := serverLimitHandler(t, nil)
			handler.uploadIdleTimeout = 200 * time.Millisecond
			handler.uploadSlots = make(chan struct{}, 1)
			address := serverLimitListen(t, handler)
			client := serverLimitClient(t, protocol.enable)

			body, writer := io.Pipe()
			defer func() { _ = writer.Close() }()
			go func() { _, _ = writer.Write([]byte("x")) }()
			require.Equal(t, http.StatusBadRequest, serverLimitPost(t, client, address, "0", body))
			require.Zero(t, len(handler.uploadSlots))

			// The only slot is free again.
			next := io.NopCloser(bytes.NewReader([]byte("next")))
			require.Equal(t, http.StatusOK, serverLimitPost(t, client, address, "0", next))
		})
	}

	t.Run("Stalled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			handler := serverLimitHandler(t, nil)
			start := time.Now()
			upload := serverLimitStart(t, handler, serverLimitSource, "a", "0")
			_, err := upload.client.Write([]byte("x"))
			require.NoError(t, err)
			<-upload.done
			require.Equal(t, xhttpUploadIdle, time.Since(start))
			require.Equal(t, http.StatusBadRequest, upload.finish())
			require.Zero(t, len(handler.uploadSlots))
		})
	})

	t.Run("Trickle", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			handler := serverLimitHandler(t, nil)
			start := time.Now()
			upload := serverLimitStart(t, handler, serverLimitSource, "a", "0")
			go func() {
				for {
					select {
					case <-upload.done:
						return
					case <-time.After(7 * time.Second):
					}
					if _, err := upload.client.Write([]byte("x")); err != nil {
						return
					}
				}
			}()
			<-upload.done
			require.Equal(t, xhttpUploadTotal, time.Since(start))
			require.Equal(t, http.StatusBadRequest, upload.finish())
			require.Zero(t, len(handler.uploadSlots))
		})
	})
}

func TestUploadContinuesWithProgress(t *testing.T) {
	t.Run("Slow", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			handler := serverLimitHandler(t, nil)
			upload := serverLimitStart(t, handler, serverLimitSource, "a", "0")
			for range 4 {
				time.Sleep(xhttpUploadIdle - time.Second)
				_, err := upload.client.Write([]byte("x"))
				require.NoError(t, err)
			}
			require.Equal(t, http.StatusOK, upload.finish())
			require.True(t, upload.response.deadline.IsZero(), "deadline is still set after a complete upload")

			buf := make([]byte, 16)
			n, err := handler.getSession("a").uploadQueue.Read(buf)
			require.NoError(t, err)
			require.Equal(t, "xxxx", string(buf[:n]))
		})
	})

	for _, protocol := range serverLimitProtocols {
		t.Run(protocol.name, func(t *testing.T) {
			handler := serverLimitHandler(t, nil)
			address := serverLimitListen(t, handler)
			client := serverLimitClient(t, protocol.enable)
			payload := bytes.Repeat([]byte("0123456789"), handler.scMaxEachPostBytes.Max/10)
			for seq := range 3 {
				body := io.NopCloser(bytes.NewReader(payload))
				require.Equal(t, http.StatusOK, serverLimitPost(t, client, address, fmt.Sprint(seq), body))
			}

			received := make([]byte, 3*len(payload))
			_, err := io.ReadFull(handler.getSession("session").uploadQueue, received)
			require.NoError(t, err)
			require.True(t, bytes.Equal(bytes.Repeat(payload, 3), received), "payload was changed")
		})
	}
}

func TestOversizedUploadKeepsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		handler := serverLimitHandler(t, nil)
		handler.scMaxEachPostBytes = Range{Min: 4, Max: 4}
		upload := serverLimitStart(t, handler, serverLimitSource, "a", "0")
		go func() { _, _ = upload.client.Write([]byte("12345678")) }()
		<-upload.done
		require.False(t, upload.response.deadline.IsZero(), "nothing bounds the rest of the body")
		require.Equal(t, http.StatusRequestEntityTooLarge, upload.finish())
		require.Zero(t, len(handler.uploadSlots))
	})
}

// The HTTP library hides all cookies of a request that has too many of them. An
// upload that depends on them must fail then. Otherwise its data would be missing
// from the stream, or it would be taken for another kind of request.
func TestUploadCookieLimit(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		config Config
	}{
		{name: "Data"},
		{name: "Padding", config: Config{XPaddingObfsMode: true, XPaddingPlacement: PlacementCookie, XPaddingKey: "x_padding"}},
		{name: "Sequence", config: Config{SeqPlacement: PlacementCookie}},
		{name: "SessionAndSequence", config: Config{SessionPlacement: PlacementCookie, SeqPlacement: PlacementCookie}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			config := testCase.config
			config.Path = "/xhttp"
			config.UplinkDataPlacement = PlacementCookie
			config.UplinkDataKey = "x_data"
			config.UplinkChunkSize = "64"
			handlerValue, err := NewServerHandler(ServerOption{
				Config:      config,
				ConnHandler: func(conn net.Conn) { _ = conn.Close() },
			})
			require.NoError(t, err)
			handler := handlerValue.(*requestHandler)

			// The context ends a request that is taken for a stream.
			ctx, cancel := context.WithTimeout(context.Background(), stalledTimeout)
			defer cancel()
			payload := bytes.Repeat([]byte("0123456789"), 20)
			upload := func(cookies int) int {
				request := httptest.NewRequest(http.MethodPost, "https://example.com"+config.NormalizedPath(), http.NoBody).WithContext(ctx)
				require.NoError(t, config.FillPacketRequest(request, "session", "0", payload))
				unrelated := cookies - len(request.Cookies())
				request.Header.Set("Cookie", request.Header.Get("Cookie")+strings.Repeat("; a=b", unrelated))
				request.Body = http.NoBody
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, request)
				return recorder.Code
			}

			require.Equal(t, http.StatusRequestHeaderFieldsTooLarge, upload(maxXHTTPCookies+1))
			require.Empty(t, handler.sessions)
			require.Zero(t, len(handler.uploadSlots))

			require.Equal(t, http.StatusOK, upload(maxXHTTPCookies))
			received := make([]byte, len(payload))
			_, err = io.ReadFull(handler.getSession("session").uploadQueue, received)
			require.NoError(t, err)
			require.Equal(t, string(payload), string(received))
		})
	}
}

// An accepted stream may stay silent for longer than any upload may take.
func TestAcceptedStreamOutlivesUploadTimeout(t *testing.T) {
	for _, stream := range []struct {
		name      string
		sessionID string
	}{
		{name: "StreamOne"},
		{name: "StreamUp", sessionID: "session"},
	} {
		t.Run(stream.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				config := Config{Path: "/xhttp"}
				accepted := make(chan net.Conn, 1)
				handlerValue, err := NewServerHandler(ServerOption{
					Config:      config,
					ConnHandler: func(conn net.Conn) { accepted <- conn },
				})
				require.NoError(t, err)
				handler := handlerValue.(*requestHandler)
				handler.scStreamUpServerSecs = Range{} // the server stays silent as well

				client, server := net.Pipe()
				request := httptest.NewRequest(http.MethodPost, "https://example.com/xhttp/", http.NoBody)
				require.NoError(t, config.FillStreamRequest(request, stream.sessionID))
				request.Body = server
				request.ContentLength = -1
				request.RemoteAddr = serverLimitSource
				done := make(chan struct{})
				go func() {
					defer close(done)
					handler.ServeHTTP(&serverLimitResponse{ResponseRecorder: httptest.NewRecorder(), conn: server}, request)
				}()
				if stream.sessionID != "" {
					defer serverLimitDownload(t, handler, serverLimitSource, stream.sessionID)()
				}
				conn := <-accepted

				time.Sleep(xhttpUploadTotal + time.Second)
				go func() { _, _ = client.Write([]byte("late")) }()
				received := make([]byte, 4)
				_, err = io.ReadFull(conn, received)
				require.NoError(t, err)
				require.Equal(t, "late", string(received))

				require.NoError(t, conn.Close())
				<-done
			})
		})
	}
}

func TestUploadLimitPerSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		handler := serverLimitHandler(t, nil)
		handler.maxUploadsPerSource = 2

		first := serverLimitStart(t, handler, serverLimitSource, "a", "0")
		second := serverLimitStart(t, handler, "198.51.100.7:2000", "b", "0")
		synctest.Wait()
		require.Equal(t, http.StatusTooManyRequests, serverLimitUpload(t, handler, serverLimitSource, "c", "0"))
		require.Equal(t, http.StatusTooManyRequests, serverLimitUpload(t, handler, "[::ffff:198.51.100.7]:3000", "c", "0"))
		require.Nil(t, handler.getSession("c"))
		require.Equal(t, http.StatusOK, serverLimitUpload(t, handler, serverLimitOther, "d", "0"))

		private := make([]*serverLimitPending, 3)
		for i := range private {
			private[i] = serverLimitStart(t, handler, serverLimitPrivate, fmt.Sprintf("private-%d", i), "0")
		}
		synctest.Wait()
		require.Equal(t, 5, len(handler.uploadSlots))

		require.Equal(t, http.StatusOK, first.finish())
		require.Equal(t, http.StatusOK, serverLimitUpload(t, handler, serverLimitSource, "c", "0"))
		require.Equal(t, http.StatusOK, second.finish())
		for _, upload := range private {
			require.Equal(t, http.StatusOK, upload.finish())
		}
		require.Zero(t, len(handler.uploadSlots))

		for id, session := range handler.sessions {
			handler.deleteSession(id, session)
		}
		require.Empty(t, handler.sources)
	})
}

func TestUploadWithoutFreeSlotIsNotCounted(t *testing.T) {
	handler := serverLimitHandler(t, nil)
	handler.uploadQueueWaitTimeout = 10 * time.Millisecond
	handler.uploadSlots = make(chan struct{}, 1)
	handler.uploadSlots <- struct{}{}
	require.Equal(t, http.StatusTooManyRequests, serverLimitUpload(t, handler, serverLimitSource, "a", "0"))
	require.Empty(t, handler.sources)
	require.Empty(t, handler.sessions)
}

func TestSessionLimitPerSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		accepted := make(chan net.Conn, 1)
		handler := serverLimitHandler(t, func(conn net.Conn) { accepted <- conn })
		handler.maxSessionsPerSource = 2

		require.Equal(t, http.StatusOK, serverLimitUpload(t, handler, serverLimitSource, "a", "0"))
		require.Equal(t, http.StatusOK, serverLimitUpload(t, handler, serverLimitSource, "b", "0"))
		require.Equal(t, http.StatusTooManyRequests, serverLimitUpload(t, handler, serverLimitSource, "c", "0"))
		require.Nil(t, handler.getSession("c"))

		// Existing sessions, other clients and reverse proxies are not affected.
		require.Equal(t, http.StatusOK, serverLimitUpload(t, handler, serverLimitSource, "a", "1"))
		require.Equal(t, http.StatusOK, serverLimitUpload(t, handler, serverLimitOther, "d", "0"))
		for i := range 3 {
			require.Equal(t, http.StatusOK, serverLimitUpload(t, handler, serverLimitPrivate, fmt.Sprintf("private-%d", i), "0"))
		}

		// Opening the download is not enough, the upper layer has to answer.
		stop := serverLimitDownload(t, handler, serverLimitSource, "a")
		conn := <-accepted
		require.Equal(t, http.StatusTooManyRequests, serverLimitUpload(t, handler, serverLimitSource, "c", "0"))
		for range 2 {
			_, err := conn.Write([]byte("ok"))
			require.NoError(t, err)
		}
		require.Equal(t, http.StatusOK, serverLimitUpload(t, handler, serverLimitSource, "c", "0"))
		require.Equal(t, http.StatusTooManyRequests, serverLimitUpload(t, handler, serverLimitSource, "e", "0"))

		// The authenticated session no longer counts, so ending it frees nothing.
		stop()
		require.Nil(t, handler.getSession("a"))
		require.Equal(t, http.StatusTooManyRequests, serverLimitUpload(t, handler, serverLimitSource, "e", "0"))

		handler.deleteSession("b", handler.getSession("b"))
		require.Equal(t, http.StatusOK, serverLimitUpload(t, handler, serverLimitSource, "e", "0"))

		for id, session := range handler.sessions {
			handler.deleteSession(id, session)
		}
		require.Empty(t, handler.sources)
	})
}

func TestFullSessionTableReturnsServiceUnavailable(t *testing.T) {
	handler := serverLimitHandler(t, nil)
	for i := range maxXHTTPSessions {
		session, err := handler.upsertSession(fmt.Sprintf("session-%d", i))
		require.NoError(t, err)
		session.markConnected() // a session without a stream would make room instead
	}
	require.Equal(t, http.StatusServiceUnavailable, serverLimitUpload(t, handler, serverLimitSource, "overflow", "0"))
	require.Empty(t, handler.sources)
	require.Zero(t, len(handler.uploadSlots))
}

func TestUnusedSessionExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		handler := serverLimitHandler(t, func(net.Conn) {})
		require.Equal(t, http.StatusOK, serverLimitUpload(t, handler, serverLimitSource, "unused", "0"))
		require.Equal(t, http.StatusOK, serverLimitUpload(t, handler, serverLimitOther, "claimed", "0"))
		stop := serverLimitDownload(t, handler, serverLimitOther, "claimed")
		synctest.Wait()

		time.Sleep(xhttpOrphanIdle - time.Second)
		require.Equal(t, http.StatusOK, serverLimitUpload(t, handler, serverLimitPrivate, "recent", "0"))
		require.NotNil(t, handler.getSession("unused"))

		time.Sleep(xhttpReapInterval + time.Second)
		require.Equal(t, http.StatusOK, serverLimitUpload(t, handler, serverLimitPrivate, "recent", "1"))
		require.Nil(t, handler.getSession("unused"))
		require.NotContains(t, handler.sources, netip.MustParseAddr("198.51.100.7"))
		require.NotNil(t, handler.getSession("claimed"))
		require.NotNil(t, handler.getSession("recent"))

		stop()
		require.Nil(t, handler.getSession("claimed"))
		require.Empty(t, handler.sources)
	})
}

func TestUnusedStreamUpExpires(t *testing.T) {
	for _, body := range stalledBodies {
		t.Run(body.name, func(t *testing.T) {
			handlerValue, err := NewServerHandler(ServerOption{Config: Config{Path: "/xhttp"}})
			require.NoError(t, err)
			handler := handlerValue.(*requestHandler)
			handler.sessionIdleTimeout = 50 * time.Millisecond
			handler.reapInterval = time.Millisecond
			address := serverLimitListen(t, handler)
			client := serverLimitClient(t, (*http.Protocols).SetHTTP1)

			orphan := stalledRequest(t, address, http.MethodPost, "orphan", body.headers)
			session := handler.getSession("orphan")
			require.NotNil(t, session)
			require.Eventually(t, func() bool {
				return time.Since(time.Unix(0, session.lastActivity.Load())) > handler.sessionIdleTimeout
			}, stalledTimeout, 10*time.Millisecond)

			// The next request removes the orphan. The client of the orphan still
			// has not sent anything, and that must not hold up the request.
			next := io.NopCloser(bytes.NewReader([]byte("next")))
			require.Equal(t, http.StatusOK, serverLimitPost(t, client, address, "0", next))
			require.Nil(t, handler.getSession("orphan"))
			requireClosedByServer(t, orphan)
		})
	}
}

func TestSessionStreamClosesOutsideLock(t *testing.T) {
	handler := serverLimitHandler(t, nil)
	var closed []string
	open := func(sessionID string) *httpSession {
		session, err := handler.upsertSessionFrom(sessionID, netip.MustParseAddr("198.51.100.7"))
		require.NoError(t, err)
		require.NoError(t, session.uploadQueue.Push(Packet{Reader: closeHook(func() {
			require.True(t, handler.mu.TryLock(), "the handler is locked while a session closes")
			defer handler.mu.Unlock()
			require.NotContains(t, handler.sessions, sessionID)
			require.Empty(t, handler.sources)
			closed = append(closed, sessionID)
		})}))
		return session
	}

	handler.deleteSession("deleted", open("deleted"))
	require.Equal(t, []string{"deleted"}, closed)

	open("orphan").lastActivity.Store(0)
	handler.lastReap = time.Time{}
	_, err := handler.upsertSession("next")
	require.NoError(t, err)
	require.Equal(t, []string{"deleted", "orphan"}, closed)
}

func TestResentUploadIsAccepted(t *testing.T) {
	handler := serverLimitHandler(t, nil)
	require.Equal(t, http.StatusOK, serverLimitUpload(t, handler, serverLimitSource, "a", "0"))
	queue := handler.getSession("a").uploadQueue
	buf := make([]byte, 8)
	n, err := queue.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "x", string(buf[:n]))

	for range 2 * handler.scMaxBufferedPosts.Max {
		require.Equal(t, http.StatusOK, serverLimitUpload(t, handler, serverLimitSource, "a", "0"))
	}
	require.Zero(t, handler.globalQueuedBytes.Load())

	require.Equal(t, http.StatusOK, serverLimitUpload(t, handler, serverLimitSource, "a", "1"))
	n, err = queue.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "x", string(buf[:n]))
}

func TestLimitedSource(t *testing.T) {
	for remoteAddr, want := range map[string]string{
		"198.51.100.7:1000":          "198.51.100.7",
		"[::ffff:198.51.100.7]:1000": "198.51.100.7",
		"[2001:db8::1]:1000":         "2001:db8::1",
	} {
		require.Equal(t, netip.MustParseAddr(want), limitedSource(remoteAddr), remoteAddr)
	}
	for _, remoteAddr := range []string{
		"127.0.0.1:1000",
		"[::1]:1000",
		"[::ffff:127.0.0.1]:1000",
		"10.1.2.3:1000",
		"172.16.0.1:1000",
		"192.168.1.1:1000",
		"[fd00::1]:1000",
		"169.254.0.1:1000",
		"[fe80::1%eth0]:1000",
		"198.51.100.7",
		"example.com:1000",
		"@",
		"",
	} {
		require.False(t, limitedSource(remoteAddr).IsValid(), remoteAddr)
	}
}
