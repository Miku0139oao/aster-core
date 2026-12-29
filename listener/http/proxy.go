package http

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	N "github.com/Miku0139oao/aster-core/common/net"
	"github.com/Miku0139oao/aster-core/component/auth"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/metacubex/http"
)

const (
	// maxRequestHeaderBytes bounds the request line and headers of one request.
	// Request bodies and tunneled data are not limited.
	maxRequestHeaderBytes = 1 << 20

	// headerLimitReplyTimeout bounds the best-effort reply to a request whose
	// headers are too large. The peer may still be sending and never read it.
	headerLimitReplyTimeout = time.Second
)

// handshakeTimeout is how long a connection may take to send its first accepted
// request. Tests shorten it.
var handshakeTimeout = N.HandshakeTimeout

type bodyWrapper struct {
	io.ReadCloser
	once     sync.Once
	onHitEOF func()
}

func (b *bodyWrapper) Read(p []byte) (n int, err error) {
	n, err = b.ReadCloser.Read(p)
	if err == io.EOF && b.onHitEOF != nil {
		b.once.Do(b.onHitEOF)
	}
	return n, err
}

var (
	connectEstablishedHTTP10 = []byte("HTTP/1.0 200 Connection established\r\n\r\n")
	connectEstablishedHTTP11 = []byte("HTTP/1.1 200 Connection established\r\n\r\n")
	requestHeaderTooLarge    = []byte("HTTP/1.1 431 Request Header Fields Too Large\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
)

func writeConnectEstablished(w io.Writer, protoMajor, protoMinor int) error {
	var err error
	switch {
	case protoMajor == 1 && protoMinor == 1:
		_, err = w.Write(connectEstablishedHTTP11)
	case protoMajor == 1 && protoMinor == 0:
		_, err = w.Write(connectEstablishedHTTP10)
	default:
		_, err = fmt.Fprintf(w, "HTTP/%d.%d 200 Connection established\r\n\r\n", protoMajor, protoMinor)
	}
	return err
}

func newClientWithContext(c net.Conn, tunnel C.Tunnel, additions []inbound.Addition) (*http.Client, context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	return newClient(c, tunnel, additions), ctx, cancel
}

func HandleConn(c net.Conn, tunnel C.Tunnel, store auth.AuthStore, additions ...inbound.Addition) {
	conn := N.NewBufferedConn(c)

	// Both directions are bounded until the first accepted request: replies to
	// rejected requests must not wait forever for a peer that never reads them.
	finishHandshake := N.SetHandshakeDeadline(conn, handshakeTimeout)
	_ = conn.SetWriteDeadline(time.Now().Add(handshakeTimeout))
	handshaking := true

	authenticator := store.Authenticator()
	trusted := authenticator == nil // disable authenticate if lru is nil
	trustedUser := ""               // last username that passed Verify on this connection
	lastUser := ""
	inUserIdx := -1

	var (
		client    *http.Client
		ctx       context.Context
		cancel    context.CancelFunc
		peekMutex sync.Mutex
	)
	defer func() {
		if client != nil {
			client.CloseIdleConnections()
		}
		if cancel != nil {
			cancel()
		}
	}()

	for {
		if client != nil {
			peekMutex.Lock()
		}
		// The background read shares this reader, so the limit may only change
		// while the mutex is held.
		conn.SetReadLimit(maxRequestHeaderBytes)
		request, err := ReadRequest(conn.Reader())
		conn.ClearReadLimit()
		if client != nil {
			peekMutex.Unlock()
		}
		if err != nil {
			if errors.Is(err, N.ErrReadLimitExceeded) {
				_ = conn.SetWriteDeadline(time.Now().Add(headerLimitReplyTimeout))
				_, _ = conn.Write(requestHeaderTooLarge)
			}
			break
		}

		request.RemoteAddr = conn.RemoteAddr().String()
		// Read the proxy keep-alive request header before removeHopByHopHeaders
		// strips Proxy-* headers from the request.
		proxyKeepAlive := isProxyKeepAlive(request.Header.Get("Proxy-Connection"))

		resp, user := authenticate(request, authenticator) // always call authenticate function to get user
		if resp == nil {
			trusted = true
			trustedUser = user
		}

		if trusted {
			if handshaking {
				handshaking = false
				finishHandshake()
				_ = conn.SetWriteDeadline(time.Time{})
			}

			if request.Method == http.MethodConnect {
				// Manual writing to support CONNECT for http 1.0 (workaround for uplay client)
				if err = writeConnectEstablished(conn, request.ProtoMajor, request.ProtoMinor); err != nil {
					break // close connection
				}

				hijacked, metadata := inbound.NewHTTPS(request, conn, additions...)
				metadata.InUser = trustedUser
				tunnel.HandleTCPConn(hijacked, metadata)

				return // hijack connection
			}

			if inUserIdx < 0 {
				additions = append(additions, inbound.Placeholder) // Add a placeholder for InUser
				inUserIdx = len(additions) - 1
			}
			additions[inUserIdx] = inbound.WithInUser(trustedUser)

			if client == nil {
				client, ctx, cancel = newClientWithContext(c, tunnel, additions)
			}

			host := request.Header.Get("Host")
			if host != "" {
				request.Host = host
			}

			request.RequestURI = ""

			if isUpgradeRequest(request) {
				handleUpgrade(conn, request, tunnel, additions...)

				return // hijack connection
			}

			// ensure there is a client with correct additions
			// when the authenticated user changed, outbound client should close idle connections
			if trustedUser != lastUser {
				client.CloseIdleConnections()
				lastUser = trustedUser
			}

			removeHopByHopHeaders(request.Header)
			removeExtraHTTPHostPort(request)

			if request.URL.Scheme == "" || request.URL.Host == "" {
				resp = responseWith(request, http.StatusBadRequest)
			} else {
				request = request.WithContext(ctx)

				startBackgroundRead := func() {
					go func() {
						peekMutex.Lock()
						defer peekMutex.Unlock()
						_, err := conn.Peek(1)
						if err != nil {
							cancel()
						}
					}()
				}
				if request.Body == nil || request.Body == http.NoBody {
					startBackgroundRead()
				} else {
					request.Body = &bodyWrapper{ReadCloser: request.Body, onHitEOF: startBackgroundRead}
				}
				resp, err = client.Do(request)
				if err != nil {
					resp = responseWith(request, http.StatusBadGateway)
				}
			}

			removeHopByHopHeaders(resp.Header)
		}

		keepAlive := proxyKeepAlive
		if !keepAlive {
			resp.Close = true // close connection if keep-alive is not set
		}
		if keepAlive && resp.ContentLength > 0 {
			resp.Close = false // don't need to close connection if content length is positive numbers
		}

		if !resp.Close {
			resp.Header.Set("Proxy-Connection", "keep-alive")
			resp.Header.Set("Connection", "keep-alive")
			resp.Header.Set("Keep-Alive", "timeout=4")
		}

		err = resp.Write(conn)
		if err != nil || resp.Close {
			break // close connection
		}
	}

	_ = conn.Close()
}

func authenticate(request *http.Request, authenticator auth.Authenticator) (resp *http.Response, user string) {
	credential := parseBasicProxyAuthorization(request)
	if credential == "" {
		if authenticator != nil {
			resp = responseWith(request, http.StatusProxyAuthRequired)
			resp.Header.Set("Proxy-Authenticate", "Basic")
			return
		}
		log.Debugln("Auth success from %s -> %s", request.RemoteAddr, user)
		return
	}
	user, pass, err := decodeBasicProxyAuthorization(credential)
	authed := authenticator == nil || (err == nil && authenticator.Verify(user, pass))
	if !authed {
		log.Infoln("Auth failed from %s", request.RemoteAddr)
		// Never expose a username that failed verification.
		return responseWith(request, http.StatusForbidden), ""
	}
	log.Debugln("Auth success from %s -> %s", request.RemoteAddr, user)
	return
}

func responseWith(request *http.Request, statusCode int) *http.Response {
	return &http.Response{
		StatusCode: statusCode,
		Status:     http.StatusText(statusCode),
		Proto:      request.Proto,
		ProtoMajor: request.ProtoMajor,
		ProtoMinor: request.ProtoMinor,
		Header:     http.Header{},
	}
}
