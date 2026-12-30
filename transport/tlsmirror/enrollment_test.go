package tlsmirror

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/metacubex/http"
	"github.com/stretchr/testify/require"
)

// enrollmentTestTimeout bounds every wait. It is shorter than the default
// timeouts of the server, so no test passes only because one of them expired.
const enrollmentTestTimeout = 5 * time.Second

func newEnrollmentConnPair(t *testing.T) (client, server net.Conn) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	client, err = net.Dial("tcp", listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	server, err = listener.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Close() })
	return client, server
}

type enrollmentTestServer struct {
	client net.Conn
	done   chan struct{}
	err    error // valid once done is closed
}

func startEnrollmentServer(t *testing.T, ctx context.Context, primaryKey string) *enrollmentTestServer {
	t.Helper()
	client, conn := newEnrollmentConnPair(t)
	server := &enrollmentTestServer{client: client, done: make(chan struct{})}
	go func() {
		defer close(server.done)
		server.err = ServeEnrollmentControlConnection(ctx, conn, primaryKey)
	}()
	t.Cleanup(func() {
		_ = client.Close()
		_ = conn.Close()
		server.requireReturned(t)
	})
	return server
}

func (s *enrollmentTestServer) requireReturned(t *testing.T) {
	t.Helper()
	select {
	case <-s.done:
		require.NoError(t, s.err)
	case <-time.After(enrollmentTestTimeout):
		t.Fatal("the enrollment server did not return")
	}
}

// requireClosed waits until the server has closed the connection and returned.
// It reads from the connection, so no transport may be using it.
func (s *enrollmentTestServer) requireClosed(t *testing.T) {
	t.Helper()
	require.NoError(t, s.client.SetReadDeadline(time.Now().Add(enrollmentTestTimeout)))
	_, err := io.Copy(io.Discard, s.client)
	require.False(t, errors.Is(err, os.ErrDeadlineExceeded), "the enrollment connection was not closed")
	s.requireReturned(t)
}

func (s *enrollmentTestServer) transport(t *testing.T) trafficHTTPTransport {
	t.Helper()
	transport, err := newTrafficHTTPTransport(context.Background(), s.client, "h2")
	require.NoError(t, err)
	return transport
}

func postEnrollment(t *testing.T, transport trafficHTTPTransport, body io.Reader) (status int, response []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), enrollmentTestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://enrollment.test", body)
	require.NoError(t, err)
	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	// A refused request may be reset after the reply, so only the status is
	// reliable then. Callers check the content of successful responses.
	response, _ = io.ReadAll(resp.Body)
	return resp.StatusCode, response
}

func requireEnrolled(t *testing.T, transport trafficHTTPTransport, message []byte) {
	t.Helper()
	status, response := postEnrollment(t, transport, bytes.NewReader(message))
	require.Equal(t, http.StatusOK, status)
	enrolled, err := unmarshalEnrollmentConfirmationResp(response)
	require.NoError(t, err)
	require.True(t, enrolled)
}

// testEnrollment is a mirrored connection that is waiting for confirmation.
type testEnrollment struct {
	primaryKey   []byte
	clientRandom [32]byte
	serverRandom [32]byte
}

func newTestEnrollment(t *testing.T, primaryKey string) testEnrollment {
	t.Helper()
	key, err := DecodePrimaryKey(primaryKey)
	require.NoError(t, err)
	enrollment := testEnrollment{primaryKey: key}
	_, err = rand.Read(enrollment.clientRandom[:])
	require.NoError(t, err)
	_, err = rand.Read(enrollment.serverRandom[:])
	require.NoError(t, err)
	return enrollment
}

func (e testEnrollment) register(t *testing.T) {
	t.Helper()
	remove, err := enrollmentProcessorFor(e.primaryKey).add(e.clientRandom, e.serverRandom, nil)
	require.NoError(t, err)
	t.Cleanup(remove)
}

func (e testEnrollment) message() []byte {
	return marshalEnrollmentConfirmationReq(enrollmentConfirmationReq{
		clientRandom: e.clientRandom[:],
		serverRandom: e.serverRandom[:],
	})
}

