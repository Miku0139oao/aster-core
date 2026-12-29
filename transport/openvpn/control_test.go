package openvpn

import (
	"bytes"
	"context"
	"errors"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// controlPeer is the other end of a ControlChannel under test. It handles single
// packets and has no reliable layer of its own.
type controlPeer struct {
	t       *testing.T
	link    *memoryPacketIO
	session SessionID
	client  SessionID
}

// newControlPeer returns a channel in an established session without tls-auth or
// tls-crypt, and its peer.
func newControlPeer(t *testing.T) (*ControlChannel, *controlPeer) {
	t.Helper()
	channelLink, peerLink := newMemoryPacketPair()
	peer := &controlPeer{t: t, link: peerLink}
	copy(peer.session[:], "server01")
	copy(peer.client[:], "client01")
	channel := NewControlChannel(channelLink, nil, peer.client)
	channel.SetRemoteSessionID(peer.session)
	return channel, peer
}

func (p *controlPeer) send(packet ControlPacket) {
	p.t.Helper()
	raw, err := packet.Encode(nil, 0, 0)
	if err != nil {
		p.t.Fatal(err)
	}
	if err := p.link.WritePacket(p.t.Context(), raw); err != nil {
		p.t.Fatal(err)
	}
}

// sendMessage sends a P_CONTROL_V1 with the given message ID.
func (p *controlPeer) sendMessage(id uint32) {
	p.t.Helper()
	p.send(ControlPacket{Opcode: PControlV1, LocalSession: p.session, MessageID: id})
}

// received returns the packets that the channel sent since the last call.
func (p *controlPeer) received() []*ControlPacket {
	p.t.Helper()
	var packets []*ControlPacket
	for {
		select {
		case raw := <-p.link.in:
			packet, _, _, err := DecodeControlPacket(nil, raw)
			if err != nil {
				p.t.Fatal(err)
			}
			packets = append(packets, packet)
		default:
			return packets
		}
	}
}

// requireAcks requires that the channel sent one P_ACK_V1 for each element of
// want, with these message IDs, and nothing else.
func (p *controlPeer) requireAcks(want ...[]uint32) {
	p.t.Helper()
	var got [][]uint32
	for _, packet := range p.received() {
		if packet.Opcode != PAckV1 {
			p.t.Fatalf("channel sent %s/%d, want only acknowledgements", packet.Opcode, packet.MessageID)
		}
		got = append(got, packet.AckIDs)
	}
	if !slices.EqualFunc(got, want, slices.Equal[[]uint32]) {
		p.t.Fatalf("acknowledged messages = %v, want %v", got, want)
	}
}

func TestControlChannelResetAndAck(t *testing.T) {
	client, server := newTestChannels(t)
	// Neither side gets a hard reset from a server here, which is the only packet
	// that a session is adopted from.
	client.SetRemoteSessionID(server.LocalSessionID())
	server.SetRemoteSessionID(client.LocalSessionID())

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
	server.SetRemoteSessionID(clientID)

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
	serverControl.SetRemoteSessionID(clientID)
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
			client, err := newTestClient(&config, clientIO)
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
			// The soft reset below continues the packet IDs of this channel.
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
			client, err := newTestClient(&ClientConfig{}, clientIO)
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

// TestControlIgnoresCorruptAndReplayedPackets connects and rekeys a client while
// every TLS packet of the server is preceded by packets that must not count. Each
// one carries the message ID that the client expects next, so accepting it would
// break the TLS stream.
func TestControlIgnoresCorruptAndReplayedPackets(t *testing.T) {
	tests := []struct {
		name  string
		crypt func() (ControlCryptor, error)
		setup func(*ClientConfig)
	}{
		{name: "plain"},
		{
			name:  "tls-auth",
			crypt: func() (ControlCryptor, error) { return NewTLSAuth(testStaticKey(), "0", AuthSHA256) },
			setup: func(config *ClientConfig) {
				config.TLSAuthKey = testStaticKey()
				config.KeyDirection = "1"
			},
		},
		{
			name:  "tls-crypt",
			crypt: func() (ControlCryptor, error) { return NewTLSCrypt(testStaticKey(), false) },
			setup: func(config *ClientConfig) { config.TLSCryptKey = testStaticKey() },
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var (
					server   *fakeServer
					crypt    ControlCryptor
					injected atomic.Int32
				)
				if test.crypt != nil {
					var err error
					if crypt, err = test.crypt(); err != nil {
						t.Fatal(err)
					}
				}
				inject := func(raw []byte, err error) {
					if err == nil {
						err = server.link.WritePacket(server.ctx, raw)
					}
					if err != nil {
						t.Errorf("inject packet: %v", err)
					}
					injected.Add(1)
				}
				server = newFakeServer(t, fakeServerConfig{Crypt: crypt, LoseToClient: func(packet *ControlPacket) bool {
					if packet.Opcode != PControlV1 {
						return false
					}
					inject([]byte{opcodeKeyID(packet.Opcode, packet.KeyID)}, nil)
					bogus := *packet
					bogus.Payload = []byte("not from the server")
					if crypt == nil {
						bogus.LocalSession[0]++
						inject(bogus.Encode(nil, 0, 0))
						return false
					}
					damaged, err := bogus.Encode(crypt, 1000, server.unixTime)
					if err == nil {
						damaged[len(damaged)-1]++
					}
					inject(damaged, err)
					// The first packet ID was used by the hard reset.
					inject(bogus.Encode(crypt, 1, server.unixTime))
					inject(bogus.Encode(crypt, 1000, server.unixTime-1))
					return false
				}})
				config := server.clientConfig()
				if test.setup != nil {
					test.setup(config)
				}
				client := server.newClient(config)

				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				_, first := server.connect(ctx, client)
				expectFromServer(t, client, first, "first key")
				second := rekeyTunnel(t, server)
				expectFromServer(t, client, second, "second key")
				expectFromClient(t, server, client, "reply", 1)
				requireLinkUp(t, client)
				if injected.Load() == 0 {
					t.Fatal("no packet was injected")
				}
			})
		})
	}
}

