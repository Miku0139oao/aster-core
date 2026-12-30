package dns

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	D "github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

// dotMuxServer hands out in-memory connections and runs handle on the server
// side of each. Connections are numbered from 1.
type dotMuxServer struct {
	wait   func(ctx context.Context, index int) error // optional dial latency
	handle func(index int, conn net.Conn)

	dials atomic.Int32
	wg    sync.WaitGroup
}

func (s *dotMuxServer) dial(ctx context.Context) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	index := int(s.dials.Add(1))
	if s.wait != nil {
		if err := s.wait(ctx, index); err != nil {
			return nil, err
		}
	}
	client, server := net.Pipe()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer server.Close()
		s.handle(index, server)
	}()
	return client, nil
}

func newDotMuxClient(server *dotMuxServer) *dnsOverTLS {
	dot := &dnsOverTLS{dialFunc: server.dial}
	dot.connections.SetBaseCap(maxOldDotConns)
	return dot
}

// newDotMuxTestClient also closes the client at the end of the test. In a
// synctest bubble the test then fails if any goroutine is left behind.
func newDotMuxTestClient(t *testing.T, server *dotMuxServer) *dnsOverTLS {
	t.Helper()
	dot := newDotMuxClient(server)
	t.Cleanup(func() {
		_ = dot.Close()
		server.wg.Wait()
	})
	return dot
}

func newDotMuxQuery(name string) *D.Msg {
	q := new(D.Msg)
	q.SetQuestion(name, D.TypeTXT)
	q.Id = 0x1234 // the same for every query, so IDs clash unless they are replaced
	return q
}

func readDotMuxQuery(r io.Reader) (*D.Msg, error) {
	var header [2]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	buf := make([]byte, binary.BigEndian.Uint16(header[:]))
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	q := new(D.Msg)
	if err := q.Unpack(buf); err != nil {
		return nil, err
	}
	return q, nil
}

// writeDotMuxAnswer answers q with a TXT record that repeats its name.
func writeDotMuxAnswer(w io.Writer, q *D.Msg) error {
	name := q.Question[0].Name
	resp := new(D.Msg)
	resp.SetReply(q)
	resp.Answer = []D.RR{&D.TXT{
		Hdr: D.RR_Header{Name: name, Rrtype: D.TypeTXT, Class: D.ClassINET, Ttl: 60},
		Txt: []string{name},
	}}
	packed, err := resp.Pack()
	if err != nil {
		return err
	}
	return writeLengthPrefixed(w, packed)
}

// checkDotMuxAnswer checks that msg is the answer to q and that q kept its ID.
func checkDotMuxAnswer(q, msg *D.Msg, err error) error {
	name := q.Question[0].Name
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if q.Id != 0x1234 {
		return fmt.Errorf("%s: query ID changed to %#x", name, q.Id)
	}
	if msg.Id != q.Id {
		return fmt.Errorf("%s: answer ID %#x, want %#x", name, msg.Id, q.Id)
	}
	if len(msg.Answer) != 1 {
		return fmt.Errorf("%s: %d answers, want 1", name, len(msg.Answer))
	}
	txt, ok := msg.Answer[0].(*D.TXT)
	if !ok || len(txt.Txt) != 1 || txt.Txt[0] != name {
		return fmt.Errorf("%s: got the answer of another query: %s", name, msg.Answer[0])
	}
	return nil
}

// startDotMuxQuery sends one query in the background and checks its answer.
func startDotMuxQuery(ctx context.Context, dot *dnsOverTLS, name string) <-chan error {
	result := make(chan error, 1)
	go func() {
		q := newDotMuxQuery(name)
		msg, err := dot.ExchangeContext(ctx, q)
		result <- checkDotMuxAnswer(q, msg, err)
	}()
	return result
}

// runDotMuxBurst sends size queries at once and returns their joined errors.
func runDotMuxBurst(dot *dnsOverTLS, size int) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	results := make([]<-chan error, size)
	for i := range results {
		results[i] = startDotMuxQuery(ctx, dot, "burst"+strconv.Itoa(i)+".example.")
	}
	errs := make([]error, size)
	for i, result := range results {
		errs[i] = <-result
	}
	return errors.Join(errs...)
}

