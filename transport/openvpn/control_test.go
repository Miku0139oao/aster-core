package openvpn

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"
)

type memoryPacketIO struct {
	in     <-chan []byte
	out    chan<- []byte
	closed chan struct{}
	once   sync.Once
}

func newMemoryPacketPair() (*memoryPacketIO, *memoryPacketIO) {
	aToB := make(chan []byte, 16)
	bToA := make(chan []byte, 16)
	a := &memoryPacketIO{in: bToA, out: aToB, closed: make(chan struct{})}
	b := &memoryPacketIO{in: aToB, out: bToA, closed: make(chan struct{})}
	return a, b
}

func (m *memoryPacketIO) ReadPacket(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-m.closed:
		return nil, net.ErrClosed
	case packet := <-m.in:
		return cloneBytes(packet), nil
	}
}

func (m *memoryPacketIO) WritePacket(ctx context.Context, packet []byte) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-m.closed:
		return net.ErrClosed
	case m.out <- cloneBytes(packet):
		return nil
	}
}

func (m *memoryPacketIO) Close() error {
	m.once.Do(func() { close(m.closed) })
	return nil
}

func (m *memoryPacketIO) LocalAddr() net.Addr {
	return dummyAddr("local")
}

func (m *memoryPacketIO) RemoteAddr() net.Addr {
	return dummyAddr("remote")
}

type dummyAddr string

func (d dummyAddr) Network() string { return string(d) }
func (d dummyAddr) String() string  { return string(d) }

func newTestChannels(t *testing.T) (*ControlChannel, *ControlChannel) {
	t.Helper()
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
	client.clock = func() time.Time { return time.Unix(1714567890, 0) }
	server.clock = func() time.Time { return time.Unix(1714567891, 0) }
	return client, server
}