func TestControlReplayWindow(t *testing.T) {
	type packet struct {
		id       uint32
		unixTime uint32
		at       time.Duration
		want     bool
	}
	tests := []struct {
		name    string
		packets []packet
	}{
		{"in order", []packet{{1, 100, 0, true}, {2, 100, 0, true}, {3, 100, time.Hour, true}}},
		{"repeated", []packet{{1, 100, 0, true}, {2, 100, 0, true}, {1, 100, 0, false}, {2, 100, 0, false}}},
		{"overtaken", []packet{{1, 100, 0, true}, {5, 100, 0, true}, {3, 100, 0, true}, {3, 100, 0, false}, {2, 100, 0, true}, {4, 100, 0, true}}},
		{"no packet ID", []packet{{0, 100, 0, false}, {1, 100, 0, true}}},
		{"far behind", []packet{{100, 100, 0, true}, {37, 100, 0, true}, {36, 100, 0, false}}},
		{"large gap", []packet{{1, 100, 0, true}, {200, 100, 0, true}, {1, 100, 0, false}, {137, 100, 0, true}, {136, 100, 0, false}}},
		{"earlier time", []packet{{5, 100, 0, true}, {6, 99, 0, false}, {6, 100, 0, true}}},
		{"later time", []packet{{5, 100, 0, true}, {1, 101, 0, true}, {1, 101, 0, false}, {6, 100, 0, false}, {2, 101, 0, true}}},
		{"late", []packet{{1, 100, 0, true}, {3, 100, 0, true}, {2, 100, controlReplayMaxDelay, true}}},
		{"too late", []packet{{1, 100, 0, true}, {3, 100, 0, true}, {2, 100, controlReplayMaxDelay + 1, false}, {4, 100, controlReplayMaxDelay + 1, true}}},
		{"late behind a recent packet", []packet{{1, 100, 0, true}, {3, 100, time.Minute, true}, {2, 100, time.Minute + controlReplayMaxDelay, true}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var window controlReplayWindow
			begin := time.Now()
			for i, packet := range test.packets {
				if got := window.accept(packet.id, packet.unixTime, begin.Add(packet.at)); got != packet.want {
					t.Fatalf("packet %d: accept(%d, %d) after %v = %t, want %t", i, packet.id, packet.unixTime, packet.at, got, packet.want)
				}
			}
		})
	}
}

