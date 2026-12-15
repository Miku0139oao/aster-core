package dns

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestDoTIdlePooledConnectionIsDiscardedBeforeReuse(t *testing.T) {
	req := newAQuestion()
	packedResp := packedAReply(req)

	staleClient, staleServer := net.Pipe()
	defer staleClient.Close()
	defer staleServer.Close()
	goodClient, goodServer := net.Pipe()
	defer goodClient.Close()
	defer goodServer.Close()

	dot := &dnsOverTLS{}
	dot.connections.SetBaseCap(maxOldDotConns)
	dot.connections.PushBack(&dotConn{conn: goodClient, lastUsed: time.Now()})
	// LIFO would pick the stale connection first if idle eviction were missing.
	dot.connections.PushBack(&dotConn{conn: staleClient, lastUsed: time.Now().Add(-time.Hour)})

	replyDone := make(chan error, 1)
	go func() { replyDone <- serveDoTReply(goodServer, packedResp) }()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	msg, err := dot.ExchangeContext(ctx, req)
	if err != nil {
		t.Fatalf("ExchangeContext: %v", err)
	}
	if msg == nil || len(msg.Answer) != 1 {
		t.Fatal("missing answer from healthy pooled connection")
	}
	if err := <-replyDone; err != nil {
		t.Fatalf("serve healthy conn: %v", err)
	}
	if dot.connections.Len() != 1 {
		t.Fatalf("pooled conns = %d, want 1", dot.connections.Len())
	}
}

func TestDoTUnresponsiveReusedConnRetriesFreshWithinBudget(t *testing.T) {
	originalTimeout := dotReusedConnTimeout
	dotReusedConnTimeout = 30 * time.Millisecond
	t.Cleanup(func() { dotReusedConnTimeout = originalTimeout })

	req := newAQuestion()
	packedResp := packedAReply(req)

	staleClient, staleServer := net.Pipe()
	defer staleClient.Close()
	defer staleServer.Close()
	goodClient, goodServer := net.Pipe()
	defer goodClient.Close()
	defer goodServer.Close()

	dot := &dnsOverTLS{}
	dot.connections.SetBaseCap(maxOldDotConns)
	dot.connections.PushBack(&dotConn{conn: staleClient, lastUsed: time.Now()})
	dot.dialFunc = func(context.Context) (net.Conn, error) { return goodClient, nil }

	// The stale server reads the query but never answers, like a half-open
	// connection left behind by a WAN re-dial.
	go func() {
		_ = readLengthPrefixedQuery(staleServer)
		buf := make([]byte, 1)
		_, _ = staleServer.Read(buf)
		_ = staleServer.Close()
	}()
	replyDone := make(chan error, 1)
	go func() { replyDone <- serveDoTReply(goodServer, packedResp) }()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	msg, err := dot.ExchangeContext(ctx, req)
	if err != nil {
		t.Fatalf("ExchangeContext: %v", err)
	}
	if msg == nil || len(msg.Answer) != 1 {
		t.Fatal("missing answer after retrying on healthy pooled connection")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("stale reused connection consumed %v before retry", elapsed)
	}
	if err := <-replyDone; err != nil {
		t.Fatalf("serve healthy conn: %v", err)
	}
}

func TestDoTStalePooledConnsRetryWithFreshDialNotAnotherPooledConn(t *testing.T) {
	originalTimeout := dotReusedConnTimeout
	dotReusedConnTimeout = 20 * time.Millisecond
	t.Cleanup(func() { dotReusedConnTimeout = originalTimeout })

	req := newAQuestion()
	packedResp := packedAReply(req)

	dot := &dnsOverTLS{}
	dot.connections.SetBaseCap(maxOldDotConns)

	// Several stale pooled connections stacked on top of a healthy one. Each
	// stale conn blocks until the test ends; if the retry popped another pooled
	// conn instead of dialing fresh, it would exhaust the caller budget.
	var staleServers []net.Conn
	defer func() {
		for _, s := range staleServers {
			_ = s.Close()
		}
	}()
	for i := 0; i < 3; i++ {
		client, server := net.Pipe()
		staleServers = append(staleServers, server)
		defer client.Close()
		dot.connections.PushBack(&dotConn{conn: client, lastUsed: time.Now()})
		go func(s net.Conn) {
			_ = readLengthPrefixedQuery(s)
			buf := make([]byte, 1)
			_, _ = s.Read(buf)
		}(server)
	}

	freshClient, freshServer := net.Pipe()
	defer freshClient.Close()
	defer freshServer.Close()
	replyDone := make(chan error, 1)
	go func() { replyDone <- serveDoTReply(freshServer, packedResp) }()

	dials := 0
	dot.dialFunc = func(context.Context) (net.Conn, error) {
		dials++
		return freshClient, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	msg, err := dot.ExchangeContext(ctx, req)
	if err != nil {
		t.Fatalf("ExchangeContext: %v", err)
	}
	if msg == nil || len(msg.Answer) != 1 {
		t.Fatal("missing answer after fresh dial")
	}
	if dials != 1 {
		t.Fatalf("fresh dials = %d, want 1", dials)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("stale pooled connections consumed %v before fresh dial", elapsed)
	}
	if err := <-replyDone; err != nil {
		t.Fatalf("serve fresh conn: %v", err)
	}
}