func TestControlChannelResetAndAck(t *testing.T) {
	client, server := newTestChannels(t)

	if err := client.SendReset(context.Background()); err != nil {
		t.Fatal(err)
	}
	packet, err := server.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if packet.Opcode != PControlHardResetClientV2 || packet.MessageID != 0 {
		t.Fatalf("unexpected reset packet: %s/%d", packet.Opcode, packet.MessageID)
	}
	if packetID := client.sendPacketID; packetID != 1 {
		t.Fatalf("unexpected first tls-crypt packet id: %d", packetID)
	}
	if server.RemoteSessionID() != client.LocalSessionID() {
		t.Fatalf("server did not learn client session id")
	}

	if err := server.SendAck(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err = client.Read(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline after consuming pure ack, got %v", err)
	}
	if client.PendingMessages() != 0 {
		t.Fatalf("expected client reset to be acked, pending=%d", client.PendingMessages())
	}
}

func TestControlConnCarriesTLSBytes(t *testing.T) {
	client, server := newTestChannels(t)
	client.SetRemoteSessionID(server.LocalSessionID())
	server.SetRemoteSessionID(client.LocalSessionID())

	clientConn := NewControlConn(client)
	serverConn := NewControlConn(server)

	errCh := make(chan error, 1)
	go func() {
		_, err := clientConn.Write([]byte("client tls record"))
		errCh <- err
	}()

	buf := make([]byte, 64)
	n, err := serverConn.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(buf[:n]); got != "client tls record" {
		t.Fatalf("unexpected payload: %q", got)
	}
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err = client.Read(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline after consuming pure ack, got %v", err)
	}
	if client.PendingMessages() != 0 {
		t.Fatalf("expected client message to be acked, pending=%d", client.PendingMessages())
	}
}

func TestControlChannelRejectsForeignSessionAndEpoch(t *testing.T) {
	packets := make(chan []byte, 8)
	acks := make(chan []byte, 8)
	io := &memoryPacketIO{in: packets, out: acks, closed: make(chan struct{})}
	var clientID, serverID, otherID SessionID
	copy(clientID[:], []byte("client01"))
	copy(serverID[:], []byte("server01"))
	copy(otherID[:], []byte("server02"))
	server := NewControlChannel(io, nil, serverID)
	server.SetRemoteSessionID(clientID)

	encode := func(t *testing.T, p ControlPacket) []byte {
		t.Helper()
		raw, err := p.Encode(nil, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	packets <- encode(t, ControlPacket{Opcode: PControlV1, LocalSession: otherID, MessageID: 5, Payload: []byte("foreign-session")})
	packets <- encode(t, ControlPacket{Opcode: PControlV1, KeyID: 1, LocalSession: clientID, MessageID: 6, Payload: []byte("foreign-epoch")})
	packets <- encode(t, ControlPacket{Opcode: PControlV1, LocalSession: clientID, MessageID: 0, Payload: []byte("good")})

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	packet, err := server.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if string(packet.Payload) != "good" || packet.MessageID != 0 {
		t.Fatalf("delivered foreign packet: id=%d payload=%q", packet.MessageID, packet.Payload)
	}
	server.mu.Lock()
	pending := len(server.recvPending)
	ackPending := append([]uint32(nil), server.ackPending...)
	server.mu.Unlock()
	if pending != 0 || len(ackPending) != 1 || ackPending[0] != 0 {
		t.Fatalf("foreign packets changed reliable state: recvPending=%d ackPending=%v", pending, ackPending)
	}
}

func TestControlChannelBoundsOutOfOrderReceiveWindow(t *testing.T) {
	packets := make(chan []byte, 1200)
	acks := make(chan []byte, 1200)
	io := &memoryPacketIO{in: packets, out: acks, closed: make(chan struct{})}
	var clientID, serverID SessionID
	copy(clientID[:], []byte("client01"))
	copy(serverID[:], []byte("server01"))
	server := NewControlChannel(io, nil, serverID)
	server.SetRemoteSessionID(clientID)

	encode := func(t *testing.T, id uint32) []byte {
		t.Helper()
		raw, err := (ControlPacket{Opcode: PControlV1, LocalSession: clientID, MessageID: id}).Encode(nil, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	for id := uint32(1); id <= 1000; id++ {
		packets <- encode(t, id)
	}
	packets <- encode(t, 0)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	packet, err := server.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if packet.MessageID != 0 {
		t.Fatalf("MessageID = %d, want 0", packet.MessageID)
	}
	server.mu.Lock()
	buffered := len(server.recvPending)
	_, hasFar := server.recvPending[64]
	_, hasNear := server.recvPending[1]
	server.mu.Unlock()
	if buffered > int(controlRecvWindow) {
		t.Fatalf("recvPending = %d, want <= %d", buffered, controlRecvWindow)
	}
	if hasFar {
		t.Fatal("MessageID 64 (outside window) was buffered")
	}
	if !hasNear {
		t.Fatal("MessageID 1 (inside window) was not buffered")
	}
}

func TestControlChannelReordersReliableMessages(t *testing.T) {
	packets := make(chan []byte, 4)
	acks := make(chan []byte, 4)
	io := &memoryPacketIO{in: packets, out: acks, closed: make(chan struct{})}
	var clientID SessionID
	copy(clientID[:], []byte("client01"))
	var serverID SessionID
	copy(serverID[:], []byte("server01"))
	server := NewControlChannel(io, nil, serverID)

	second, err := (ControlPacket{
		Opcode:       PControlV1,
		LocalSession: clientID,
		MessageID:    1,
		Payload:      []byte("second"),
	}).Encode(nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	first, err := (ControlPacket{
		Opcode:       PControlV1,
		LocalSession: clientID,
		MessageID:    0,
		Payload:      []byte("first"),
	}).Encode(nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}

	packets <- second
	packets <- first

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	packet, err := server.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if packet.MessageID != 0 || string(packet.Payload) != "first" {
		t.Fatalf("unexpected first delivered packet: id=%d payload=%q", packet.MessageID, packet.Payload)
	}
	packet, err = server.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if packet.MessageID != 1 || string(packet.Payload) != "second" {
		t.Fatalf("unexpected second delivered packet: id=%d payload=%q", packet.MessageID, packet.Payload)
	}
}

func TestClientWaitServerResetRetransmitsUDP(t *testing.T) {
	clientIO, serverIO := newMemoryPacketPair()
	var clientID SessionID
	copy(clientID[:], []byte("client01"))
	var serverID SessionID
	copy(serverID[:], []byte("server01"))

	clientControl := NewControlChannel(clientIO, nil, clientID)
	serverControl := NewControlChannel(serverIO, nil, serverID)
	client := &Client{
		config:  &ClientConfig{Proto: ProtoUDP},
		control: clientControl,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := clientControl.SendReset(ctx); err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 1)
	go func() {
		packet, err := serverControl.Read(ctx)
		if err != nil {
			errCh <- err
			return
		}
		if packet.Opcode != PControlHardResetClientV2 {
			errCh <- errors.New("unexpected reset opcode")
			return
		}
		raw, err := serverIO.ReadPacket(ctx)
		if err != nil {
			errCh <- err
			return
		}
		packet, _, _, err = DecodeControlPacket(nil, raw)
		if err != nil {
			errCh <- err
			return
		}
		if packet.Opcode != PControlHardResetClientV2 || packet.MessageID != 0 {
			errCh <- errors.New("unexpected retransmitted reset packet")
			return
		}
		_, err = serverControl.Send(ctx, PControlHardResetServerV2, nil)
		errCh <- err
	}()

	if err := client.waitServerReset(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	if clientControl.PendingMessages() != 0 {
		t.Fatalf("expected client reset to be acked, pending=%d", clientControl.PendingMessages())
	}
}

func TestClientClosesOnSoftReset(t *testing.T) {
	for _, name := range []string{"plain", "tls-auth", "tls-crypt"} {
		t.Run(name, func(t *testing.T) {
			var (
				config      ClientConfig
				serverCrypt ControlCryptor
				err         error
			)
			switch name {
			case "tls-auth":
				config.TLSAuthKey = testStaticKey()
				config.KeyDirection = "1"
				serverCrypt, err = NewTLSAuth(testStaticKey(), "0", config.Auth)
			case "tls-crypt":
				config.TLSCryptKey = testStaticKey()
				serverCrypt, err = NewTLSCrypt(testStaticKey(), false)
			}
			if err != nil {
				t.Fatal(err)
			}

			clientIO, serverIO := newMemoryPacketPair()
			client, err := NewClient(&config, clientIO)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			var serverID SessionID
			copy(serverID[:], []byte("server01"))
			client.control.SetRemoteSessionID(serverID)
			client.control.clock = func() time.Time { return time.Unix(1714567890, 0) }
			go client.watchControl()
			serverControl := NewControlChannel(serverIO, serverCrypt, serverID)
			serverControl.SetRemoteSessionID(client.control.LocalSessionID())
			serverControl.clock = func() time.Time { return time.Unix(1714567890, 0) }

			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if _, err := client.control.Send(ctx, PControlV1, []byte("client control")); err != nil {
				t.Fatal(err)
			}
			packet, err := serverControl.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if string(packet.Payload) != "client control" {
				t.Fatalf("unexpected client control payload: %q", packet.Payload)
			}
			if err := serverControl.SendAck(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := serverControl.Send(ctx, PControlV1, nil); err != nil {
				t.Fatal(err)
			}
			if err := serverIO.WritePacket(ctx, []byte{opcodeKeyID(PControlSoftResetV1, 1)}); err != nil {
				t.Fatal(err)
			}
			softReset, err := (ControlPacket{
				Opcode:       PControlSoftResetV1,
				KeyID:        1,
				LocalSession: serverID,
				MessageID:    0,
			}).Encode(serverCrypt, 3, 1714567890)
			if err != nil {
				t.Fatal(err)
			}
			if err := serverIO.WritePacket(ctx, softReset); err != nil {
				t.Fatal(err)
			}
			// With the rekey fix, the client attempts TLS renegotiation on
			// soft reset. Since no real TLS connection was established in
			// this unit test (tlsConn is nil), renegotiate() should fail
			// and the client should close.
			select {
			case <-client.mux.done:
			case <-ctx.Done():
				t.Fatal("client did not close after soft reset renegotiation failure")
			}
			if client.control.recvMessage != 1 {
				t.Fatalf("soft reset changed the old epoch receive sequence: %d", client.control.recvMessage)
			}
			if client.control.PendingMessages() != 0 {
				t.Fatalf("expected server ack to clear client pending messages: %d", client.control.PendingMessages())
			}

			ackCtx, ackCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer ackCancel()
			_, err = serverControl.Read(ackCtx)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected deadline after consuming client ack, got %v", err)
			}
			if serverControl.PendingMessages() != 0 {
				t.Fatalf("expected client to ack ordinary control message: %d", serverControl.PendingMessages())
			}
		})
	}
}

func TestClientControlWatcherIgnoresInvalidPackets(t *testing.T) {
	var serverID SessionID
	copy(serverID[:], []byte("server01"))
	var otherID SessionID
	copy(otherID[:], []byte("server02"))

	encode := func(t *testing.T, keyID uint8, local SessionID) []byte {
		t.Helper()
		packet, err := (ControlPacket{
			Opcode:       PControlSoftResetV1,
			KeyID:        keyID,
			LocalSession: local,
			MessageID:    0,
		}).Encode(nil, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		return packet
	}

	tests := []struct {
		name   string
		packet []byte
	}{
		{"malformed", []byte{opcodeKeyID(PControlSoftResetV1, 1)}},
		{"initial key id", encode(t, 0, serverID)},
		{"wrong session", encode(t, 1, otherID)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clientIO, serverIO := newMemoryPacketPair()
			client, err := NewClient(&ClientConfig{}, clientIO)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			client.control.SetRemoteSessionID(serverID)
			go client.watchControl()

			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			if err := serverIO.WritePacket(ctx, test.packet); err != nil {
				t.Fatal(err)
			}
			select {
			case <-client.mux.done:
				t.Fatal("invalid packet closed client")
			case <-ctx.Done():
			}
			client.control.mu.Lock()
			recvMessage := client.control.recvMessage
			ackPending := len(client.control.ackPending)
			client.control.mu.Unlock()
			if recvMessage != 0 || ackPending != 0 {
				t.Fatalf("invalid packet changed reliable state: recv=%d pending-acks=%d", recvMessage, ackPending)
			}
		})
	}
}

func TestDatagramPacketIOReadsIndependentBuffers(t *testing.T) {
	local, remote := net.Pipe()
	defer local.Close()
	defer remote.Close()
	packetIO := NewDatagramPacketIO(local)

	writeCh := make(chan error, 1)
	write := func(p []byte) {
		go func() {
			_, err := remote.Write(p)
			writeCh <- err
		}()
	}
	firstRaw := []byte("first-packet")
	write(firstRaw)
	first, err := packetIO.ReadPacket(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := <-writeCh; err != nil {
		t.Fatal(err)
	}

	secondRaw := []byte("second-packet")
	write(secondRaw)
	second, err := packetIO.ReadPacket(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := <-writeCh; err != nil {
		t.Fatal(err)
	}
	if string(first) != string(firstRaw) {
		t.Fatalf("first read buffer was overwritten by a later read: %q", first)
	}
	if string(second) != string(secondRaw) {
		t.Fatalf("unexpected second packet: %q", second)
	}
}

func TestTCPPacketIOFraming(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	clientIO := NewTCPPacketIO(client)
	serverIO := NewTCPPacketIO(server)
	payload := []byte{1, 2, 3, 4}

	errCh := make(chan error, 1)
	go func() {
		errCh <- clientIO.WritePacket(context.Background(), payload)
	}()

	got, err := serverIO.ReadPacket(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatalf("unexpected payload: %v", got)
	}
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
}

func TestClientControlRetransmitDriverResendsPendingUDP(t *testing.T) {
	clientIO, serverIO := newMemoryPacketPair()
	var clientID SessionID
	copy(clientID[:], []byte("client01"))
	control := NewControlChannel(clientIO, nil, clientID)
	client := &Client{
		config:  &ClientConfig{Proto: ProtoUDP},
		control: control,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stop := client.startControlRetransmit(ctx)
	defer stop()

	if _, err := control.Send(ctx, PControlV1, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if _, err := serverIO.ReadPacket(ctx); err != nil {
		t.Fatalf("read original packet: %v", err)
	}
	resent, err := serverIO.ReadPacket(ctx)
	if err != nil {
		t.Fatalf("read retransmitted packet: %v", err)
	}
	packet, _, _, err := DecodeControlPacket(nil, resent)
	if err != nil {
		t.Fatal(err)
	}
	if packet.MessageID != 0 || string(packet.Payload) != "hello" {
		t.Fatalf("unexpected retransmission: messageID=%d payload=%q", packet.MessageID, packet.Payload)
	}
}

func TestControlChannelRejectsReplayedControlPackets(t *testing.T) {
	packets := make(chan []byte, 8)
	acks := make(chan []byte, 8)
	io := &memoryPacketIO{in: packets, out: acks, closed: make(chan struct{})}
	clientCrypt, err := NewTLSCrypt(testStaticKey(), true)
	if err != nil {
		t.Fatal(err)
	}
	serverCrypt, err := NewTLSCrypt(testStaticKey(), false)
	if err != nil {
		t.Fatal(err)
	}
	var clientID, serverID SessionID
	copy(clientID[:], []byte("client01"))
	copy(serverID[:], []byte("server01"))
	server := NewControlChannel(io, serverCrypt, serverID)
	server.SetRemoteSessionID(clientID)
	const packetTime = int64(1714567890)
	server.clock = func() time.Time { return time.Unix(packetTime, 0) }

	encode := func(t *testing.T, messageID uint32, payload string, packetID, unixTime uint32) []byte {
		t.Helper()
		raw, err := (ControlPacket{
			Opcode:       PControlV1,
			LocalSession: clientID,
			MessageID:    messageID,
			Payload:      []byte(payload),
		}).Encode(clientCrypt, packetID, unixTime)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	first := encode(t, 0, "first", 1, uint32(packetTime))
	packets <- first
	packets <- first // exact replay
	// Timestamp moves backwards relative to the accepted sequence.
	packets <- encode(t, 2, "backtrack", 3, uint32(packetTime-1))
	// Timestamp is older than the accepted session timestamp.
	packets <- encode(t, 2, "stale", 4, uint32(packetTime-int64(controlReplayTimeTolerance/time.Second)-1))
	packets <- encode(t, 1, "second", 2, uint32(packetTime))
	packets <- encode(t, 2, "third", 5, uint32(packetTime+1))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, want := range []struct {
		id      uint32
		payload string
	}{
		{0, "first"},
		{1, "second"},
		{2, "third"},
	} {
		packet, err := server.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if packet.MessageID != want.id || string(packet.Payload) != want.payload {
			t.Fatalf("delivered messageID=%d payload=%q, want %d/%q", packet.MessageID, packet.Payload, want.id, want.payload)
		}
	}
}

func TestControlChannelRejectsStaleInitialControlPacket(t *testing.T) {
	packets := make(chan []byte, 2)
	acks := make(chan []byte, 2)
	io := &memoryPacketIO{in: packets, out: acks, closed: make(chan struct{})}
	clientCrypt, err := NewTLSCrypt(testStaticKey(), true)
	if err != nil {
		t.Fatal(err)
	}
	serverCrypt, err := NewTLSCrypt(testStaticKey(), false)
	if err != nil {
		t.Fatal(err)
	}
	var clientID, serverID SessionID
	copy(clientID[:], []byte("client01"))
	copy(serverID[:], []byte("server01"))
	server := NewControlChannel(io, serverCrypt, serverID)
	server.SetRemoteSessionID(clientID)
	const packetTime = int64(1714567890)
	server.clock = func() time.Time {
		return time.Unix(packetTime+int64(controlReplayTimeTolerance/time.Second)+1, 0)
	}

	raw, err := (ControlPacket{
		Opcode:       PControlHardResetServerV2,
		LocalSession: clientID,
		MessageID:    0,
	}).Encode(clientCrypt, 1, uint32(packetTime))
	if err != nil {
		t.Fatal(err)
	}
	packets <- raw

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := server.Read(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected stale initial packet to be dropped, got %v", err)
	}
}

func TestControlChannelAcceptsLaterInitialControlPacket(t *testing.T) {
	const packetTime = int64(1714567890)
	tolerance := int64(controlReplayTimeTolerance / time.Second)
	for _, tc := range []struct {
		name       string
		sendTime   uint32
		packetTime int64
	}{
		{"peer session starts after outage", 0, packetTime + tolerance + 3600},
		{"peer clock runs ahead", uint32(packetTime), packetTime + tolerance + 3600},
		{"peer timestamp just inside tolerance behind send", uint32(packetTime), packetTime - tolerance + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			packets := make(chan []byte, 2)
			acks := make(chan []byte, 2)
			io := &memoryPacketIO{in: packets, out: acks, closed: make(chan struct{})}
			clientCrypt, err := NewTLSCrypt(testStaticKey(), true)
			if err != nil {
				t.Fatal(err)
			}
			serverCrypt, err := NewTLSCrypt(testStaticKey(), false)
			if err != nil {
				t.Fatal(err)
			}
			var clientID, serverID SessionID
			copy(clientID[:], []byte("client01"))
			copy(serverID[:], []byte("server01"))
			server := NewControlChannel(io, serverCrypt, serverID)
			server.SetRemoteSessionID(clientID)
			server.clock = func() time.Time { return time.Unix(packetTime, 0) }
			server.mu.Lock()
			server.sendTime = tc.sendTime
			server.mu.Unlock()

			raw, err := (ControlPacket{
				Opcode:       PControlV1,
				LocalSession: clientID,
				MessageID:    0,
				Payload:      []byte("hello"),
			}).Encode(clientCrypt, 1, uint32(tc.packetTime))
			if err != nil {
				t.Fatal(err)
			}
			packets <- raw

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			packet, err := server.Read(ctx)
			if err != nil {
				t.Fatalf("expected later initial packet to be accepted, got %v", err)
			}
			if packet.MessageID != 0 || string(packet.Payload) != "hello" {
				t.Fatalf("delivered messageID=%d payload=%q", packet.MessageID, packet.Payload)
			}
		})
	}
}

func TestControlChannelIgnoresAcksForOtherSession(t *testing.T) {
	packets := make(chan []byte, 8)
	acks := make(chan []byte, 8)
	io := &memoryPacketIO{in: packets, out: acks, closed: make(chan struct{})}
	var clientID, serverID, otherID SessionID
	copy(clientID[:], []byte("client01"))
	copy(serverID[:], []byte("server01"))
	copy(otherID[:], []byte("server02"))
	server := NewControlChannel(io, nil, serverID)
	server.SetRemoteSessionID(clientID)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := server.Send(ctx, PControlV1, []byte("out")); err != nil {
		t.Fatal(err)
	}
	if server.PendingMessages() != 1 {
		t.Fatalf("pending = %d, want 1", server.PendingMessages())
	}

	encode := func(t *testing.T, p ControlPacket) []byte {
		t.Helper()
		raw, err := p.Encode(nil, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	// An ACK whose acknowledgement target is a different session must not
	// clear our pending messages.
	packets <- encode(t, ControlPacket{Opcode: PAckV1, LocalSession: clientID, AckIDs: []uint32{0}, AckRemoteSession: otherID})
	packets <- encode(t, ControlPacket{Opcode: PControlV1, LocalSession: clientID, MessageID: 0, Payload: []byte("one")})
	packet, err := server.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if string(packet.Payload) != "one" {
		t.Fatalf("unexpected payload %q", packet.Payload)
	}
	if server.PendingMessages() != 1 {
		t.Fatalf("foreign-session ack cleared pending: %d", server.PendingMessages())
	}

	packets <- encode(t, ControlPacket{Opcode: PAckV1, LocalSession: clientID, AckIDs: []uint32{0}, AckRemoteSession: serverID})
	packets <- encode(t, ControlPacket{Opcode: PControlV1, LocalSession: clientID, MessageID: 1, Payload: []byte("two")})
	packet, err = server.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if string(packet.Payload) != "two" {
		t.Fatalf("unexpected payload %q", packet.Payload)
	}
	if server.PendingMessages() != 0 {
		t.Fatalf("matching ack did not clear pending: %d", server.PendingMessages())
	}
}