func TestControlChannelAdoptsSessionFromServerReset(t *testing.T) {
	var clientID, serverID, otherID SessionID
	copy(clientID[:], "client01")
	copy(serverID[:], "server01")
	copy(otherID[:], "another1")
	reset := func(change func(*ControlPacket)) ControlPacket {
		packet := ControlPacket{
			Opcode:           PControlHardResetServerV2,
			LocalSession:     serverID,
			AckIDs:           []uint32{0},
			AckRemoteSession: clientID,
		}
		if change != nil {
			change(&packet)
		}
		return packet
	}
	unanswered := reset(func(p *ControlPacket) { p.AckIDs = nil })

	tests := []struct {
		name    string
		packets []ControlPacket
		adopted bool
	}{
		{"answers our reset", []ControlPacket{reset(nil)}, true},
		{"answered in a packet of its own", []ControlPacket{reset(func(p *ControlPacket) { p.Opcode = PAckV1 }), unanswered}, true},
		{"does not answer", []ControlPacket{unanswered}, false},
		{"answers another client", []ControlPacket{reset(func(p *ControlPacket) { p.AckRemoteSession = otherID })}, false},
		{"answered by another server", []ControlPacket{reset(func(p *ControlPacket) { p.Opcode, p.LocalSession = PAckV1, otherID }), unanswered}, false},
		{"another key", []ControlPacket{reset(func(p *ControlPacket) { p.KeyID = 1 })}, false},
		{"not the first message", []ControlPacket{reset(func(p *ControlPacket) { p.MessageID = 1 })}, false},
		{"not a reset", []ControlPacket{reset(func(p *ControlPacket) { p.Opcode = PControlV1 })}, false},
		{"reset of a client", []ControlPacket{reset(func(p *ControlPacket) { p.Opcode = PControlHardResetClientV2 })}, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				channel, peer := newControlPeer(t)
				channel.SetRemoteSessionID(SessionID{})
				if err := channel.SendReset(t.Context()); err != nil {
					t.Fatal(err)
				}
				for _, packet := range test.packets {
					peer.send(packet)
				}
				read := func() (*ControlPacket, error) {
					ctx, cancel := context.WithTimeout(t.Context(), time.Second)
					defer cancel()
					return channel.Read(ctx)
				}
				packet, err := read()
				if !test.adopted {
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("Read = %+v, %v; want the packet to be ignored", packet, err)
					}
					if id := channel.RemoteSessionID(); id != (SessionID{}) {
						t.Fatalf("adopted session %q", id)
					}
					if pending := channel.PendingMessages(); pending != 1 || len(channel.ackPending) != 0 {
						t.Fatalf("ignored packet changed the reliable state: pending=%d acks=%v", pending, channel.ackPending)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if packet.Opcode != PControlHardResetServerV2 || channel.RemoteSessionID() != serverID {
					t.Fatalf("read %s with session %q, want the reset of %q", packet.Opcode, channel.RemoteSessionID(), serverID)
				}

				// The session does not change anymore.
				peer.send(reset(func(p *ControlPacket) { p.LocalSession = otherID }))
				if packet, err := read(); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("Read = %+v, %v; want the other session to be ignored", packet, err)
				}
				if id := channel.RemoteSessionID(); id != serverID {
					t.Fatalf("session changed to %q", id)
				}
			})
		})
	}
}

func TestControlChannelAcknowledgesOnlyWhatItKeeps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		channel, peer := newControlPeer(t)
		for _, id := range []uint32{controlRecvWindow, 3, 0} {
			peer.sendMessage(id)
		}
		packet, err := channel.Read(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if packet.MessageID != 0 {
			t.Fatalf("read message %d, want 0", packet.MessageID)
		}
		if err := channel.SendAck(t.Context()); err != nil {
			t.Fatal(err)
		}
		peer.requireAcks([]uint32{3}, []uint32{0})

		// The peer sends everything again. The first message fits now, and the
		// acknowledgements of the others may have been lost.
		for _, id := range []uint32{controlRecvWindow, 3, 0} {
			peer.sendMessage(id)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if packet, err := channel.Read(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Read = %+v, %v; want to wait for message 1", packet, err)
		}
		peer.requireAcks([]uint32{controlRecvWindow}, []uint32{3}, []uint32{0})
	})
}