// verify runs the client side of the exchange over connections from dial.
func (e testEnrollment) verify(dial EnrollmentDialer) error {
	conn := &Conn{
		primaryKey: e.primaryKey,
		mirror: &mirrorConn{
			clientRandom:      e.clientRandom,
			serverRandom:      e.serverRandom,
			clientRandomReady: true,
			serverRandomReady: true,
		},
	}
	return conn.verifyConnectionEnrollment(context.Background(), ClientConfig{
		Config:           Config{ConnectionEnrolment: &ConnectionEnrolment{}},
		EnrollmentDialer: dial,
	})
}

// padEnrollmentMessage grows message to size with a field that both sides skip.
func padEnrollmentMessage(t *testing.T, message []byte, size int) []byte {
	t.Helper()
	// The tag takes one byte and the length two.
	padding := make([]byte, size-len(message)-3)
	padded := appendProtoBytes(append([]byte(nil), message...), 15, padding)
	require.Len(t, padded, size)
	return padded
}

func setEnrollmentTimeout(t *testing.T, target *time.Duration, value time.Duration) {
	t.Helper()
	previous := *target
	*target = value
	t.Cleanup(func() { *target = previous })
}

func TestEnrollment(t *testing.T) {
	primaryKey := GeneratePrimaryKey()

	dialServer := func(t *testing.T, address *string) EnrollmentDialer {
		return func(_ context.Context, _, target string) (net.Conn, error) {
			*address = target
			return startEnrollmentServer(t, context.Background(), primaryKey).client, nil
		}
	}

	t.Run("registered connection", func(t *testing.T) {
		enrollment := newTestEnrollment(t, primaryKey)
		enrollment.register(t)
		host, err := ServerIdentifierHost(enrollment.primaryKey)
		require.NoError(t, err)

		var address string
		require.NoError(t, enrollment.verify(dialServer(t, &address)))
		require.Equal(t, net.JoinHostPort(host, "80"), address)
	})

	t.Run("unknown connection", func(t *testing.T) {
		var address string
		err := newTestEnrollment(t, primaryKey).verify(dialServer(t, &address))
		require.ErrorContains(t, err, "connection enrollment failed")
	})
}

func TestEnrollmentLimitsBody(t *testing.T) {
	primaryKey := GeneratePrimaryKey()
	enrollment := newTestEnrollment(t, primaryKey)
	enrollment.register(t)

	t.Run("at the limit", func(t *testing.T) {
		transport := startEnrollmentServer(t, context.Background(), primaryKey).transport(t)
		requireEnrolled(t, transport, padEnrollmentMessage(t, enrollment.message(), maxEnrollmentBodySize))
	})

	for _, tc := range []struct {
		name string
		size int
	}{
		{name: "one byte above the limit", size: maxEnrollmentBodySize + 1},
		{name: "5 KiB", size: 5 << 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := startEnrollmentServer(t, context.Background(), primaryKey).transport(t)
			message := padEnrollmentMessage(t, enrollment.message(), tc.size)
			status, _ := postEnrollment(t, transport, bytes.NewReader(message))
			require.Equal(t, http.StatusRequestEntityTooLarge, status)
		})
	}
}

func TestEnrollmentClientLimitsResponse(t *testing.T) {
	verify := func(t *testing.T, size int) error {
		response := padEnrollmentMessage(t, marshalEnrollmentConfirmationResp(true), size)
		return newTestEnrollment(t, GeneratePrimaryKey()).verify(func(context.Context, string, string) (net.Conn, error) {
			client, conn := newEnrollmentConnPair(t)
			server := &http.Server{
				Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write(response)
				}),
				Protocols: new(http.Protocols),
			}
			server.Protocols.SetHTTP2(true)
			server.Protocols.SetUnencryptedHTTP2(true)
			go func() { _ = server.Serve(newSingleConnListener(conn)) }()
			t.Cleanup(func() { _ = server.Close() })
			return client, nil
		})
	}

	require.NoError(t, verify(t, maxEnrollmentBodySize))
	require.ErrorContains(t, verify(t, maxEnrollmentBodySize+1), "too large")
}

