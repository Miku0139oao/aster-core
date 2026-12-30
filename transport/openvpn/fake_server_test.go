package openvpn

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/metacubex/tls"
)

const (
	// fakeServerPushReply assigns the tunnel address. The server appends its
	// data cipher.
	fakeServerPushReply = "PUSH_REPLY,ifconfig 10.8.0.2 255.255.255.0,peer-id 7"

	fakeServerPeerID   = 7
	fakeServerUsername = "user"
	fakeServerPassword = "configured password"
)

// fakeServerConfig configures a fakeServer. The zero value is a server without
// tls-auth or tls-crypt that never loses a packet.
type fakeServerConfig struct {
	// Crypt is the server side of the control channel protection, tls-auth or
	// tls-crypt. The server only accepts clients that start with
	// P_CONTROL_HARD_RESET_CLIENT_V2. That excludes tls-crypt-v2, whose clients
	// start with P_CONTROL_HARD_RESET_CLIENT_V3.
	Crypt ControlCryptor

	// Cipher and Auth protect the data channel. They default to AES-128-GCM and
	// SHA256.
	Cipher string
	Auth   string

	// Messages returns the control messages of a key epoch, without the closing
	// NUL. Each one is a TLS record of its own. index is 0 for the initial
	// handshake, where they answer PUSH_REQUEST, and counts up for rekeys, where
	// they follow the key method 2 record. By default the server only answers
	// PUSH_REQUEST, with fakeServerPushReply.
	Messages func(index int) []string

	// LoseFromClient and LoseToClient drop the control packets they return true
	// for. They also see every packet that is not lost. Calls do not overlap.
	LoseFromClient func(packet *ControlPacket) bool
	LoseToClient   func(packet *ControlPacket) bool

	// ResendDelay is how often unacknowledged control messages are sent again.
	// Zero never repeats one, so a test that loses packets has to set it.
	ResendDelay time.Duration
}

// fakeServer is an OpenVPN server on an in-memory link. It has a reliable layer
// of its own and terminates TLS with a real tls.Server, so it does not depend on
// the client code it tests. Everything it starts ends with the test, which also
// makes it usable in a synctest bubble.
type fakeServer struct {
	tb         testing.TB
	config     fakeServerConfig
	link       *memoryPacketIO
	clientLink *memoryPacketIO

	session  SessionID
	unixTime uint32
	cert     tls.Certificate
	ca       []byte

	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	accepted chan *fakeEpoch
	data     chan []byte

	lossMu sync.Mutex

	mu sync.Mutex
	// changed is signaled when control input arrives or an epoch is closed.
	changed  *sync.Cond
	closed   bool
	client   SessionID
	packetID uint32
	current  *fakeEpoch
	// epochs holds the latest epoch of every key ID. Old ones stay usable for
	// data packets until their key ID comes around again.
	epochs map[uint8]*fakeEpoch
}

// fakeEpoch is one key epoch of a fakeServer. It is the net.Conn below the TLS
// session of that epoch.
type fakeEpoch struct {
	server *fakeServer
	index  int
	keyID  uint8

	// The fields below are set by negotiate and may be read after it returned.

	// conn is the server side of the TLS session.
	conn *tls.Conn
	// clientHellos counts the TLS handshakes the client started in this epoch.
	clientHellos int
	// username and password are what the client logged in with.
	username string
	password string

	// The fields below are protected by server.mu.

	sendNext uint32
	unacked  map[uint32]*ControlPacket
	recvNext uint32
	early    map[uint32]*ControlPacket
	input    []byte
	closed   bool
	keys     *DataChannel
}

var _ net.Conn = (*fakeEpoch)(nil)

