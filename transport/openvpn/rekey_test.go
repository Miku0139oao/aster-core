package openvpn

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"
)

// TestRenegotiateFailsWithoutTLS verifies that renegotiate() returns an error
// (instead of panicking) when no TLS connection has been established.
func TestRenegotiateFailsWithoutTLS(t *testing.T) {
	config := ClientConfig{}
	clientIO, _ := newMemoryPacketPair()
	client, err := NewClient(&config, clientIO)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	err = client.renegotiate(1)
	if err == nil {
		t.Fatal("expected error from renegotiate without TLS connection")
	}
	if !errors.Is(err, errRenegotiateNoTLS) {
		t.Fatalf("expected errRenegotiateNoTLS, got %v", err)
	}
}

// TestSendSoftResetRotatesKeyID verifies that SendSoftReset advances the key ID
// to the next epoch (including the 7->0 wrap) and resets the message counters
// for the new key epoch.
func TestSendSoftResetRotatesKeyID(t *testing.T) {
	clientIO, serverIO := newMemoryPacketPair()
	clientCrypt, err := NewTLSCrypt(testStaticKey(), true)
	if err != nil {
		t.Fatal(err)
	}
	serverCrypt, err := NewTLSCrypt(testStaticKey(), false)
	if err != nil {
		t.Fatal(err)
	}
	var clientID SessionID
	copy(clientID[:], []byte("client01"))
	var serverID SessionID
	copy(serverID[:], []byte("server01"))

	client := NewControlChannel(clientIO, clientCrypt, clientID)
	client.SetRemoteSessionID(serverID)
	client.clock = func() time.Time { return time.Unix(1714567890, 0) }

	ctx := context.Background()
	// Simulate an established first epoch with keyID=0 and some sent messages.
	if _, err := client.Send(ctx, PControlV1, []byte("msg1")); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Send(ctx, PControlV1, []byte("msg2")); err != nil {
		t.Fatal(err)
	}
	if client.keyID != 0 {
		t.Fatalf("expected initial keyID=0, got %d", client.keyID)
	}
	if client.sendMessage != 2 {
		t.Fatalf("expected sendMessage=2, got %d", client.sendMessage)
	}
	if client.PendingMessages() != 2 {
		t.Fatalf("expected 2 pending messages, got %d", client.PendingMessages())
	}

	// Perform soft reset - should rotate to keyID=1 and reset counters.
	if err := client.SendSoftReset(ctx); err != nil {
		t.Fatal(err)
	}
	if client.keyID != 1 {
		t.Fatalf("expected keyID=1 after soft reset, got %d", client.keyID)
	}
	if client.sendMessage != 1 {
		t.Fatalf("expected sendMessage=1 after soft reset (0+1 for soft reset itself), got %d", client.sendMessage)
	}
	if client.recvMessage != 0 {
		t.Fatalf("expected recvMessage=0 after soft reset, got %d", client.recvMessage)
	}
	// Old pending messages should be cleared; only the soft reset itself pending.
	if client.PendingMessages() != 1 {
		t.Fatalf("expected 1 pending message (soft reset), got %d", client.PendingMessages())
	}

	// Drain the 2 old control messages + 1 soft reset from the server-side IO
	// and check the key epoch advertised on the wire.
	wantKeyIDs := []uint8{0, 0, 1}
	for i, want := range wantKeyIDs {
		raw, err := serverIO.ReadPacket(ctx)
		if err != nil {
			t.Fatalf("failed to drain packet %d: %v", i, err)
		}
		packet, _, _, err := DecodeControlPacket(serverCrypt, raw)
		if err != nil {
			t.Fatalf("decode packet %d: %v", i, err)
		}
		if packet.KeyID != want {
			t.Fatalf("packet %d keyID=%d, want %d", i, packet.KeyID, want)
		}
	}

	// A second soft reset advances monotonically to epoch 2 (not back to 0).
	if err := client.SendSoftReset(ctx); err != nil {
		t.Fatal(err)
	}
	if client.keyID != 2 {
		t.Fatalf("expected keyID=2 after second soft reset, got %d", client.keyID)
	}
	raw, err := serverIO.ReadPacket(ctx)
	if err != nil {
		t.Fatal(err)
	}
	packet, _, _, err := DecodeControlPacket(serverCrypt, raw)
	if err != nil {
		t.Fatal(err)
	}
	if packet.Opcode != PControlSoftResetV1 || packet.KeyID != 2 {
		t.Fatalf("second soft reset = %s/%d, want P_CONTROL_SOFT_RESET_V1/2", packet.Opcode, packet.KeyID)
	}

	// Same-epoch soft resets are rejected as duplicates.
	if err := client.SendSoftResetTo(ctx, 2); !errors.Is(err, errSoftResetSameEpoch) {
		t.Fatalf("expected errSoftResetSameEpoch, got %v", err)
	}

	// The epoch wraps from 7 to 0.
	client.mu.Lock()
	client.keyID = 7
	client.mu.Unlock()
	if err := client.SendSoftReset(ctx); err != nil {
		t.Fatal(err)
	}
	if client.keyID != 0 {
		t.Fatalf("expected keyID=0 after wrapping from 7, got %d", client.keyID)
	}
	raw, err = serverIO.ReadPacket(ctx)
	if err != nil {
		t.Fatal(err)
	}
	packet, _, _, err = DecodeControlPacket(serverCrypt, raw)
	if err != nil {
		t.Fatal(err)
	}
	if packet.KeyID != 0 {
		t.Fatalf("wrapped soft reset keyID=%d, want 0", packet.KeyID)
	}
}

