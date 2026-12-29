package obfs

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"testing"
)

func TestHTTPObfsServerRejectsOversizedBody(t *testing.T) {
	t.Run("content-length", func(t *testing.T) {
		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()

		go func() {
			_, _ = io.WriteString(client, "GET / HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nContent-Length: 1000000000\r\n\r\n")
		}()

		conn := NewHTTPObfsServer(server)
		if _, err := conn.Read(make([]byte, 16)); err == nil {
			t.Fatal("expected error for oversized Content-Length")
		}
	})

	t.Run("chunked", func(t *testing.T) {
		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()

		chunk := bytes.Repeat([]byte{'a'}, maxHTTPObfsHeader+16)
		go func() {
			_, _ = fmt.Fprintf(client, "GET / HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n", len(chunk))
			_, _ = client.Write(chunk)
			_, _ = io.WriteString(client, "\r\n0\r\n\r\n")
		}()

		conn := NewHTTPObfsServer(server)
		if _, err := conn.Read(make([]byte, 16)); err == nil {
			t.Fatal("expected error for oversized chunked body")
		}
	})
}

func TestHTTPObfsReadSplitResponseHeader(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	payload := []byte("payload")
	go func() {
		_, _ = io.WriteString(server, "HTTP/1.1 101 Switching Protocols\r\n")
		_, _ = io.WriteString(server, "Upgrade: websocket\r\nConnection: Upgrade\r\n\r\n"+string(payload))
	}()

	conn := NewHTTPObfs(client, "example.com", "80")
	var got []byte
	buf := make([]byte, 4)
	for len(got) < len(payload) {
		n, err := conn.Read(buf)
		if err != nil {
			t.Fatalf("Read after split header: %v", err)
		}
		got = append(got, buf[:n]...)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload = %q, want %q", got, payload)
	}
}

func TestHTTPObfsReadTruncatedHeader(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	go func() {
		_, _ = io.WriteString(server, "HTTP/1.1 101 Switching Protocols\r\n")
		_ = server.Close()
	}()

	conn := NewHTTPObfs(client, "example.com", "80")
	if _, err := conn.Read(make([]byte, 16)); err != io.ErrUnexpectedEOF {
		t.Fatalf("err = %v, want %v", err, io.ErrUnexpectedEOF)
	}
}

func TestTLSObfsReadPropagatesLengthError(t *testing.T) {
	for _, tc := range []struct {
		name string
		conn func(net.Conn) io.Reader
	}{
		{"client", func(c net.Conn) io.Reader { return &TLSObfs{Conn: c} }},
		{"server", func(c net.Conn) io.Reader {
			return &TLSObfsServer{Conn: c, sessionTicketDone: true}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			defer server.Close()

			go func() {
				_, _ = server.Write([]byte{0x17, 0x03, 0x03})
				_ = server.Close()
			}()

			if _, err := tc.conn(client).Read(make([]byte, 16)); err != io.ErrUnexpectedEOF {
				t.Fatalf("err = %v, want %v", err, io.ErrUnexpectedEOF)
			}
		})
	}
}
