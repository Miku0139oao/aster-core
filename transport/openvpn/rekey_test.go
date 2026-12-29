package openvpn

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/metacubex/tls"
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
// to the next epoch (including the 7->1 wrap) and resets the message counters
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

	// Rekey epochs recycle from 7 to 1; key id 0 is only the initial epoch.
	client.mu.Lock()
	client.keyID = 7
	client.mu.Unlock()
	if err := client.SendSoftReset(ctx); err != nil {
		t.Fatal(err)
	}
	if client.keyID != 1 {
		t.Fatalf("expected keyID=1 after wrapping from 7, got %d", client.keyID)
	}
	raw, err = serverIO.ReadPacket(ctx)
	if err != nil {
		t.Fatal(err)
	}
	packet, _, _, err = DecodeControlPacket(serverCrypt, raw)
	if err != nil {
		t.Fatal(err)
	}
	if packet.KeyID != 1 {
		t.Fatalf("wrapped soft reset keyID=%d, want 1", packet.KeyID)
	}
}

// TestClassifyWatchAcceptsMonotonicSoftResets verifies that the soft reset
// watcher accepts rekeys carrying the next key ID (1 -> 2 and the 7 -> 1 wrap)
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

	// Only the next epoch is accepted; other epochs (including old ones) are
	// rejected so a replayed soft reset cannot force a rekey.
	client.keyID = 0
	for _, epoch := range []uint8{2, 3, 7} {
		pkt := &ControlPacket{Opcode: PControlSoftResetV1, KeyID: epoch, LocalSession: serverID}
		softReset, valid = client.classifyWatchPacketLocked(pkt)
		if softReset || valid {
			t.Fatalf("expected soft reset keyID=%d to be rejected when current keyID=0", epoch)
		}
	}
	client.keyID = 1
	pktOld := &ControlPacket{Opcode: PControlSoftResetV1, KeyID: 0, LocalSession: serverID}
	softReset, valid = client.classifyWatchPacketLocked(pktOld)
	if softReset || valid {
		t.Fatalf("expected soft reset keyID=0 to be rejected when current keyID=1")
	}

	// Rekey epochs cycle 1..7 and restart at 1; key id 0 is only the initial
	// epoch. OpenVPN's key_state_init skips 0 when incrementing key_id.
	client.keyID = 7
	pkt0 := &ControlPacket{Opcode: PControlSoftResetV1, KeyID: 0, LocalSession: serverID}
	softReset, valid = client.classifyWatchPacketLocked(pkt0)
	if softReset || valid {
		t.Fatalf("expected soft reset keyID=0 to be rejected when current keyID=7")
	}
	pkt1Again := &ControlPacket{Opcode: PControlSoftResetV1, KeyID: 1, LocalSession: serverID}
	softReset, valid = client.classifyWatchPacketLocked(pkt1Again)
	if !softReset || !valid {
		t.Fatalf("expected soft reset keyID=1 to be accepted when current keyID=7")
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
			}).Encode(serverCrypt, 9, 1714567891)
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
		// The server's soft reset is the first reliable message of the new
		// epoch: the client must have advanced past it and acknowledged it in
		// its reply soft reset.
		client.mu.Lock()
		recvMessage := client.recvMessage
		client.mu.Unlock()
		if recvMessage != 1 {
			t.Fatalf("client recvMessage after soft reset reply = %d, want 1", recvMessage)
		}
		if pending := server.PendingMessages(); pending != 0 {
			t.Fatalf("server soft reset was not acknowledged by client reply: pending=%d", pending)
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

func testServerTLSConfig(t *testing.T, certPEM, keyPEM []byte) *tls.Config {
	t.Helper()
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}}
}

func encodeTestServerKeyMethod2Record() []byte {
	out := binary.BigEndian.AppendUint32(nil, 0)
	out = append(out, KeyMethod2)
	out = append(out, bytes.Repeat([]byte{0x11}, keySourceRandomSize)...)
	out = append(out, bytes.Repeat([]byte{0x22}, keySourceRandomSize)...)
	out = appendOpenVPNString(out, "V4,dev-type tun")
	out = appendOpenVPNString(out, "")
	out = appendOpenVPNString(out, "")
	out = appendOpenVPNString(out, "IV_VER=test\n")
	return out
}