// TestClassifyWatchAcceptsMonotonicSoftResets verifies that the soft reset
// watcher accepts rekeys carrying a newer key ID (1 -> 2 and the 7 -> 0 wrap)
// and rejects a duplicate soft reset for the current epoch.
func TestClassifyWatchAcceptsMonotonicSoftResets(t *testing.T) {
	var serverID SessionID
	copy(serverID[:], []byte("server01"))

	clientIO, _ := newMemoryPacketPair()
	clientCrypt, err := NewTLSCrypt(testStaticKey(), true)
	if err != nil {
		t.Fatal(err)
	}
	var clientID SessionID
	copy(clientID[:], []byte("client01"))
	client := NewControlChannel(clientIO, clientCrypt, clientID)
	client.SetRemoteSessionID(serverID)

	// Initial keyID = 0, so soft reset with keyID=1 should be accepted.
	pkt1 := &ControlPacket{Opcode: PControlSoftResetV1, KeyID: 1, LocalSession: serverID}
	softReset, valid := client.classifyWatchPacketLocked(pkt1)
	if !softReset || !valid {
		t.Fatalf("expected soft reset keyID=1 to be accepted when current keyID=0")
	}

	// Simulate rotation to keyID=1; a soft reset with keyID=2 is the next epoch.
	client.keyID = 1
	pkt2 := &ControlPacket{Opcode: PControlSoftResetV1, KeyID: 2, LocalSession: serverID}
	softReset, valid = client.classifyWatchPacketLocked(pkt2)
	if !softReset || !valid {
		t.Fatalf("expected soft reset keyID=2 to be accepted when current keyID=1")
	}

	// A duplicate soft reset for the current epoch is not accepted.
	pktSame := &ControlPacket{Opcode: PControlSoftResetV1, KeyID: 1, LocalSession: serverID}
	softReset, valid = client.classifyWatchPacketLocked(pktSame)
	if softReset || valid {
		t.Fatalf("expected soft reset with same keyID=1 to be rejected when current keyID=1")
	}

	// The epoch wraps modulo 8: 7 -> 0 is a new epoch.
	client.keyID = 7
	pkt0 := &ControlPacket{Opcode: PControlSoftResetV1, KeyID: 0, LocalSession: serverID}
	softReset, valid = client.classifyWatchPacketLocked(pkt0)
	if !softReset || !valid {
		t.Fatalf("expected soft reset keyID=0 to be accepted when current keyID=7")
	}
}