func TestEnrollmentRejectsInvalidGroups(t *testing.T) {
	primaryKey := GeneratePrimaryKey()
	enrollment := newTestEnrollment(t, primaryKey)
	enrollment.register(t)

	for _, tc := range []struct {
		name  string
		group []byte
	}{
		{name: "unterminated", group: []byte{1<<3 | 3}},
		{name: "nested", group: bytes.Repeat([]byte{1<<3 | 3}, 1024)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := startEnrollmentServer(t, context.Background(), primaryKey).transport(t)
			message := append(enrollment.message(), tc.group...)
			status, _ := postEnrollment(t, transport, bytes.NewReader(message))
			require.Equal(t, http.StatusBadRequest, status)

			_, err := unmarshalEnrollmentConfirmationResp(append(marshalEnrollmentConfirmationResp(true), tc.group...))
			require.Error(t, err)
		})
	}
}

func TestEnrollmentServerTimeouts(t *testing.T) {
	const timeout = 200 * time.Millisecond

	t.Run("no data", func(t *testing.T) {
		setEnrollmentTimeout(t, &enrollmentTimeouts.readHeader, timeout)
		startEnrollmentServer(t, context.Background(), testPrimaryKey).requireClosed(t)
	})

	t.Run("no data with only the handshake timeout", func(t *testing.T) {
		setEnrollmentTimeout(t, &enrollmentTimeouts.handshake, timeout)
		startEnrollmentServer(t, context.Background(), testPrimaryKey).requireClosed(t)
	})

	t.Run("partial preface", func(t *testing.T) {
		setEnrollmentTimeout(t, &enrollmentTimeouts.readHeader, timeout)
		server := startEnrollmentServer(t, context.Background(), testPrimaryKey)
		_, err := server.client.Write([]byte("PRI * HT"))
		require.NoError(t, err)
		server.requireClosed(t)
	})

	t.Run("connection without a request", func(t *testing.T) {
		setEnrollmentTimeout(t, &enrollmentTimeouts.handshake, timeout)
		server := startEnrollmentServer(t, context.Background(), testPrimaryKey)
		server.transport(t)
		server.requireReturned(t)
	})

	t.Run("idle connection", func(t *testing.T) {
		setEnrollmentTimeout(t, &enrollmentTimeouts.idle, timeout)
		server := startEnrollmentServer(t, context.Background(), testPrimaryKey)
		server.transport(t)
		server.requireReturned(t)
	})

	t.Run("stalled body", func(t *testing.T) {
		setEnrollmentTimeout(t, &enrollmentTimeouts.read, timeout)
		transport := startEnrollmentServer(t, context.Background(), testPrimaryKey).transport(t)
		body, writer := io.Pipe()
		t.Cleanup(func() { _ = writer.Close() })
		status, _ := postEnrollment(t, transport, body)
		require.Equal(t, http.StatusBadRequest, status)
	})

	t.Run("handshake timeout ends with the first request", func(t *testing.T) {
		const handshake = time.Second
		setEnrollmentTimeout(t, &enrollmentTimeouts.handshake, handshake)
		enrollment := newTestEnrollment(t, testPrimaryKey)
		enrollment.register(t)

		server := startEnrollmentServer(t, context.Background(), testPrimaryKey)
		transport := server.transport(t)
		requireEnrolled(t, transport, enrollment.message())
		for start := time.Now(); time.Since(start) < handshake+timeout; {
			time.Sleep(timeout / 4)
			requireEnrolled(t, transport, enrollment.message())
		}
	})
}

func TestEnrollmentServerStopsWithContext(t *testing.T) {
	t.Run("while serving", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		server := startEnrollmentServer(t, ctx, testPrimaryKey)
		server.transport(t)
		cancel()
		server.requireReturned(t)
	})

	t.Run("before serving", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		startEnrollmentServer(t, ctx, testPrimaryKey).requireClosed(t)
	})
}

func TestEnrollmentLeavesNoGoroutines(t *testing.T) {
	const rounds = 50

	primaryKey := GeneratePrimaryKey()
	enrollment := newTestEnrollment(t, primaryKey)
	enrollment.register(t)
	enroll := func() {
		require.NoError(t, enrollment.verify(func(context.Context, string, string) (net.Conn, error) {
			return startEnrollmentServer(t, context.Background(), primaryKey).client, nil
		}))
	}

	// The first round starts whatever the libraries keep for the process.
	enroll()
	baseline := runtime.NumGoroutine()
	for range rounds {
		enroll()
	}

	deadline := time.Now().Add(enrollmentTestTimeout)
	for runtime.NumGoroutine() > baseline {
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines remain after %d enrollments, started with %d", runtime.NumGoroutine(), rounds, baseline)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