// answerDotMuxQueries answers every query after delay, all of them at once.
func answerDotMuxQueries(conn net.Conn, delay time.Duration) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		q, err := readDotMuxQuery(conn)
		if err != nil {
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if delay > 0 {
				time.Sleep(delay)
			}
			mu.Lock()
			defer mu.Unlock()
			_ = writeDotMuxAnswer(conn, q)
		}()
	}
}

// swallowDotMuxQueries reads queries without ever answering.
func swallowDotMuxQueries(conn net.Conn) {
	for {
		if _, err := readDotMuxQuery(conn); err != nil {
			return
		}
	}
}

// answerDotMuxSerially answers one query at a time. It hangs up when another
// one arrives before the answer was sent.
func answerDotMuxSerially(conn net.Conn) {
	for {
		q, err := readDotMuxQuery(conn)
		if err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Millisecond))
		_, err = readDotMuxQuery(conn)
		_ = conn.SetReadDeadline(time.Time{})
		if writeDotMuxAnswer(conn, q) != nil || err == nil {
			return
		}
	}
}

// dotMuxScript lets a test decide which queries are answered, and when.
type dotMuxScript struct {
	received chan *D.Msg
	answers  chan *D.Msg
}

func newDotMuxScript() *dotMuxScript {
	return &dotMuxScript{received: make(chan *D.Msg, 64), answers: make(chan *D.Msg)}
}

func (s *dotMuxScript) serve(_ int, conn net.Conn) {
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		for {
			q, err := readDotMuxQuery(conn)
			if err != nil {
				return
			}
			s.received <- q
		}
	}()
	for {
		select {
		case q := <-s.answers:
			_ = writeDotMuxAnswer(conn, q)
		case <-closed:
			return
		}
	}
}

func dotMuxConns(dot *dnsOverTLS) []*dotMuxConn {
	dot.access.Lock()
	defer dot.access.Unlock()
	return append([]*dotMuxConn(nil), dot.muxConns...)
}

func TestDoTMuxOutOfOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const size = 10
		distinctIDs := make(chan int, 1)
		server := &dotMuxServer{handle: func(_ int, conn net.Conn) {
			ids := make(map[uint16]struct{})
			queries := make([]*D.Msg, 0, size)
			for len(queries) < size {
				q, err := readDotMuxQuery(conn)
				if err != nil {
					return
				}
				ids[q.Id] = struct{}{}
				queries = append(queries, q)
			}
			distinctIDs <- len(ids)
			for i := size - 1; i >= 0; i-- {
				if err := writeDotMuxAnswer(conn, queries[i]); err != nil {
					return
				}
			}
			swallowDotMuxQueries(conn)
		}}
		dot := newDotMuxTestClient(t, server)

		require.NoError(t, runDotMuxBurst(dot, size))
		require.Equal(t, size, <-distinctIDs)
		require.EqualValues(t, 1, server.dials.Load())
	})
}

func TestDoTMuxColdBurstSharesConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &dotMuxServer{
			wait:   dotMuxDialLatency(40 * time.Millisecond),
			handle: func(_ int, conn net.Conn) { answerDotMuxQueries(conn, 20*time.Millisecond) },
		}
		dot := newDotMuxTestClient(t, server)

		start := time.Now()
		require.NoError(t, runDotMuxBurst(dot, 64))
		require.Equal(t, 60*time.Millisecond, time.Since(start), "one dial and one round trip")
		require.LessOrEqual(t, server.dials.Load(), int32(maxDotMuxConns))
	})
}