func TestControlChannelLimitsAcksPerPacket(t *testing.T) {
	channel, peer := newControlPeer(t)
	const queued = 21
	for id := range uint32(queued) {
		channel.QueueAck(id)
	}
	if _, err := channel.Send(t.Context(), PControlV1, []byte("message")); err != nil {
		t.Fatal(err)
	}
	if err := channel.SendAck(t.Context()); err != nil {
		t.Fatal(err)
	}
	var (
		perPacket []int
		acks      []uint32
	)
	for _, packet := range peer.received() {
		perPacket = append(perPacket, len(packet.AckIDs))
		acks = append(acks, packet.AckIDs...)
	}
	if want := []int{4, 8, 8, 1}; !slices.Equal(perPacket, want) {
		t.Fatalf("acknowledgements per packet = %v, want %v", perPacket, want)
	}
	for i, id := range acks {
		if id != uint32(i) {
			t.Fatalf("acknowledgements = %v, want 0 to %d in order", acks, queued-1)
		}
	}
}

func TestRetransmitPendingSendsWhatIsNotAcknowledged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		channel, peer := newControlPeer(t)
		retransmit := func() {
			t.Helper()
			if err := channel.RetransmitPending(t.Context()); err != nil {
				t.Fatal(err)
			}
		}

		// Without a message to send, the acknowledgements stay queued.
		channel.QueueAck(100)
		retransmit()
		if err := channel.SendAck(t.Context()); err != nil {
			t.Fatal(err)
		}
		peer.requireAcks([]uint32{100})

		for _, payload := range []string{"first", "second", "third"} {
			if _, err := channel.Send(t.Context(), PControlV1, []byte(payload)); err != nil {
				t.Fatal(err)
			}
		}
		peer.received()
		peer.send(ControlPacket{Opcode: PAckV1, LocalSession: peer.session, AckIDs: []uint32{1}, AckRemoteSession: peer.client})
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if packet, err := channel.Read(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Read = %+v, %v; want the acknowledgement to be consumed", packet, err)
		}
		for id := range uint32(5) {
			channel.QueueAck(id)
		}

		for _, wantAcks := range [][][]uint32{{{0, 1, 2, 3}, {4}}, {{}, {}}} {
			retransmit()
			packets := peer.received()
			if len(packets) != 2 {
				t.Fatalf("%d messages were sent again, want 2", len(packets))
			}
			for i, want := range []string{"first", "third"} {
				if got := string(packets[i].Payload); got != want {
					t.Fatalf("message %d = %q, want %q", i, got, want)
				}
				if !slices.Equal(packets[i].AckIDs, wantAcks[i]) {
					t.Fatalf("message %q acknowledges %v, want %v", want, packets[i].AckIDs, wantAcks[i])
				}
			}
		}
	})
}