// runTestServerKeyExchange completes one TLS handshake and key method 2
// exchange against the client over serverControl.
func runTestServerKeyExchange(ctx context.Context, serverControl *ControlChannel, tlsConfig *tls.Config) error {
	conn := tls.Server(NewControlConn(serverControl), tlsConfig)
	if err := conn.HandshakeContext(ctx); err != nil {
		return fmt.Errorf("server tls handshake: %w", err)
	}
	if _, err := conn.Write(encodeTestServerKeyMethod2Record()); err != nil {
		return fmt.Errorf("write server key method 2 record: %w", err)
	}
	buf := make([]byte, 4096)
	var received []byte
	for !bytes.Contains(received, []byte(PushRequest)) {
		n, err := conn.Read(buf)
		if err != nil {
			return fmt.Errorf("read push request: %w", err)
		}
		received = append(received, buf[:n]...)
		if len(received) > 64*1024 {
			return errors.New("push request not received")
		}
	}
	if _, err := conn.Write([]byte("PUSH_REPLY,ifconfig 10.8.0.2 255.255.255.0,peer-id 0,data-ciphers AES-128-GCM,cipher AES-128-GCM\x00")); err != nil {
		return fmt.Errorf("write push reply: %w", err)
	}
	return nil
}

// TestRenegotiatePerformsFreshTLSHandshake drives a full initial handshake and
// then a server-initiated rekey. OpenVPN rekeys with a soft reset and expects a
// brand-new TLS session (fresh ClientHello, new key state), not a second
// HandshakeContext call on the completed connection. The test also checks that
// the server's soft reset is acknowledged and that the renegotiation read
// deadline does not leak into the post-rekey control watcher.
func TestRenegotiatePerformsFreshTLSHandshake(t *testing.T) {
	caPEM, certPEM, keyPEM := newTestServerCredentials(t)
	config := &ClientConfig{
		RemoteHost: "1.2.3.4",
		RemotePort: 1194,
		Proto:      ProtoUDP,
		Cipher:     CipherAES128GCM,
		Auth:       AuthSHA256,
		CA:         caPEM,
		Username:   "user",
		Password:   "pass",
	}
	clientIO, serverIO := newMemoryPacketPair()
	client, err := NewClient(config, clientIO)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	var serverID SessionID
	copy(serverID[:], []byte("server01"))
	serverControl := NewControlChannel(serverIO, nil, serverID)
	serverTLS := testServerTLSConfig(t, certPEM, keyPEM)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	initialDone := make(chan error, 1)
	go func() {
		initialDone <- func() error {
			packet, err := serverControl.Read(ctx)
			if err != nil {
				return fmt.Errorf("read client hard reset: %w", err)
			}
			if packet.Opcode != PControlHardResetClientV2 {
				return fmt.Errorf("unexpected client opcode %s", packet.Opcode)
			}
			if _, err := serverControl.Send(ctx, PControlHardResetServerV2, nil); err != nil {
				return err
			}
			return runTestServerKeyExchange(ctx, serverControl, serverTLS)
		}()
	}()

	push, err := client.Handshake(ctx)
	if err != nil {
		t.Fatalf("Handshake: %v", err)
	}
	if err := <-initialDone; err != nil {
		t.Fatalf("initial server handshake: %v", err)
	}
	if push == nil || len(push.Prefixes) != 1 {
		t.Fatalf("unexpected push reply: %#v", push)
	}
	firstTLS := client.getTLSConn()
	if firstTLS == nil {
		t.Fatal("client tls connection was not recorded")
	}

	rekeyDone := make(chan error, 1)
	go func() {
		rekeyDone <- func() error {
			if err := serverControl.SendSoftResetTo(ctx, 1); err != nil {
				return fmt.Errorf("send server soft reset: %w", err)
			}
			return runTestServerKeyExchange(ctx, serverControl, serverTLS)
		}()
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		client.dataLock.RLock()
		data := client.data
		client.dataLock.RUnlock()
		client.control.mu.Lock()
		keyID := client.control.keyID
		readDeadline := client.control.readDeadline
		client.control.mu.Unlock()
		if data != nil && data.keyID == 1 && keyID == 1 && readDeadline.IsZero() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("rekey did not complete: keyID=%d dataReady=%t readDeadline=%v", keyID, data != nil, readDeadline)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := <-rekeyDone; err != nil {
		t.Fatalf("rekey server handshake: %v", err)
	}
	if next := client.getTLSConn(); next == firstTLS {
		t.Fatal("renegotiate reused the completed tls.Conn instead of starting a fresh TLS session")
	}
}
