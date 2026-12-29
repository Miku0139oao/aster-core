package httputils

import (
	"net"
	"testing"
	"time"

	"github.com/metacubex/http"
	"github.com/stretchr/testify/require"
)

const closeTestTimeout = 5 * time.Second

func TestCloseTransportClosesActiveConns(t *testing.T) {
	for _, test := range []struct {
		name       string
		protoMajor int
		enable     func(*http.Protocols)
	}{
		{"http1", 1, func(p *http.Protocols) { p.SetHTTP1(true) }},
		{"h2c", 2, func(p *http.Protocols) { p.SetUnencryptedHTTP2(true) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)

			handling := make(chan int, 1)
			closed := make(chan struct{}, 1)
			serverProtocols := new(http.Protocols)
			test.enable(serverProtocols)
			server := &http.Server{
				Protocols: serverProtocols,
				// The handler never answers; only losing the client ends it.
				Handler: http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
					select {
					case handling <- request.ProtoMajor:
					default:
					}
					<-request.Context().Done()
				}),
				ConnState: func(_ net.Conn, state http.ConnState) {
					if state != http.StateClosed {
						return
					}
					select {
					case closed <- struct{}{}:
					default:
					}
				},
			}
			served := make(chan error, 1)
			go func() { served <- server.Serve(listener) }()
			t.Cleanup(func() {
				_ = server.Close()
				select {
				case err := <-served:
					require.ErrorIs(t, err, http.ErrServerClosed)
				case <-time.After(closeTestTimeout):
					t.Error("timed out waiting for the server to stop")
				}
			})

			clientProtocols := new(http.Protocols)
			test.enable(clientProtocols)
			transport := &http.Transport{Protocols: clientProtocols}
			request, err := http.NewRequest(http.MethodGet, "http://"+listener.Addr().String()+"/", nil)
			require.NoError(t, err)

			roundTrip := make(chan error, 1)
			go func() {
				response, err := transport.RoundTrip(request)
				if err == nil {
					_ = response.Body.Close()
				}
				roundTrip <- err
			}()

			select {
			case protoMajor := <-handling:
				require.Equal(t, test.protoMajor, protoMajor)
			case err := <-roundTrip:
				t.Fatalf("request ended before it was handled: %v", err)
			case <-time.After(closeTestTimeout):
				t.Fatal("timed out waiting for the handler")
			}

			CloseTransport(transport)

			select {
			case <-closed:
			case <-time.After(closeTestTimeout):
				t.Fatal("server connection is still open")
			}
			select {
			case err := <-roundTrip:
				require.Error(t, err)
			case <-time.After(closeTestTimeout):
				t.Fatal("request is still in flight")
			}
		})
	}
}