func TestDoTMuxOpensSecondConnectionWhenCrowded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var received [maxDotMuxConns + 1]atomic.Int32
		server := &dotMuxServer{handle: func(index int, conn net.Conn) {
			var queries []*D.Msg
			for {
				select {
				case <-release:
					for _, q := range queries {
						_ = writeDotMuxAnswer(conn, q)
					}
					answerDotMuxQueries(conn, 0)
					return
				default:
				}
				_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
				q, err := readDotMuxQuery(conn)
				_ = conn.SetReadDeadline(time.Time{})
				if err == nil {
					received[index].Add(1)
					queries = append(queries, q)
				} else if errors.Is(err, io.EOF) {
					return
				}
			}
		}}
		dot := newDotMuxTestClient(t, server)

		var results []<-chan error
		send := func(count int) {
			for range count {
				name := "crowd" + strconv.Itoa(len(results)) + ".example."
				results = append(results, startDotMuxQuery(context.Background(), dot, name))
			}
			synctest.Wait()
		}

		send(maxDotMuxPending)
		require.EqualValues(t, 1, server.dials.Load())
		send(1)
		require.EqualValues(t, 2, server.dials.Load(), "one more than the limit opens another connection")
		require.Zero(t, received[2].Load(), "no query waits for the additional connection")
		send(1)
		require.EqualValues(t, 1, received[2].Load(), "the less loaded connection is used")
		send(3 * maxDotMuxPending)
		require.EqualValues(t, maxDotMuxConns, server.dials.Load())

		close(release)
		for _, result := range results {
			require.NoError(t, <-result)
		}
	})
}

func TestDoTMuxFallsBackToSerial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &dotMuxServer{handle: func(_ int, conn net.Conn) { answerDotMuxSerially(conn) }}
		dot := newDotMuxTestClient(t, server)

		require.NoError(t, runDotMuxBurst(dot, 8), "every query is answered even while finding out")
		require.True(t, dot.isSerialOnly())

		require.NoError(t, runDotMuxBurst(dot, 8))
		require.Empty(t, dotMuxConns(dot), "connections are not shared any more")

		// Sharing is tried again after a while. The pooled connections have
		// expired by then too.
		time.Sleep(dotSerialOnlyPeriod)
		require.False(t, dot.isSerialOnly())
		require.NoError(t, runDotMuxBurst(dot, 1))
		require.Len(t, dotMuxConns(dot), 1)

		require.NoError(t, runDotMuxBurst(dot, 8))
		require.True(t, dot.isSerialOnly())
		dot.ResetConnection()
		require.False(t, dot.isSerialOnly(), "a reset forgets what was learned about the server")
	})
}

// Finding out that the server does not support sharing also ends what is still
// shared at that moment, without failing the queries that depend on it.
func TestDoTMuxStopsSharingWhenSerial(t *testing.T) {
	learnSerialOnly := func(t *testing.T, dot *dnsOverTLS) {
		t.Helper()
		dot.access.Lock()
		dot.muxRejects = maxDotMuxRejects
		dot.access.Unlock()
		require.True(t, dot.isSerialOnly())
	}

	t.Run("connection in use", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			script := newDotMuxScript()
			server := &dotMuxServer{handle: func(index int, conn net.Conn) {
				if index == 1 {
					script.serve(index, conn)
					return
				}
				answerDotMuxQueries(conn, 0)
			}}
			dot := newDotMuxTestClient(t, server)

			waiting := startDotMuxQuery(context.Background(), dot, "waiting.example.")
			q := <-script.received
			conn := dotMuxConns(dot)[0]
			learnSerialOnly(t, dot)
			_, lost := conn.lost()
			require.False(t, lost, "a query still waits on it")

			require.NoError(t, runDotMuxBurst(dot, 1))
			require.EqualValues(t, 2, server.dials.Load(), "a new query gets its own connection")

			script.answers <- q
			require.NoError(t, <-waiting)
			_, lost = conn.lost()
			require.True(t, lost, "it ends with its last query")
			require.True(t, dot.isSerialOnly())
			require.Empty(t, dotMuxConns(dot))
		})
	})

	t.Run("idle connection", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			server := &dotMuxServer{handle: func(_ int, conn net.Conn) { answerDotMuxQueries(conn, 0) }}
			dot := newDotMuxTestClient(t, server)
			require.NoError(t, runDotMuxBurst(dot, 1))
			require.Len(t, dotMuxConns(dot), 1)

			learnSerialOnly(t, dot)
			require.Empty(t, dotMuxConns(dot))
			server.wg.Wait() // the server saw the connection close
		})
	})

	t.Run("dial in progress", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			server := &dotMuxServer{
				wait: func(ctx context.Context, index int) error {
					if index > 1 {
						return nil
					}
					<-ctx.Done()
					return ctx.Err()
				},
				handle: func(_ int, conn net.Conn) { answerDotMuxQueries(conn, 0) },
			}
			dot := newDotMuxTestClient(t, server)

			start := time.Now()
			dialing := startDotMuxQuery(context.Background(), dot, "dialing.example.")
			synctest.Wait()
			learnSerialOnly(t, dot)
			require.NoError(t, <-dialing)
			require.Zero(t, time.Since(start), "it does not wait for the shared dial")
			require.EqualValues(t, 2, server.dials.Load())
			require.Empty(t, dotMuxConns(dot))
		})
	})
}