func newFakeServer(tb testing.TB, config fakeServerConfig) *fakeServer {
	tb.Helper()
	if config.Cipher == "" {
		config.Cipher = CipherAES128GCM
	}
	if config.Auth == "" {
		config.Auth = AuthSHA256
	}
	cert, ca := newFakeServerCertificate(tb)
	clientLink, serverLink := newMemoryPacketPair()
	ctx, cancel := context.WithCancel(context.Background())
	s := &fakeServer{
		tb:         tb,
		config:     config,
		link:       serverLink,
		clientLink: clientLink,
		unixTime:   uint32(time.Now().Unix()),
		cert:       cert,
		ca:         ca,
		ctx:        ctx,
		cancel:     cancel,
		accepted:   make(chan *fakeEpoch, 1),
		data:       make(chan []byte, 256),
		epochs:     make(map[uint8]*fakeEpoch),
	}
	copy(s.session[:], "server01")
	s.changed = sync.NewCond(&s.mu)
	s.wg.Go(s.receive)
	if config.ResendDelay > 0 {
		s.wg.Go(s.resend)
	}
	tb.Cleanup(func() {
		s.cancel()
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		s.changed.Broadcast()
		s.wg.Wait()
	})
	return s
}

// newFakeServerCertificate returns a self-signed server certificate and its PEM
// form for the ca option. It is valid at the current time of a synctest bubble.
func newFakeServerCertificate(tb testing.TB) (tls.Certificate, []byte) {
	tb.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		tb.Fatal(err)
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "fake openvpn server"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(30 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		tb.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		tb.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		tb.Fatal(err)
	}
	return cert, certPEM
}

// clientConfig returns a prepared config for this server. The keys of tls-auth
// or tls-crypt have to be added to match Crypt.
func (s *fakeServer) clientConfig() *ClientConfig {
	s.tb.Helper()
	config := &ClientConfig{
		RemoteHost: "vpn.example.com",
		RemotePort: 1194,
		Proto:      ProtoUDP,
		Cipher:     s.config.Cipher,
		Auth:       s.config.Auth,
		CA:         s.ca,
		Username:   fakeServerUsername,
		Password:   fakeServerPassword,
	}
	if err := config.Prepare(); err != nil {
		s.tb.Fatal(err)
	}
	return config
}

// newClient returns a client on the other end of the link. It has not started
// its handshake yet, and is closed when the test ends.
func (s *fakeServer) newClient(config *ClientConfig) *Client {
	s.tb.Helper()
	client, err := newTestClient(config, s.clientLink)
	if err != nil {
		s.tb.Fatal(err)
	}
	s.tb.Cleanup(func() { _ = client.Close() })
	return client
}

// connect runs both sides of the initial handshake.
func (s *fakeServer) connect(ctx context.Context, client *Client) (*PushReply, *fakeEpoch) {
	s.tb.Helper()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		epoch     *fakeEpoch
		serverErr error
	)
	done := make(chan struct{})
	go func() {
		defer close(done)
		epoch, serverErr = s.accept(ctx)
		if serverErr != nil {
			cancel()
		}
	}()
	push, clientErr := client.Handshake(ctx)
	if clientErr != nil {
		cancel()
	}
	<-done
	if clientErr != nil || serverErr != nil {
		s.tb.Fatalf("handshake failed: client: %v; server: %v", clientErr, serverErr)
	}
	return push, epoch
}

// accept waits for a client and serves its initial handshake.
func (s *fakeServer) accept(ctx context.Context) (*fakeEpoch, error) {
	select {
	case epoch := <-s.accepted:
		return epoch, epoch.negotiate(ctx)
	case <-ctx.Done():
		return nil, fmt.Errorf("fake server: wait for a hard reset: %w", ctx.Err())
	}
}

// rekey starts the next key epoch and serves its negotiation.
func (s *fakeServer) rekey(ctx context.Context) (*fakeEpoch, error) {
	epoch, err := s.beginRekey()
	if err != nil {
		return nil, err
	}
	return epoch, epoch.negotiate(ctx)
}

// beginRekey starts the next key epoch with a soft reset. The client cannot
// finish the rekey before negotiate is called on the result.
func (s *fakeServer) beginRekey() (*fakeEpoch, error) {
	s.mu.Lock()
	if s.current == nil {
		s.mu.Unlock()
		return nil, errors.New("fake server: rekey without a client")
	}
	keyID := s.current.keyID + 1
	if keyID > KeyIDMask {
		keyID = 1
	}
	epoch := s.openEpochLocked(keyID)
	s.mu.Unlock()
	return epoch, epoch.send(PControlSoftResetV1, nil)
}

