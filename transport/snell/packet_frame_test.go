package snell

import (
	"bytes"
	"fmt"
	"net"
	"net/netip"
	"testing"
	"time"
)

// TestV6PacketConnReadsLargeFrames verifies that a Snell v6 UDP association
// reads one whole record per datagram even when the frame exceeds both the
// legacy 16 KiB packet buffer and the 8 KiB low-memory buffer. Before the
// complete-record reader was added, a 16378-byte IPv4 payload (16385-byte
// frame) was split by the fixed Read buffer and desynchronized the record
// stream so the next ReadFrom failed.
func TestV6PacketConnReadsLargeFrames(t *testing.T) {
	psk := []byte(v6TestPSK)
	for name, mode := range v6TestModes {
		t.Run(name, func(t *testing.T) {
			for _, af := range []struct {
				name      string
				headerLen int
				addr      *net.UDPAddr
			}{
				{"ipv4", 1 + net.IPv4len + 2, &net.UDPAddr{IP: net.IPv4(1, 2, 3, 4), Port: 53}},
				{"ipv6", 1 + net.IPv6len + 2, &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 5353}},
			} {
				t.Run(af.name, func(t *testing.T) {
					for _, readBufSize := range []int{16384, 8192} {
						t.Run(fmt.Sprintf("buf_%d", readBufSize), func(t *testing.T) {
							runV6PacketConnLargeFrame(t, psk, mode, af.addr, af.headerLen, readBufSize)
						})
					}
				})
			}
		})
	}
}

func runV6PacketConnLargeFrame(t *testing.T, psk []byte, mode V6Mode, addr *net.UDPAddr, headerLen, readBufSize int) {
	t.Helper()
	clientPipe, serverPipe := net.Pipe()
	defer clientPipe.Close()
	defer serverPipe.Close()
	deadline := time.Now().Add(10 * time.Second)
	_ = clientPipe.SetDeadline(deadline)
	_ = serverPipe.SetDeadline(deadline)

	// A 16385-byte wire frame: 16378-byte payload for IPv4, 16366 for IPv6.
	payload := make([]byte, 16385-headerLen)
	for i := range payload {
		payload[i] = byte(0x40 + i%17)
	}
	tail := []byte("tail")

	server := ServerStreamConnV6(serverPipe, psk, mode)
	serverDone := make(chan error, 1)
	go func() {
		if _, err := server.Write([]byte{CommandTunnel}); err != nil {
			serverDone <- err
			return
		}
		if _, err := WritePacketResponse(server, addr, payload); err != nil {
			serverDone <- err
			return
		}
		_, err := WritePacketResponse(server, addr, tail)
		serverDone <- err
	}()

	client := StreamConnV6(clientPipe, psk, mode)
	if err := client.ReadReply(); err != nil {
		t.Fatalf("ReadReply: %v", err)
	}
	pc := PacketConn(client)

	buf := make([]byte, readBufSize)
	n, gotAddr, err := pc.ReadFrom(buf)
	if err != nil {
		t.Fatalf("ReadFrom large frame: %v", err)
	}
	wantN := len(payload)
	if wantN > readBufSize {
		wantN = readBufSize
	}
	if n != wantN {
		t.Fatalf("ReadFrom large frame returned %d bytes, want %d (frame %d, buf %d)", n, wantN, headerLen+len(payload), readBufSize)
	}
	if !bytes.Equal(buf[:n], payload[:n]) {
		t.Fatal("large frame payload mismatch")
	}
	udpAddr, ok := gotAddr.(*net.UDPAddr)
	if !ok || !udpAddr.IP.Equal(addr.IP) || udpAddr.Port != addr.Port {
		t.Fatalf("large frame addr = %v, want %v", gotAddr, addr)
	}

	// The record stream must still be in sync for the following datagram.
	n, gotAddr, err = pc.ReadFrom(buf)
	if err != nil {
		t.Fatalf("ReadFrom tail: %v", err)
	}
	if string(buf[:n]) != string(tail) {
		t.Fatalf("tail payload = %q, want %q", buf[:n], tail)
	}
	udpAddr, ok = gotAddr.(*net.UDPAddr)
	if !ok || !udpAddr.IP.Equal(addr.IP) || udpAddr.Port != addr.Port {
		t.Fatalf("tail addr = %v, want %v", gotAddr, addr)
	}
	if err := <-serverDone; err != nil {
		t.Fatalf("server: %v", err)
	}
}