func TestDoTMuxRetriesOnce(t *testing.T) {
	t.Run("on a new connection", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const size = 5
			server := &dotMuxServer{handle: func(index int, conn net.Conn) {
				if index > 1 {
					answerDotMuxQueries(conn, 0)
					return
				}
				for range size {
					if _, err := readDotMuxQuery(conn); err != nil {
						return
					}
				}
			}}
			dot := newDotMuxTestClient(t, server)

			require.NoError(t, runDotMuxBurst(dot, size))
			require.EqualValues(t, 2, server.dials.Load())
			require.False(t, dot.isSerialOnly(), "the server never answered on the lost connection")
		})
	})

	t.Run("and then gives up", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			server := &dotMuxServer{handle: func(_ int, conn net.Conn) {
				_, _ = readDotMuxQuery(conn)
			}}
			dot := newDotMuxTestClient(t, server)

			require.ErrorIs(t, runDotMuxBurst(dot, 1), io.EOF)
			require.EqualValues(t, 2, server.dials.Load())
			require.False(t, dot.isSerialOnly())
		})
	})
}

func TestDoTMuxHalfOpenConnectionIsReplaced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Every odd connection answers one query and then goes silent without
		// closing, like after a WAN re-dial.
		server := &dotMuxServer{handle: func(index int, conn net.Conn) {
			if index%2 == 0 {
				answerDotMuxQueries(conn, 0)
				return
			}
			if q, err := readDotMuxQuery(conn); err == nil {
				_ = writeDotMuxAnswer(conn, q)
			}
			swallowDotMuxQueries(conn)
		}}
		dot := newDotMuxTestClient(t, server)

		for round := range 3 {
			dials := int32(2 * round)
			require.NoError(t, runDotMuxBurst(dot, 1))
			require.Equal(t, dials+1, server.dials.Load())

			start := time.Now()
			require.NoError(t, runDotMuxBurst(dot, 4))
			require.Equal(t, dotReusedConnTimeout, time.Since(start))
			require.Equal(t, dials+2, server.dials.Load(), "all of them share the replacement")
			require.False(t, dot.isSerialOnly(), "silence does not mean the server refuses sharing")

			// Let the healthy connection expire.
			time.Sleep(maxDotConnIdle + time.Second)
		}
	})
}