// openEpochLocked makes a new epoch the current one. s.mu must be held.
func (s *fakeServer) openEpochLocked(keyID uint8) *fakeEpoch {
	epoch := &fakeEpoch{
		server:  s,
		keyID:   keyID,
		unacked: make(map[uint32]*ControlPacket),
		early:   make(map[uint32]*ControlPacket),
	}
	if s.current != nil {
		epoch.index = s.current.index + 1
	}
	s.epochs[keyID] = epoch
	s.current = epoch
	return epoch
}

// unackedMessages is the number of control messages of the current epoch that
// the client has not acknowledged.
func (s *fakeServer) unackedMessages() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current == nil {
		return 0
	}
	return len(s.current.unacked)
}

func (s *fakeServer) receive() {
	for {
		raw, err := s.link.ReadPacket(s.ctx)
		if err != nil {
			return
		}
		if len(raw) == 0 {
			continue
		}
		if opcode, _ := parseOpcodeKeyID(raw[0]); !opcode.IsControl() {
			select {
			case s.data <- raw:
			default: // nobody reads them, as with a full socket buffer
			}
			continue
		}
		packet, _, _, err := DecodeControlPacket(s.config.Crypt, raw)
		if err != nil {
			s.tb.Errorf("fake server: bad control packet: %v", err)
			continue
		}
		if s.lost(s.config.LoseFromClient, packet) {
			continue
		}
		if err := s.handleControl(packet); err != nil {
			return
		}
	}
}

func (s *fakeServer) handleControl(packet *ControlPacket) error {
	s.mu.Lock()
	epoch := s.epochs[packet.KeyID]
	opened := false
	if s.current == nil && packet.Opcode == PControlHardResetClientV2 {
		s.client = packet.LocalSession
		epoch = s.openEpochLocked(packet.KeyID)
		opened = true
	}
	if epoch == nil || packet.LocalSession != s.client {
		s.mu.Unlock()
		return nil
	}
	for _, id := range packet.AckIDs {
		delete(epoch.unacked, id)
	}
	if !packet.Opcode.HasMessageID() {
		s.mu.Unlock()
		return nil
	}
	if packet.MessageID >= epoch.recvNext {
		epoch.early[packet.MessageID] = packet
	}
	for {
		next, ok := epoch.early[epoch.recvNext]
		if !ok {
			break
		}
		delete(epoch.early, epoch.recvNext)
		epoch.recvNext++
		if next.Opcode == PControlV1 {
			epoch.input = append(epoch.input, next.Payload...)
		}
	}
	s.mu.Unlock()
	s.changed.Broadcast()

	if opened {
		// The reply acknowledges the client's reset, as a real server does.
		if err := epoch.send(PControlHardResetServerV2, nil, packet.MessageID); err != nil {
			return err
		}
		s.accepted <- epoch
		return nil
	}
	return s.write(&ControlPacket{
		Opcode:           PAckV1,
		KeyID:            packet.KeyID,
		LocalSession:     s.session,
		AckIDs:           []uint32{packet.MessageID},
		AckRemoteSession: packet.LocalSession,
	})
}

func (s *fakeServer) resend() {
	ticker := time.NewTicker(s.config.ResendDelay)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if err := s.resendUnacked(); err != nil {
				return
			}
		case <-s.ctx.Done():
			return
		}
	}
}

// resendUnacked sends the unacknowledged messages of the current epoch again.
func (s *fakeServer) resendUnacked() error {
	var packets []*ControlPacket
	s.mu.Lock()
	if s.current != nil {
		for _, id := range slices.Sorted(maps.Keys(s.current.unacked)) {
			packets = append(packets, s.current.unacked[id])
		}
	}
	s.mu.Unlock()
	for _, packet := range packets {
		if err := s.write(packet); err != nil {
			return err
		}
	}
	return nil
}

func (s *fakeServer) lost(lose func(*ControlPacket) bool, packet *ControlPacket) bool {
	if lose == nil {
		return false
	}
	s.lossMu.Lock()
	defer s.lossMu.Unlock()
	return lose(packet)
}

func (s *fakeServer) write(packet *ControlPacket) error {
	if s.lost(s.config.LoseToClient, packet) {
		return nil
	}
	s.mu.Lock()
	s.packetID++
	packetID := s.packetID
	s.mu.Unlock()
	raw, err := packet.Encode(s.config.Crypt, packetID, s.unixTime)
	if err != nil {
		return err
	}
	return s.link.WritePacket(s.ctx, raw)
}

