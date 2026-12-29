package dns

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/ca"

	"github.com/metacubex/quic-go"
	"github.com/metacubex/tls"
	D "github.com/miekg/dns"
)

func questionFor(name string) *D.Msg {
	m := new(D.Msg)
	m.SetQuestion(name, D.TypeA)
	m.Id = 0x1234
	m.RecursionDesired = true
	return m
}

func writeDoQReply(stream *quic.Stream, req *D.Msg, id uint16) {
	resp := new(D.Msg)
	resp.SetReply(req)
	resp.Id = id
	resp.Answer = []D.RR{&D.A{
		Hdr: D.RR_Header{Name: req.Question[0].Name, Rrtype: D.TypeA, Class: D.ClassINET, Ttl: 60},
		A:   net.IPv4(93, 184, 216, 34).To4(),
	}}
	packed, err := resp.Pack()
	if err != nil {
		return
	}
	out := make([]byte, 2+len(packed))
	binary.BigEndian.PutUint16(out, uint16(len(packed)))
	copy(out[2:], packed)
	_, _ = stream.Write(out)
}

func startDoQScriptedServer(t *testing.T, handle func(*quic.Stream, *D.Msg)) (addr string, accepts *atomic.Int32) {
	t.Helper()
	certPEM, keyPEM, _, err := ca.NewRandomTLSKeyPair(ca.KeyPairTypeP256)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	if err != nil {
		t.Fatal(err)
	}
	tlsConf := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{NextProtoDQ},
	}
	ln, err := quic.ListenAddr("127.0.0.1:0", tlsConf, &quic.Config{})
	if err != nil {
		t.Fatal(err)
	}
	accepts = new(atomic.Int32)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept(ctx)
			if err != nil {
				return
			}
			accepts.Add(1)
			wg.Add(1)
			go func(c *quic.Conn) {
				defer wg.Done()
				defer c.CloseWithError(QUICCodeNoError, "")
				for {
					stream, err := c.AcceptStream(ctx)
					if err != nil {
						return
					}
					wg.Add(1)
					go func(s *quic.Stream) {
						defer wg.Done()
						defer s.Close()
						var hdr [2]byte
						if _, err := io.ReadFull(s, hdr[:]); err != nil {
							return
						}
						n := int(binary.BigEndian.Uint16(hdr[:]))
						if n == 0 || n > MaxMsgSize {
							return
						}
						buf := make([]byte, n)
						if _, err := io.ReadFull(s, buf); err != nil {
							return
						}
						req := new(D.Msg)
						if err := req.Unpack(buf); err != nil {
							return
						}
						handle(s, req)
					}(stream)
				}
			}(conn)
		}
	}()
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		wg.Wait()
	})
	return ln.Addr().String(), accepts
}

func TestDoQStreamErrorDoesNotCloseSharedConnection(t *testing.T) {
	slowSeen := make(chan struct{})
	releaseSlow := make(chan struct{})
	var slowOnce sync.Once
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSlow) }) }

	addr, accepts := startDoQScriptedServer(t, func(stream *quic.Stream, req *D.Msg) {
		switch req.Question[0].Name {
		case "slow.example.":
			slowOnce.Do(func() { close(slowSeen) })
			<-releaseSlow
			writeDoQReply(stream, req, 0)
		case "bad.example.":
			stream.CancelWrite(quic.StreamErrorCode(4))
		default:
			writeDoQReply(stream, req, 0)
		}
	})
	t.Cleanup(release)
	doq := newTestDoQ(t, addr)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	type result struct {
		msg *D.Msg
		err error
	}
	slowCh := make(chan result, 1)
	go func() {
		msg, err := doq.ExchangeContext(ctx, questionFor("slow.example."))
		slowCh <- result{msg, err}
	}()

	select {
	case <-slowSeen:
	case <-time.After(3 * time.Second):
		t.Fatal("slow query did not reach the server")
	}

	_, badErr := doq.ExchangeContext(ctx, questionFor("bad.example."))
	if badErr == nil {
		t.Fatal("bad query succeeded, want stream error")
	}
	var streamErr *quic.StreamError
	if !errors.As(badErr, &streamErr) {
		t.Fatalf("bad query err = %v, want *quic.StreamError", badErr)
	}
	if !doq.hasConnection() {
		t.Fatal("stream-level error closed the shared QUIC connection")
	}

	release()
	select {
	case res := <-slowCh:
		if res.err != nil {
			t.Fatalf("sibling query failed after stream-level error: %v", res.err)
		}
		if res.msg == nil || len(res.msg.Answer) != 1 {
			t.Fatalf("sibling query answer = %v", res.msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("sibling query did not finish")
	}

	if got := accepts.Load(); got != 1 {
		t.Fatalf("server accepts = %d, want 1 shared connection", got)
	}
}

func TestDoQOpenStreamCancelKeepsConnection(t *testing.T) {
	addr, accepts := startDoQLoopback(t)
	doq := newTestDoQ(t, addr)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := doq.ExchangeContext(ctx, newAQuestion()); err != nil {
		t.Fatal(err)
	}
	conn, err := doq.getConnection(ctx, true)
	if err != nil {
		t.Fatal(err)
	}

	canceled, cancelRun := context.WithCancel(context.Background())
	cancelRun()
	if _, _, err := doq.openStream(canceled, conn); !errors.Is(err, context.Canceled) {
		t.Fatalf("openStream err = %v, want context.Canceled", err)
	}
	if !doq.hasConnection() {
		t.Fatal("canceled OpenStreamSync closed the shared connection")
	}
	if _, err := doq.ExchangeContext(canceled, newAQuestion()); !errors.Is(err, context.Canceled) {
		t.Fatalf("ExchangeContext with canceled ctx err = %v, want context.Canceled", err)
	}
	if !doq.hasConnection() {
		t.Fatal("canceled query closed the shared connection")
	}
	if _, err := doq.ExchangeContext(ctx, newAQuestion()); err != nil {
		t.Fatalf("follow-up query: %v", err)
	}
	if got := accepts.Load(); got != 1 {
		t.Fatalf("server accepts = %d, want 1 shared connection", got)
	}
}

func TestDoQRejectsNonZeroResponseID(t *testing.T) {
	addr, accepts := startDoQScriptedServer(t, func(stream *quic.Stream, req *D.Msg) {
		writeDoQReply(stream, req, 0x4242)
	})
	doq := newTestDoQ(t, addr)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	msg, err := doq.ExchangeContext(ctx, questionFor("id.example."))
	if !errors.Is(err, D.ErrId) {
		t.Fatalf("ExchangeContext err = %v, msg = %v, want D.ErrId", err, msg)
	}
	if msg != nil {
		t.Fatalf("non-zero ID response accepted: %v", msg)
	}
	if !doq.hasConnection() {
		t.Fatal("protocol-violating response closed the shared connection")
	}
	if got := accepts.Load(); got != 1 {
		t.Fatalf("server accepts = %d, want 1 shared connection", got)
	}
}