func TestDoTMuxUnansweredQueryIsRetriedSeparately(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The first connection never answers one particular name, but keeps
		// working for all others.
		server := &dotMuxServer{handle: func(index int, conn net.Conn) {
			if index > 1 {
				answerDotMuxQueries(conn, 0)
				return
			}
			for {
				q, err := readDotMuxQuery(conn)
				if err != nil {
					return
				}
				if q.Question[0].Name != "ignored.example." {
					_ = writeDotMuxAnswer(conn, q)
				}
			}
		}}
		dot := newDotMuxTestClient(t, server)
		require.NoError(t, runDotMuxBurst(dot, 1))

		start := time.Now()
		ignored := startDotMuxQuery(context.Background(), dot, "ignored.example.")
		synctest.Wait()
		require.NoError(t, runDotMuxBurst(dot, 3))
		require.Zero(t, time.Since(start), "others are answered right away")

		require.NoError(t, <-ignored)
		require.Equal(t, dotReusedConnTimeout, time.Since(start))
		require.EqualValues(t, 2, server.dials.Load())

		conns := dotMuxConns(dot)
		require.Len(t, conns, 1)
		_, lost := conns[0].lost()
		require.False(t, lost, "the connection still works for others")
		require.False(t, dot.isSerialOnly())
	})
}

func TestDoTMuxSlowFirstAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		delay := dotReusedConnTimeout + time.Second
		server := &dotMuxServer{handle: func(_ int, conn net.Conn) { answerDotMuxQueries(conn, delay) }}
		dot := newDotMuxTestClient(t, server)

		start := time.Now()
		require.NoError(t, runDotMuxBurst(dot, 1))
		require.Equal(t, delay, time.Since(start))
		require.EqualValues(t, 1, server.dials.Load(), "a new connection gets the full time")
	})
}

func TestDoTMuxImpatientCallerKeepsConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const delay = 200 * time.Millisecond
		server := &dotMuxServer{handle: func(index int, conn net.Conn) {
			if index > 1 {
				answerDotMuxQueries(conn, 0)
				return
			}
			answerDotMuxQueries(conn, delay)
		}}
		dot := newDotMuxTestClient(t, server)
		require.NoError(t, runDotMuxBurst(dot, 1))

		patient := startDotMuxQuery(context.Background(), dot, "patient.example.")
		ctx, cancel := context.WithTimeout(context.Background(), delay/2)
		defer cancel()
		require.NoError(t, <-startDotMuxQuery(ctx, dot, "impatient.example."), "retried within its own deadline")
		require.NoError(t, <-patient)

		conns := dotMuxConns(dot)
		require.Len(t, conns, 1)
		_, lost := conns[0].lost()
		require.False(t, lost)
	})
}

func TestDoTMuxCancelLeavesOthersWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		script := newDotMuxScript()
		server := &dotMuxServer{handle: script.serve}
		dot := newDotMuxTestClient(t, server)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		canceled := startDotMuxQuery(ctx, dot, "canceled.example.")
		waiting := startDotMuxQuery(context.Background(), dot, "waiting.example.")
		first, second := <-script.received, <-script.received

		cancel()
		require.ErrorIs(t, <-canceled, context.Canceled)

		script.answers <- first
		script.answers <- second
		require.NoError(t, <-waiting)

		later := startDotMuxQuery(context.Background(), dot, "later.example.")
		script.answers <- <-script.received
		require.NoError(t, <-later)
		require.EqualValues(t, 1, server.dials.Load())
	})
}

func TestDoTMuxLateAnswerIsNotMisdelivered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		script := newDotMuxScript()
		server := &dotMuxServer{handle: script.serve}
		dot := newDotMuxTestClient(t, server)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		canceled := startDotMuxQuery(ctx, dot, "canceled.example.")
		old := <-script.received
		cancel()
		require.ErrorIs(t, <-canceled, context.Canceled)

		// Make the abandoned ID the next one in line.
		conn := dotMuxConns(dot)[0]
		conn.mu.Lock()
		conn.nextID = old.Id - 1
		conn.mu.Unlock()
		waiting := startDotMuxQuery(context.Background(), dot, "waiting.example.")
		current := <-script.received
		require.NotEqual(t, old.Id, current.Id, "the ID is taken until its answer arrives")

		unknown := old.Copy()
		unknown.Id = current.Id + 100
		mismatched := old.Copy()
		mismatched.Id = current.Id
		for _, stray := range []*D.Msg{old, unknown, mismatched} {
			script.answers <- stray
		}
		synctest.Wait()
		select {
		case err := <-waiting:
			t.Fatalf("finished on a stray answer: %v", err)
		default:
		}

		script.answers <- current
		require.NoError(t, <-waiting)

		conn.mu.Lock()
		defer conn.mu.Unlock()
		require.Empty(t, conn.pending, "the late answer released its ID")
		require.Zero(t, conn.abandoned)
	})
}