// receiveData returns the next data packet of the client and the key ID it was
// sent with.
func (s *fakeServer) receiveData(ctx context.Context) ([]byte, uint8, error) {
	select {
	case raw := <-s.data:
		_, keyID := parseOpcodeKeyID(raw[0])
		s.mu.Lock()
		var keys *DataChannel
		if epoch := s.epochs[keyID]; epoch != nil {
			keys = epoch.keys
		}
		s.mu.Unlock()
		if keys == nil {
			return nil, keyID, fmt.Errorf("fake server: data packet with unknown key %d", keyID)
		}
		payload, err := keys.Decrypt(raw)
		return payload, keyID, err
	case <-ctx.Done():
		return nil, 0, ctx.Err()
	}
}

func (s *fakeServer) messages(index int) []string {
	if s.config.Messages != nil {
		return s.config.Messages(index)
	}
	if index == 0 {
		return []string{fakeServerPushReply + ",cipher " + s.config.Cipher}
	}
	return nil
}

// negotiate serves the TLS handshake and the key exchange of the epoch.
func (e *fakeEpoch) negotiate(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() { _ = e.Close() })
	defer stop()

	s := e.server
	conn := tls.Server(e, &tls.Config{
		Certificates: []tls.Certificate{s.cert},
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			e.clientHellos++
			return nil, nil
		},
	})
	if err := conn.HandshakeContext(ctx); err != nil {
		return fmt.Errorf("fake server: tls handshake with key %d: %w", e.keyID, err)
	}
	e.conn = conn

	record, rest, err := readFakeClientRecord(conn)
	if err != nil {
		return fmt.Errorf("fake server: key method 2 with key %d: %w", e.keyID, err)
	}
	e.username, e.password = record.Username, record.Password
	source := &record.Sources.Server
	if _, err := rand.Read(source.Random1[:]); err != nil {
		return err
	}
	if _, err := rand.Read(source.Random2[:]); err != nil {
		return err
	}
	if err := e.installKeys(record.Sources); err != nil {
		return err
	}
	reply := binary.BigEndian.AppendUint32(nil, 0)
	reply = append(reply, KeyMethod2)
	reply = append(reply, source.Random1[:]...)
	reply = append(reply, source.Random2[:]...)
	reply = appendOpenVPNString(reply, "V4,dev-type tun,tls-server")
	for range 3 { // username, password and peer info
		reply = appendOpenVPNString(reply, "")
	}
	if _, err := conn.Write(reply); err != nil {
		return fmt.Errorf("fake server: write key method 2 record: %w", err)
	}

	if e.index == 0 {
		request := []byte(PushRequest + "\x00")
		tmp := make([]byte, 1024)
		for !bytes.Contains(rest, request) {
			n, err := conn.Read(tmp)
			if err != nil {
				return fmt.Errorf("fake server: read push request: %w", err)
			}
			rest = append(rest, tmp[:n]...)
		}
	}
	for _, message := range s.messages(e.index) {
		if err := e.sendMessage(message); err != nil {
			return err
		}
	}
	return nil
}

