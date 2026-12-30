package openvpn

import (
	"bytes"
	"context"
	"testing"
	"time"

	lzo "github.com/rasky/go-lzo"
	"golang.org/x/sync/semaphore"
)

func newDataChannelTestPair(t *testing.T) (*DataChannel, *DataChannel) {
	t.Helper()
	clientKeys := &KeyMaterial{
		SendCipherKey: bytes.Repeat([]byte{0x11}, 16),
		SendHMACKey:   bytes.Repeat([]byte{0x22}, maxHMACKeyLength),
		RecvCipherKey: bytes.Repeat([]byte{0x33}, 16),
		RecvHMACKey:   bytes.Repeat([]byte{0x44}, maxHMACKeyLength),
	}
	serverKeys := &KeyMaterial{
		SendCipherKey: clientKeys.RecvCipherKey,
		SendHMACKey:   clientKeys.RecvHMACKey,
		RecvCipherKey: clientKeys.SendCipherKey,
		RecvHMACKey:   clientKeys.SendHMACKey,
	}
	sender, err := NewDataChannel(clientKeys, CipherAES128GCM, AuthSHA256, 7, 0)
	if err != nil {
		t.Fatal(err)
	}
	receiver, err := NewDataChannel(serverKeys, CipherAES128GCM, AuthSHA256, 7, 0)
	if err != nil {
		t.Fatal(err)
	}
	return sender, receiver
}

func TestReadIPPacketCompLzoPingAndMalformedFrames(t *testing.T) {
	sender, receiver := newDataChannelTestPair(t)

	lzoPing := append([]byte{lzoCompressNone}, openVPNPingPacket...)
	compressedPing := append([]byte{lzoCompressLZO}, lzo.Compress1X(openVPNPingPacket)...)
	// A raw IP packet is not a valid comp-lzo frame (0x45 is an unknown
	// compression header) and must be dropped without killing the tunnel.
	malformed := []byte{0x45, 0x00, 0x00, 0x14, 0x01, 0x02, 0x03, 0x04}
	ipPacket := []byte{0x45, 0, 0, 20, 1, 2, 3, 4, 64, 6, 0, 0, 10, 8, 0, 2, 1, 1, 1, 1}
	validFramed := append([]byte{lzoCompressLZO}, lzo.Compress1X(ipPacket)...)

	mux := NewPacketMux(nil)
	for _, plain := range [][]byte{lzoPing, compressedPing, malformed, validFramed} {
		encrypted, err := sender.Encrypt(plain)
		if err != nil {
			t.Fatal(err)
		}
		mux.data <- muxPacket{data: encrypted}
	}
	client := &Client{
		config: &ClientConfig{CompLZO: CompLzoYes},
		mux:    mux,
		data:   receiver,
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := client.ReadIPPacket(ctx)
	if err != nil {
		t.Fatalf("ReadIPPacket: %v", err)
	}
	if !bytes.Equal(got, ipPacket) {
		t.Fatalf("ReadIPPacket returned %x, want %x", got, ipPacket)
	}
}

func TestWritePingUsesCompLzoFraming(t *testing.T) {
	sender, receiver := newDataChannelTestPair(t)
	clientIO, serverIO := newMemoryPacketPair()
	client := &Client{
		config:   &ClientConfig{CompLZO: CompLzoYes},
		mux:      NewPacketMux(memoryTransport{clientIO}),
		data:     sender,
		writeSem: semaphore.NewWeighted(1),
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := client.WritePing(ctx); err != nil {
		t.Fatalf("WritePing: %v", err)
	}
	raw, err := serverIO.ReadPacket(ctx)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := receiver.Decrypt(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(plain) != 1+len(openVPNPingPacket) || plain[0] != lzoCompressNone || !bytes.Equal(plain[1:], openVPNPingPacket) {
		t.Fatalf("ping payload = %x, want [%#02x]%x", plain, lzoCompressNone, openVPNPingPacket)
	}
}
