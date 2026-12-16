package openvpn

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/common/pool"
)

func TestReadIPPacketZeroLengthCBCPlaintextDoesNotAliasPool(t *testing.T) {
	senderKeys := &KeyMaterial{
		SendCipherKey: bytes.Repeat([]byte{0x11}, 16),
		SendHMACKey:   bytes.Repeat([]byte{0x22}, 64),
		RecvCipherKey: bytes.Repeat([]byte{0x33}, 16),
		RecvHMACKey:   bytes.Repeat([]byte{0x44}, 64),
	}
	receiverKeys := &KeyMaterial{
		SendCipherKey: senderKeys.RecvCipherKey,
		SendHMACKey:   senderKeys.RecvHMACKey,
		RecvCipherKey: senderKeys.SendCipherKey,
		RecvHMACKey:   senderKeys.SendHMACKey,
	}
	sender, err := NewDataChannel(senderKeys, CipherAES128CBC, AuthSHA1, 7, 0)
	if err != nil {
		t.Fatal(err)
	}
	receiver, err := NewDataChannel(receiverKeys, CipherAES128CBC, AuthSHA1, 7, 0)
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := sender.Encrypt(nil)
	if err != nil {
		t.Fatal(err)
	}

	buf := pool.Get(len(encrypted))
	copy(buf, encrypted)
	mux := NewPacketMux(nil)
	mux.data <- muxPacket{data: buf, pooled: true}
	client := &Client{
		config: &ClientConfig{},
		mux:    mux,
		data:   receiver,
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	plain, err := client.ReadIPPacket(ctx)
	if err != nil {
		t.Fatalf("ReadIPPacket: %v", err)
	}
	if len(plain) != 0 {
		t.Fatalf("plaintext length = %d, want 0", len(plain))
	}
	if cap(plain) != 0 {
		t.Fatalf("zero-length plaintext still aliases pooled buffer (cap=%d)", cap(plain))
	}
}