func TestDoTMuxReplacesConnectionWithTooManyUnanswered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &dotMuxServer{handle: func(_ int, conn net.Conn) { answerDotMuxQueries(conn, 0) }}
		dot := newDotMuxTestClient(t, server)
		require.NoError(t, runDotMuxBurst(dot, 1))

		conn := dotMuxConns(dot)[0]
		conn.mu.Lock()
		conn.abandoned = maxDotMuxAbandoned
		conn.mu.Unlock()

		require.NoError(t, runDotMuxBurst(dot, 4))
		require.EqualValues(t, 2, server.dials.Load())
		_, lost := conn.lost()
		require.True(t, lost)
	})
}

func TestDoTMuxIdleConnectionCloses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &dotMuxServer{handle: func(_ int, conn net.Conn) { answerDotMuxQueries(conn, 0) }}
		dot := newDotMuxTestClient(t, server)
		require.NoError(t, runDotMuxBurst(dot, 1))
		conn := dotMuxConns(dot)[0]

		// Every use starts the idle time over.
		for range 3 {
			time.Sleep(maxDotConnIdle - time.Second)
			require.NoError(t, runDotMuxBurst(dot, 1))
		}
		require.EqualValues(t, 1, server.dials.Load())

		time.Sleep(maxDotConnIdle + time.Second)
		server.wg.Wait() // the server saw the connection close
		_, lost := conn.lost()
		require.True(t, lost)

		require.NoError(t, runDotMuxBurst(dot, 1))
		require.EqualValues(t, 2, server.dials.Load())
	})
}

func TestDoTMuxResetRetriesWaitingQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &dotMuxServer{handle: func(index int, conn net.Conn) {
			if index == 1 {
				swallowDotMuxQueries(conn)
				return
			}
			answerDotMuxQueries(conn, 0)
		}}
		dot := newDotMuxTestClient(t, server)

		start := time.Now()
		var results []<-chan error
		for i := range 5 {
			results = append(results, startDotMuxQuery(context.Background(), dot, "reset"+strconv.Itoa(i)+".example."))
		}
		synctest.Wait()
		dot.ResetConnection()
		for _, result := range results {
			require.NoError(t, <-result)
		}
		require.Zero(t, time.Since(start), "nobody waits for a timeout")
		require.EqualValues(t, 2, server.dials.Load())
	})
}

func TestDoTMuxResetDuringDial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &dotMuxServer{
			wait: func(ctx context.Context, index int) error {
				if index > 1 {
					return nil
				}
				<-ctx.Done()
				return ctx.Err()
			},
			handle: func(_ int, conn net.Conn) { answerDotMuxQueries(conn, 0) },
		}
		dot := newDotMuxTestClient(t, server)

		result := startDotMuxQuery(context.Background(), dot, "dialing.example.")
		synctest.Wait()
		dot.ResetConnection()
		require.NoError(t, <-result)
		require.EqualValues(t, 2, server.dials.Load())
	})
}

func TestDoTMuxCloseReleasesEveryone(t *testing.T) {
	t.Run("waiting for an answer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			server := &dotMuxServer{handle: func(_ int, conn net.Conn) { swallowDotMuxQueries(conn) }}
			dot := newDotMuxTestClient(t, server)
			testDotMuxClose(t, dot)
			require.EqualValues(t, 1, server.dials.Load())
		})
	})

	t.Run("waiting for a dial", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			server := &dotMuxServer{wait: func(ctx context.Context, _ int) error {
				<-ctx.Done()
				return ctx.Err()
			}}
			dot := newDotMuxTestClient(t, server)
			testDotMuxClose(t, dot)
			require.EqualValues(t, 1, server.dials.Load())
		})
	})
}

