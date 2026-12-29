package openvpn

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/common/pool"

	"github.com/rasky/go-lzo"
)

// TestCorruptPacketKeepsTunnelOpen checks that a packet that cannot be decrypted
// or decompressed is dropped, and that the packets after it still arrive.
func TestCorruptPacketKeepsTunnelOpen(t *testing.T) {
	ipPacket := append(bytes.Clone(v1TestIPPacket), bytes.Repeat([]byte("payload "), 100)...)
	stream := lzo.Compress1X(ipPacket)

	for _, cipher := range []string{CipherAES128CBC, CipherAES128GCM} {
		t.Run(cipher, func(t *testing.T) {
			clientKeys, serverKeys := v1TestKeys()
			sender, err := NewDataChannel(serverKeys, cipher, AuthSHA256, 7, 0)
			if err != nil {
				t.Fatal(err)
			}
			receiver, err := NewDataChannel(clientKeys, cipher, AuthSHA256, 7, 0)
			if err != nil {
				t.Fatal(err)
			}
			client := &Client{
				config: &ClientConfig{CompLZO: CompLzoYes},
				mux:    NewPacketMux(nil),
				data:   receiver,
			}
			encrypt := func(payload []byte) []byte {
				t.Helper()
				encrypted, err := sender.Encrypt(payload)
				if err != nil {
					t.Fatal(err)
				}
				return encrypted
			}
			deliver := func(encrypted []byte) {
				buf := pool.Get(len(encrypted))
				copy(buf, encrypted)
				client.mux.data <- muxPacket{data: buf, pooled: true}
			}

			damaged := encrypt(lzoPacket(lzoCompressLZO, stream))
			damaged[len(damaged)-1] ^= 0xFF
			for _, bad := range [][]byte{
				damaged,
				encrypt(lzoPacket(0x01, ipPacket)),
				encrypt(lzoPacket(lzoCompressLZO, stream[:len(stream)-3])),
				encrypt(lzoPacket(lzoCompressLZO, lzoRepeatStream(maxLZOOutput+1))),
			} {
				deliver(bad)
			}
			deliver(encrypt(lzoPacket(lzoCompressLZO, stream)))
			deliver(encrypt(lzoPacket(lzoCompressNone, ipPacket)))

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var received [][]byte
			for i := range 2 {
				plain, err := client.ReadIPPacket(ctx)
				if err != nil {
					t.Fatalf("packet %d: %v", i, err)
				}
				received = append(received, plain)
			}

			// A buffer that was released twice would be handed out twice, and one
			// that is still in use would be overwritten here.
			seen := make(map[*byte]bool)
			for _, size := range []int{256, 512, 1024, 2048} {
				for range 16 {
					buf := pool.Get(size)
					if seen[&buf[0]] {
						t.Fatal("a pooled buffer was released twice")
					}
					seen[&buf[0]] = true
					for i := range buf {
						buf[i] = 0xEE
					}
				}
			}
			for i, plain := range received {
				if !bytes.Equal(plain, ipPacket) {
					t.Fatalf("packet %d differs from what was sent", i)
				}
			}
		})
	}
}

// TestCompressedPingIsNotAnIPPacket checks that a keepalive framed with the
// comp-lzo header is dropped instead of being returned as an IP packet.
func TestCompressedPingIsNotAnIPPacket(t *testing.T) {
	for _, cipher := range []string{CipherAES128CBC, CipherAES128GCM} {
		t.Run(cipher, func(t *testing.T) {
			clientKeys, serverKeys := v1TestKeys()
			sender, err := NewDataChannel(serverKeys, cipher, AuthSHA256, 7, 0)
			if err != nil {
				t.Fatal(err)
			}
			receiver, err := NewDataChannel(clientKeys, cipher, AuthSHA256, 7, 0)
			if err != nil {
				t.Fatal(err)
			}
			client := &Client{
				config: &ClientConfig{CompLZO: CompLzoYes},
				mux:    NewPacketMux(nil),
				data:   receiver,
			}
			for _, payload := range [][]byte{openVPNPingPacket, v1TestIPPacket} {
				encrypted, err := sender.Encrypt(lzoPacket(lzoCompressNone, payload))
				if err != nil {
					t.Fatal(err)
				}
				buf := pool.Get(len(encrypted))
				copy(buf, encrypted)
				client.mux.data <- muxPacket{data: buf, pooled: true}
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			plain, err := client.ReadIPPacket(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(plain, v1TestIPPacket) {
				t.Fatalf("got packet %x, want %x", plain, v1TestIPPacket)
			}
		})
	}
}

// TestWritePingFraming checks what the peer decrypts from a keepalive: it has
// the comp-lzo header exactly when compression is on.
func TestWritePingFraming(t *testing.T) {
	for _, test := range []struct {
		name    string
		compLZO string
		want    []byte
	}{
		{"comp-lzo", CompLzoYes, append([]byte{0xFA}, openVPNPingPacket...)},
		{"no compression", "", openVPNPingPacket},
	} {
		for _, cipher := range []string{CipherAES128CBC, CipherAES128GCM} {
			t.Run(test.name+"/"+cipher, func(t *testing.T) {
				clientKeys, serverKeys := v1TestKeys()
				sender, err := NewDataChannel(clientKeys, cipher, AuthSHA256, 7, 0)
				if err != nil {
					t.Fatal(err)
				}
				peer, err := NewDataChannel(serverKeys, cipher, AuthSHA256, 7, 0)
				if err != nil {
					t.Fatal(err)
				}
				clientIO, serverIO := newMemoryPacketPair()
				client, err := newTestClient(&ClientConfig{CompLZO: test.compLZO}, clientIO)
				if err != nil {
					t.Fatal(err)
				}
				defer client.Close()
				client.installDataChannel(sender, time.Now())

				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := client.WritePing(ctx); err != nil {
					t.Fatal(err)
				}
				packet, err := serverIO.ReadPacket(ctx)
				if err != nil {
					t.Fatal(err)
				}
				plain, err := peer.Decrypt(packet)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(plain, test.want) {
					t.Fatalf("peer decrypted %x, want %x", plain, test.want)
				}
			})
		}
	}
}

func TestReadIPPacketReportsMissingDataChannel(t *testing.T) {
	client := &Client{
		config: &ClientConfig{CompLZO: CompLzoYes},
		mux:    NewPacketMux(nil),
	}
	client.mux.data <- muxPacket{data: pool.Get(64), pooled: true}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := client.ReadIPPacket(ctx); !errors.Is(err, errDataChannelNotReady) {
		t.Fatalf("err = %v, want errDataChannelNotReady", err)
	}
}