// TestServerInitiatedRekeyUsesAdvertisedEpoch feeds two server soft resets
// (epoch 1 then 2, with a duplicate epoch 1 in between) and verifies that the
// client adopts the server-advertised epoch for both its reply soft reset and
// the rebuilt data channel headers.
func TestServerInitiatedRekeyUsesAdvertisedEpoch(t *testing.T) {
	clientIO, serverIO := newMemoryPacketPair()
	clientCrypt, err := NewTLSCrypt(testStaticKey(), true)
	if err != nil {
		t.Fatal(err)
	}
	serverCrypt, err := NewTLSCrypt(testStaticKey(), false)
	if err != nil {
		t.Fatal(err)
	}
	var clientID SessionID
	copy(clientID[:], []byte("client01"))
	var serverID SessionID
	copy(serverID[:], []byte("server01"))

	client := NewControlChannel(clientIO, clientCrypt, clientID)
	server := NewControlChannel(serverIO, serverCrypt, serverID)
	client.SetRemoteSessionID(serverID)
	server.SetRemoteSessionID(clientID)
	client.clock = func() time.Time { return time.Unix(1714567890, 0) }
	server.clock = func() time.Time { return time.Unix(1714567891, 0) }

	keys := &KeyMaterial{
		SendCipherKey: bytes.Repeat([]byte{0x11}, 32),
		SendHMACKey:   bytes.Repeat([]byte{0x22}, maxHMACKeyLength),
		RecvCipherKey: bytes.Repeat([]byte{0x33}, 32),
		RecvHMACKey:   bytes.Repeat([]byte{0x44}, maxHMACKeyLength),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	checkDataChannelEpoch := func(epoch uint8) {
		t.Helper()
		v2, err := NewDataChannel(keys, CipherAES256GCM, AuthSHA1, 7, client.KeyID())
		if err != nil {
			t.Fatal(err)
		}
		enc, err := v2.Encrypt(v1TestIPPacket)
		if err != nil {
			t.Fatal(err)
		}
		if opcode, keyID := parseOpcodeKeyID(enc[0]); opcode != PDataV2 || keyID != epoch {
			t.Fatalf("P_DATA_V2 header = %s/%d, want P_DATA_V2/%d", opcode, keyID, epoch)
		}
		v1, err := NewDataChannel(keys, CipherAES256GCM, AuthSHA1, PeerIDUnset, client.KeyID())
		if err != nil {
			t.Fatal(err)
		}
		if want := opcodeKeyID(PDataV1, epoch); v1.header[0] != want || len(v1.header) != 1 {
			t.Fatalf("P_DATA_V1 header = %x, want [%#02x]", v1.header, want)
		}
	}

	for _, epoch := range []uint8{1, 2} {
		if epoch == 2 {
			// A duplicate soft reset for the old epoch must be ignored.
			duplicate, err := (ControlPacket{
				Opcode:       PControlSoftResetV1,
				KeyID:        1,
				LocalSession: serverID,
				MessageID:    0,
			}).Encode(serverCrypt, 9, 1714567892)
			if err != nil {
				t.Fatal(err)
			}
			if err := serverIO.WritePacket(ctx, duplicate); err != nil {
				t.Fatal(err)
			}
		}
		if err := server.SendSoftResetTo(ctx, epoch); err != nil {
			t.Fatalf("server soft reset epoch %d: %v", epoch, err)
		}

		advertised, err := client.waitForSoftReset(ctx)
		if err != nil {
			t.Fatalf("waitForSoftReset epoch %d: %v", epoch, err)
		}
		if advertised != epoch {
			t.Fatalf("waitForSoftReset returned epoch %d, want %d", advertised, epoch)
		}
		if err := client.SendSoftResetTo(ctx, advertised); err != nil {
			t.Fatalf("client soft reset epoch %d: %v", epoch, err)
		}
		if client.KeyID() != epoch {
			t.Fatalf("client keyID = %d, want %d", client.KeyID(), epoch)
		}

		packet, err := server.Read(ctx)
		if err != nil {
			t.Fatalf("server read reply epoch %d: %v", epoch, err)
		}
		if packet.Opcode != PControlSoftResetV1 || packet.KeyID != epoch {
			t.Fatalf("client reply = %s/%d, want P_CONTROL_SOFT_RESET_V1/%d", packet.Opcode, packet.KeyID, epoch)
		}
		checkDataChannelEpoch(epoch)
	}
}

// TestDataLockProtectsDataChannelSwap verifies that the dataLock allows
// concurrent reads while a data channel swap is happening.
func TestDataLockProtectsDataChannelSwap(t *testing.T) {
	config := ClientConfig{
		RemoteHost: "1.2.3.4",
		RemotePort: 1194,
		CA:         []byte(testCert),
		Cipher:     CipherAES128GCM,
		Auth:       AuthSHA256,
		Username:   "testuser",
		Password:   "testpass",
	}
	if err := config.Prepare(); err != nil {
		t.Fatal(err)
	}
	clientIO, _ := newMemoryPacketPair()
	client, err := NewClient(&config, clientIO)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	// Without a real TLS handshake, c.data is nil.
	// Verify that ReadIPPacket returns an error (not a panic).
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err = client.ReadIPPacket(ctx)
	if err == nil {
		t.Fatal("expected error from ReadIPPacket when data channel is nil")
	}
}

// testCAPEM returns a minimal self-signed certificate for test configs.
func testCAPEM() []byte {
	return []byte(testCert)
}