// installKeys derives the server side of the data channel.
func (e *fakeEpoch) installKeys(sources KeySource2) error {
	s := e.server
	s.mu.Lock()
	client := s.client
	s.mu.Unlock()
	keys, err := DeriveClientKeyMaterial(sources, client, s.session, CipherKeyLength(s.config.Cipher))
	if err != nil {
		return err
	}
	data, err := NewDataChannel(&KeyMaterial{
		SendCipherKey: keys.RecvCipherKey,
		SendHMACKey:   keys.RecvHMACKey,
		RecvCipherKey: keys.SendCipherKey,
		RecvHMACKey:   keys.SendHMACKey,
	}, s.config.Cipher, s.config.Auth, fakeServerPeerID, e.keyID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	e.keys = data
	s.mu.Unlock()
	return nil
}

// sendMessage sends one control message on the TLS session of the epoch.
func (e *fakeEpoch) sendMessage(message string) error {
	if _, err := e.conn.Write([]byte(message + "\x00")); err != nil {
		return fmt.Errorf("fake server: write control message: %w", err)
	}
	return nil
}

// sendData sends payload as a data packet with the key of the epoch.
func (e *fakeEpoch) sendData(payload []byte) error {
	raw, err := e.sealData(payload)
	if err != nil {
		return err
	}
	return e.deliverData(raw)
}

// sealData encrypts a data packet without sending it, so that a test can deliver
// it late with deliverData.
func (e *fakeEpoch) sealData(payload []byte) ([]byte, error) {
	e.server.mu.Lock()
	keys := e.keys
	e.server.mu.Unlock()
	if keys == nil {
		return nil, fmt.Errorf("fake server: no data channel for key %d", e.keyID)
	}
	return keys.Encrypt(payload)
}

func (e *fakeEpoch) deliverData(raw []byte) error {
	return e.server.link.WritePacket(e.server.ctx, raw)
}

// send sends a reliable control message, which is kept until it is acknowledged.
func (e *fakeEpoch) send(opcode Opcode, payload []byte, acks ...uint32) error {
	s := e.server
	s.mu.Lock()
	packet := &ControlPacket{
		Opcode:           opcode,
		KeyID:            e.keyID,
		LocalSession:     s.session,
		AckIDs:           acks,
		AckRemoteSession: s.client,
		MessageID:        e.sendNext,
		Payload:          cloneBytes(payload),
	}
	e.sendNext++
	e.unacked[packet.MessageID] = packet
	s.mu.Unlock()
	return s.write(packet)
}

func (e *fakeEpoch) Read(b []byte) (int, error) {
	s := e.server
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(e.input) == 0 {
		if e.closed || s.closed {
			return 0, net.ErrClosed
		}
		s.changed.Wait()
	}
	n := copy(b, e.input)
	e.input = e.input[n:]
	return n, nil
}

func (e *fakeEpoch) Write(b []byte) (int, error) {
	sent := 0
	for sent < len(b) {
		end := min(sent+maxTLSControlPayload, len(b))
		if err := e.send(PControlV1, b[sent:end]); err != nil {
			return sent, err
		}
		sent = end
	}
	return sent, nil
}

func (e *fakeEpoch) Close() error {
	e.server.mu.Lock()
	e.closed = true
	e.server.mu.Unlock()
	e.server.changed.Broadcast()
	return nil
}

func (e *fakeEpoch) LocalAddr() net.Addr  { return e.server.link.LocalAddr() }
func (e *fakeEpoch) RemoteAddr() net.Addr { return e.server.link.RemoteAddr() }

// The deadlines are not used. negotiate is bounded by its context.

func (e *fakeEpoch) SetDeadline(time.Time) error      { return nil }
func (e *fakeEpoch) SetReadDeadline(time.Time) error  { return nil }
func (e *fakeEpoch) SetWriteDeadline(time.Time) error { return nil }

// readFakeClientRecord reads the client's key method 2 record. rest is what
// follows it.
func readFakeClientRecord(conn net.Conn) (record *KeyMethod2Record, rest []byte, err error) {
	var buf []byte
	tmp := make([]byte, 4096)
	for {
		n, err := conn.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if record, rest, ok := parseFakeClientRecord(buf); ok {
			return record, rest, nil
		}
		if err != nil {
			return nil, nil, fmt.Errorf("read client record: %w", err)
		}
	}
}

func parseFakeClientRecord(packet []byte) (record *KeyMethod2Record, rest []byte, ok bool) {
	offset := 4 + 1 // zero prefix and key method
	if len(packet) < offset+keySourcePreMasterSize+2*keySourceRandomSize {
		return nil, nil, false
	}
	record = &KeyMethod2Record{}
	source := &record.Sources.Client
	offset += copy(source.PreMaster[:], packet[offset:])
	offset += copy(source.Random1[:], packet[offset:])
	offset += copy(source.Random2[:], packet[offset:])
	for _, field := range []*string{&record.Options, &record.Username, &record.Password, &record.PeerInfo} {
		value, next, err := readOpenVPNString(packet, offset)
		if err != nil {
			return nil, nil, false
		}
		*field, offset = value, next
	}
	return record, packet[offset:], true
}
