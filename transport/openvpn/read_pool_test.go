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

// TestReadIPPacketDetachesPooledBufferPerKey verifies that the data channel that
// decrypts a packet decides whether the plaintext has to leave the pooled buffer,
// and not the newest data channel.
func TestReadIPPacketDetachesPooledBufferPerKey(t *testing.T) {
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
	newPair := func(cipher string, keyID uint8) (sender, receiver *DataChannel) {
		t.Helper()
		sender, err := NewDataChannel(senderKeys, cipher, AuthSHA256, 7, keyID)
		if err != nil {
			t.Fatal(err)
		}
		receiver, err = NewDataChannel(receiverKeys, cipher, AuthSHA256, 7, keyID)
		if err != nil {
			t.Fatal(err)
		}
		return sender, receiver
	}

	for _, test := range []struct{ name, retiring, current string }{
		{"retiring CBC", CipherAES128CBC, CipherAES128GCM},
		{"retiring GCM", CipherAES128GCM, CipherAES128CBC},
	} {
		t.Run(test.name, func(t *testing.T) {
			oldSender, oldReceiver := newPair(test.retiring, 1)
			newSender, newReceiver := newPair(test.current, 2)
			client := &Client{
				config:         &ClientConfig{},
				mux:            NewPacketMux(nil),
				data:           newReceiver,
				retiring:       oldReceiver,
				retiringExpiry: time.Now().Add(time.Hour),
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for _, sender := range []*DataChannel{oldSender, newSender} {
				encrypted, err := sender.Encrypt(v1TestIPPacket)
				if err != nil {
					t.Fatal(err)
				}
				buf := pool.Get(len(encrypted))
				copy(buf, encrypted)
				client.mux.data <- muxPacket{data: buf, pooled: true}
				plain, err := client.ReadIPPacket(ctx)
				if err != nil {
					t.Fatalf("key %d: ReadIPPacket: %v", sender.keyID, err)
				}
				if !bytes.Equal(plain, v1TestIPPacket) {
					t.Fatalf("key %d: plaintext = %x, want %x", sender.keyID, plain, v1TestIPPacket)
				}
				for i := range buf {
					if &buf[i] == &plain[0] {
						t.Fatalf("key %d: plaintext still aliases the pooled buffer", sender.keyID)
					}
				}
			}
		})
	}
}