// TestV6ReadPacketFrameLargeRequest covers the server-side inverse gap: a v6
// peer may send a UDP request frame larger than the legacy 0x3fff packet
// buffer, and reading it as one record lets the server parse it as a single
// request instead of splitting it into two. This is the API the Snell v6
// listener's handleUDP uses for its request reads.
func TestV6ReadPacketFrameLargeRequest(t *testing.T) {
	psk := []byte(v6TestPSK)
	for name, mode := range v6TestModes {
		t.Run(name, func(t *testing.T) {
			clientPipe, serverPipe := net.Pipe()
			defer clientPipe.Close()
			defer serverPipe.Close()
			deadline := time.Now().Add(10 * time.Second)
			_ = clientPipe.SetDeadline(deadline)
			_ = serverPipe.SetDeadline(deadline)

			client := StreamConnV6(clientPipe, psk, mode)
			server := ServerStreamConnV6(serverPipe, psk, mode)

			requestPayload := make([]byte, 16380)
			for i := range requestPayload {
				requestPayload[i] = byte(i)
			}
			requestFrame := append([]byte{CommondUDPForward, 0, 0x04, 1, 2, 3, 4, 0, 53}, requestPayload...)
			smallFrame := append([]byte{CommondUDPForward, 0, 0x04, 5, 6, 7, 8, 0, 53}, []byte("small")...)

			type result struct {
				frame []byte
				err   error
			}
			results := make(chan result, 4)
			go func() {
				if _, err := server.Write([]byte{CommandTunnel}); err != nil {
					results <- result{err: err}
					results <- result{err: err}
					return
				}
				frame, err := server.ReadPacketFrame()
				results <- result{frame: frame, err: err}
				if err != nil {
					results <- result{err: err}
					return
				}
				frame, err = server.ReadPacketFrame()
				results <- result{frame: frame, err: err}
			}()

			if err := client.ReadReply(); err != nil {
				t.Fatalf("ReadReply: %v", err)
			}
			if _, err := client.WritePacketFrame(requestFrame); err != nil {
				t.Fatalf("write large request frame: %v", err)
			}
			if _, err := client.WritePacketFrame(smallFrame); err != nil {
				t.Fatalf("write small request frame: %v", err)
			}

			res := <-results
			if res.err != nil {
				t.Fatalf("ReadPacketFrame #1: %v", res.err)
			}
			if !bytes.Equal(res.frame, requestFrame) {
				t.Fatalf("large request frame mismatch: got %d bytes, want %d", len(res.frame), len(requestFrame))
			}
			req, err := ParseUDPRequest(res.frame)
			if err != nil {
				t.Fatalf("ParseUDPRequest large: %v", err)
			}
			if req.Ip != netip.MustParseAddr("1.2.3.4") || req.Port != 53 {
				t.Fatalf("large request dest = %v:%d, want 1.2.3.4:53", req.Ip, req.Port)
			}
			if !bytes.Equal(req.Payload, requestPayload) {
				t.Fatalf("large request payload mismatch: got %d bytes, want %d", len(req.Payload), len(requestPayload))
			}

			res = <-results
			if res.err != nil {
				t.Fatalf("ReadPacketFrame #2: %v", res.err)
			}
			if !bytes.Equal(res.frame, smallFrame) {
				t.Fatalf("small request frame mismatch: got %x, want %x", res.frame, smallFrame)
			}
			req, err = ParseUDPRequest(res.frame)
			if err != nil {
				t.Fatalf("ParseUDPRequest small: %v", err)
			}
			if string(req.Payload) != "small" {
				t.Fatalf("small request payload = %q, want %q", req.Payload, "small")
			}
		})
	}
}