func testDotMuxClose(t *testing.T, dot *dnsOverTLS) {
	t.Helper()
	start := time.Now()
	var results []<-chan error
	for i := range 5 {
		results = append(results, startDotMuxQuery(context.Background(), dot, "close"+strconv.Itoa(i)+".example."))
	}
	synctest.Wait()
	require.NoError(t, dot.Close())
	for _, result := range results {
		require.ErrorIs(t, <-result, net.ErrClosed)
	}
	require.Zero(t, time.Since(start))

	_, err := dot.ExchangeContext(context.Background(), newDotMuxQuery("later.example."))
	require.ErrorIs(t, err, net.ErrClosed)
}

func TestDoTMuxDialIsSharedAndOutlivesItsStarter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		server := &dotMuxServer{
			wait: func(ctx context.Context, _ int) error {
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
			handle: func(_ int, conn net.Conn) { answerDotMuxQueries(conn, 0) },
		}
		dot := newDotMuxTestClient(t, server)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		starter := startDotMuxQuery(ctx, dot, "starter.example.")
		synctest.Wait()
		joined := startDotMuxQuery(context.Background(), dot, "joined.example.")
		synctest.Wait()

		cancel()
		require.ErrorIs(t, <-starter, context.Canceled, "a waiting query follows its own context")
		close(release)
		require.NoError(t, <-joined)
		require.EqualValues(t, 1, server.dials.Load())
	})
}

func TestDoTMuxIsNotUsedWithDisableReuse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &dotMuxServer{handle: func(_ int, conn net.Conn) { answerDotMuxQueries(conn, 0) }}
		dot := newDotMuxTestClient(t, server)
		dot.disableReuse = true

		require.NoError(t, runDotMuxBurst(dot, 4))
		require.EqualValues(t, 4, server.dials.Load())
		require.Empty(t, dotMuxConns(dot))
		require.Zero(t, dot.connections.Len())
	})
}

func TestDoTMuxClientIsCollected(t *testing.T) {
	disconnected := make(chan struct{})
	server := &dotMuxServer{handle: func(_ int, conn net.Conn) {
		answerDotMuxQueries(conn, 0)
		close(disconnected)
	}}
	useDotMuxClientOnce(t, server)

	// The finalizer of the client closes the connection, long before the
	// connection would be closed for being idle.
	timeout := time.After(10 * time.Second)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		runtime.GC()
		select {
		case <-disconnected:
			server.wg.Wait()
			return
		case <-timeout:
			t.Fatal("the shared connection keeps its client alive")
		case <-tick.C:
		}
	}
}

//go:noinline
func useDotMuxClientOnce(t *testing.T, server *dotMuxServer) {
	t.Helper()
	dot := newDotMuxClient(server)
	runtime.SetFinalizer(dot, (*dnsOverTLS).Close)
	require.NoError(t, runDotMuxBurst(dot, 1))
	require.Len(t, dotMuxConns(dot), 1)
}

// TestDoTMuxAllocations compares a query on a shared connection with one on a
// pooled connection, over sockets because deadlines of net.Pipe allocate.
func TestDoTMuxAllocations(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer conn.Close()
				echoDotMuxQueries(conn)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		wg.Wait()
	})

	measure := func(serial bool) float64 {
		dot := &dnsOverTLS{dialFunc: func(ctx context.Context) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "tcp", listener.Addr().String())
		}}
		dot.connections.SetBaseCap(maxOldDotConns)
		defer dot.Close()
		if serial {
			dot.serialOnlyUntil = time.Now().Add(time.Hour)
		}
		q := newAQuestion()
		exchange := func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := dot.ExchangeContext(ctx, q); err != nil {
				t.Error(err)
			}
		}
		exchange() // dial
		return testing.AllocsPerRun(200, exchange)
	}

	pooled, shared := measure(true), measure(false)
	if shared > pooled {
		t.Fatalf("a query on a shared connection allocates %v times, on a pooled one %v times", shared, pooled)
	}
}