func TestControlWriteIsFragmented(t *testing.T) {
	const controlMTU = 1250
	client, server := newTestChannels(t)
	client.SetRemoteSessionID(server.LocalSessionID())
	conn := NewControlConn(client)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// The acknowledgements make the packets as large as they get.
	for id := range uint32(6 * maxControlPacketAcks) {
		client.QueueAck(id)
	}
	stream := make([]byte, 5*1024)
	for i := range stream {
		stream[i] = byte(i % 251)
	}
	if n, err := conn.Write(stream); err != nil || n != len(stream) {
		t.Fatalf("Write = %d, %v; want %d bytes", n, err, len(stream))
	}
	const wantPackets = 5
	if pending := client.PendingMessages(); pending != wantPackets {
		t.Fatalf("Write sent %d messages, want %d", pending, wantPackets)
	}
	var got []byte
	for id := range uint32(wantPackets) {
		raw, err := server.io.ReadPacket(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > controlMTU {
			t.Fatalf("packet %d has %d bytes, want at most %d", id, len(raw), controlMTU)
		}
		packet, _, _, err := DecodeControlPacket(server.crypt, raw)
		if err != nil {
			t.Fatal(err)
		}
		if packet.Opcode != PControlV1 || packet.MessageID != id || len(packet.Payload) > maxTLSControlPayload {
			t.Fatalf("packet %d is %s/%d with %d bytes of TLS", id, packet.Opcode, packet.MessageID, len(packet.Payload))
		}
		got = append(got, packet.Payload...)
	}
	if !bytes.Equal(got, stream) {
		t.Fatal("the packets do not add up to the written bytes")
	}

	if n, err := conn.Write(nil); err != nil || n != 0 || client.PendingMessages() != wantPackets {
		t.Fatalf("empty Write = %d, %v with %d messages, want no new one", n, err, client.PendingMessages())
	}
}

func TestControlChannelDeadlineChangeWakesReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		channel, peer := newControlPeer(t)
		read := func() <-chan error {
			result := make(chan error, 1)
			go func() {
				_, err := channel.Read(t.Context())
				result <- err
			}()
			synctest.Wait()
			return result
		}
		setReadDeadline := func(wait time.Duration) {
			t.Helper()
			if err := channel.SetReadDeadline(time.Now().Add(wait)); err != nil {
				t.Fatal(err)
			}
		}

		begin := time.Now()
		waiting := read()
		setReadDeadline(time.Second)
		if err := <-waiting; err != context.DeadlineExceeded {
			t.Fatalf("Read = %v, want exactly context.DeadlineExceeded", err)
		}
		if waited := time.Since(begin); waited != time.Second {
			t.Fatalf("Read returned after %v, want the new deadline of 1s", waited)
		}

		// A later deadline replaces the earlier one.
		setReadDeadline(time.Second)
		waiting = read()
		setReadDeadline(time.Minute)
		synctest.Sleep(10 * time.Second)
		peer.sendMessage(0)
		if err := <-waiting; err != nil {
			t.Fatalf("Read = %v, want the message before the new deadline", err)
		}
	})
}

// TestControlPacketsKeepTheirTimestamp verifies that all packets of a session
// carry one time. Otherwise a receiver drops a packet that a later one overtook.
func TestControlPacketsKeepTheirTimestamp(t *testing.T) {
	client, server := newTestChannels(t)
	client.SetRemoteSessionID(server.LocalSessionID())
	seconds := int64(1714567890)
	client.clock = func() time.Time {
		seconds++
		return time.Unix(seconds, 0)
	}
	for wantID := uint32(1); wantID <= 3; wantID++ {
		if _, err := client.Send(t.Context(), PControlV1, nil); err != nil {
			t.Fatal(err)
		}
		raw, err := server.io.ReadPacket(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		_, packetID, unixTime, err := DecodeControlPacket(server.crypt, raw)
		if err != nil {
			t.Fatal(err)
		}
		if packetID != wantID || unixTime != 1714567891 {
			t.Fatalf("packet ID and time = %d/%d, want %d/1714567891", packetID, unixTime, wantID)
		}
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
	first, err := packetIO.ReadPacket()
	if err != nil {
		t.Fatal(err)
	}
	if err := <-writeCh; err != nil {
		t.Fatal(err)
	}

	secondRaw := []byte("second-packet")
	write(secondRaw)
	second, err := packetIO.ReadPacket()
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
		errCh <- clientIO.WritePacket(payload)
	}()

	got, err := serverIO.ReadPacket()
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
			server.sendPacketTime = tc.sendTime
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

func TestControlChannelBoundsPendingMessages(t *testing.T) {
	channel, peer := newControlPeer(t)
	for id := range uint32(maxPendingControlMessages) {
		if _, err := channel.Send(t.Context(), PControlV1, nil); err != nil {
			t.Fatalf("message %d: %v", id, err)
		}
		peer.received()
	}
	channel.QueueAck(7)
	if _, err := channel.Send(t.Context(), PControlV1, nil); !errors.Is(err, errControlPendingLimit) {
		t.Fatalf("Send = %v, want errControlPendingLimit", err)
	}
	if sent := len(peer.received()); sent != 0 || channel.PendingMessages() != maxPendingControlMessages {
		t.Fatalf("refused message: %d packets sent, %d messages pending", sent, channel.PendingMessages())
	}
	// The refused message did not take the acknowledgement with it.
	if err := channel.SendAck(t.Context()); err != nil {
		t.Fatal(err)
	}
	peer.requireAcks([]uint32{7})
}
