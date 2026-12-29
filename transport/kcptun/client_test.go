package kcptun

import (
	"context"
	"errors"
	"net"
	"testing"
)

func TestClientCloseRejectsFutureStreamsAndIsIdempotent(t *testing.T) {
	client := NewClient(Config{})
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}

	dialed := false
	_, err := client.OpenStream(context.Background(), func(context.Context) (net.PacketConn, net.Addr, error) {
		dialed = true
		return nil, nil, errors.New("must not dial")
	})
	if !errors.Is(err, net.ErrClosed) {
		t.Fatalf("OpenStream error = %v, want net.ErrClosed", err)
	}
	if dialed {
		t.Fatal("closed kcptun client attempted to create a session")
	}
}

func TestClientNormalizesConnCount(t *testing.T) {
	goErr := errors.New("test dial")

	client := NewClient(Config{Conn: 65536})
	if client.config.Conn != maxConn {
		t.Fatalf("Conn = %d, want %d", client.config.Conn, maxConn)
	}
	_, err := client.OpenStream(context.Background(), func(context.Context) (net.PacketConn, net.Addr, error) {
		return nil, nil, goErr
	})
	if !errors.Is(err, goErr) {
		t.Fatalf("OpenStream error = %v, want %v", err, goErr)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}

	negative := NewClient(Config{Conn: -1})
	if negative.config.Conn != 1 {
		t.Fatalf("Conn = %d, want 1", negative.config.Conn)
	}
	if err := negative.Close(); err != nil {
		t.Fatal(err)
	}
}
