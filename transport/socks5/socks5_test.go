package socks5

import (
	"io"
	"net"
	"testing"
)

func TestClientHandshakeReplyCode(t *testing.T) {
	for _, tc := range []struct {
		name string
		rep  byte
	}{
		{"success", 0},
		{"connection refused", byte(ErrConnectionRefused)},
		{"command not supported", byte(ErrCommandNotSupported)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			defer server.Close()

			done := make(chan struct{})
			go func() {
				defer close(done)
				// greeting: VER NMETHODS METHOD
				if _, err := io.ReadFull(server, make([]byte, 3)); err != nil {
					return
				}
				if _, err := server.Write([]byte{5, 0}); err != nil {
					return
				}
				// request: VER CMD RSV ATYP IPv4 PORT
				if _, err := io.ReadFull(server, make([]byte, 1+1+1+1+4+2)); err != nil {
					return
				}
				reply := []byte{5, tc.rep, 0, AtypIPv4, 0, 0, 0, 0, 0, 0}
				if tc.rep != 0 {
					// Client stops reading after REP; do not block the reply.
					go server.Write(reply)
					return
				}
				_, _ = server.Write(reply)
			}()

			addr, err := ClientHandshake(client, ParseAddr("1.2.3.4:80"), CmdConnect, nil)
			if tc.rep != 0 {
				if err == nil {
					t.Fatal("expected error for non-zero REP")
				}
				if e, ok := err.(Error); !ok || e != Error(tc.rep) {
					t.Fatalf("err = %v, want SOCKS error %d", err, tc.rep)
				}
				if addr != nil {
					t.Fatalf("addr = %v, want nil", addr)
				}
			} else {
				if err != nil {
					t.Fatalf("ClientHandshake: %v", err)
				}
				if got := addr.String(); got != "0.0.0.0:0" {
					t.Fatalf("addr = %q, want 0.0.0.0:0", got)
				}
			}
			<-done
		})
	}
}