// echoDotMuxQueries sends every query back as its own empty answer, without
// allocating.
func echoDotMuxQueries(conn net.Conn) {
	var frame [512]byte
	for {
		if _, err := io.ReadFull(conn, frame[:2]); err != nil {
			return
		}
		size := 2 + int(binary.BigEndian.Uint16(frame[:2]))
		if size > len(frame) {
			return
		}
		if _, err := io.ReadFull(conn, frame[2:size]); err != nil {
			return
		}
		frame[4] |= 0x80 // response
		if _, err := conn.Write(frame[:size]); err != nil {
			return
		}
	}
}

func TestSameDNSName(t *testing.T) {
	for _, test := range []struct {
		a, b string
		same bool
	}{
		{"www.example.com.", "www.example.com.", true},
		{"WWW.Example.COM.", "www.example.com.", true},
		{"foo bar.example.", `foo\ bar.example.`, true},
		{`foo\032bar.example.`, `foo\ bar.example.`, true},
		{".", ".", true},
		{"www.example.com.", "www.example.org.", false},
		{"www.example.com.", "example.com.", false},
		{"a@.example.", "a`.example.", false},
		{"no-trailing-dot", "no-trailing-dot.", false},
	} {
		require.Equal(t, test.same, sameDNSName(test.a, test.b), "%q and %q", test.a, test.b)
		require.Equal(t, test.same, sameDNSName(test.b, test.a), "%q and %q", test.b, test.a)
	}
}

func TestPackDoTFrameLargeQuery(t *testing.T) {
	q := newDotMuxQuery("large.example.")
	for i := range 64 {
		q.Extra = append(q.Extra, &D.TXT{
			Hdr: D.RR_Header{Name: "large.example.", Rrtype: D.TypeTXT, Class: D.ClassINET},
			Txt: []string{"record " + strconv.Itoa(i)},
		})
	}
	want, err := q.Pack()
	require.NoError(t, err)
	require.Greater(t, len(want), dotFrameBufferSize)

	frame, err := packDoTFrame(q)
	require.NoError(t, err)
	require.EqualValues(t, len(want), binary.BigEndian.Uint16(frame))
	require.Equal(t, want, frame[2:])
}

func dotMuxDialLatency(latency time.Duration) func(context.Context, int) error {
	return func(ctx context.Context, _ int) error {
		select {
		case <-time.After(latency):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// BenchmarkDoTBurst resolves a burst of names with a cold client, as when a web
// page is opened. old gives every query its own connection, new shares them.
func BenchmarkDoTBurst(b *testing.B) {
	for _, mode := range []struct {
		name   string
		serial bool
	}{
		{"old", true},
		{"new", false},
	} {
		b.Run(mode.name, func(b *testing.B) {
			for _, size := range []int{1, 16, 64} {
				b.Run(strconv.Itoa(size), func(b *testing.B) {
					benchmarkDoTBurst(b, size, mode.serial)
				})
			}
		})
	}
}

func benchmarkDoTBurst(b *testing.B, size int, serial bool) {
	b.ReportAllocs()
	var dials int
	for i := 0; i < b.N; i++ {
		server := &dotMuxServer{
			wait:   dotMuxDialLatency(40 * time.Millisecond),
			handle: func(_ int, conn net.Conn) { answerDotMuxQueries(conn, 20*time.Millisecond) },
		}
		dot := newDotMuxClient(server)
		if serial {
			dot.serialOnlyUntil = time.Now().Add(time.Hour)
		}
		err := runDotMuxBurst(dot, size)

		b.StopTimer()
		_ = dot.Close()
		server.wg.Wait()
		if err != nil {
			b.Fatal(err)
		}
		count := int(server.dials.Load())
		if !serial && count > maxDotMuxConns {
			b.Fatalf("%d dials for %d queries, want at most %d", count, size, maxDotMuxConns)
		}
		dials += count
		b.StartTimer()
	}
	b.ReportMetric(float64(dials)/float64(b.N), "dials/op")
}
