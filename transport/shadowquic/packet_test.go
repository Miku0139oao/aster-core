package shadowquic

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/ca"

	"github.com/metacubex/jls-quic-go"
	"github.com/metacubex/jls-tls"
)

// newStalledStreamAssociation sets up a local QUIC connection whose peer never
// reads the unidirectional stream, so a large UDP-over-stream write blocks on
// stream flow control.
func newStalledStreamAssociation(t *testing.T) (*association, <-chan error, func()) {
	t.Helper()

	certPEM, keyPEM, _, err := ca.NewRandomTLSKeyPair(ca.KeyPairTypeP256)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	if err != nil {
		t.Fatal(err)
	}
	const receiveWindow = 16 << 10
	listener, err := quic.ListenAddr("127.0.0.1:0", &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"h3"},
	}, &quic.Config{
		Versions:                       DefaultQUICVersions(),
		InitialStreamReceiveWindow:     receiveWindow,
		MaxStreamReceiveWindow:         receiveWindow,
		InitialConnectionReceiveWindow: 64 << 10,
		MaxConnectionReceiveWindow:     64 << 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	acceptedCh := make(chan *quic.Conn, 1)
	go func() {
		conn, err := listener.Accept(context.Background())
		if err == nil {
			acceptedCh <- conn
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	clientConn, err := quic.DialAddr(ctx, listener.Addr().String(), &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true,
		NextProtos:         []string{"h3"},
	}, &quic.Config{
		Versions:                       DefaultQUICVersions(),
		InitialStreamReceiveWindow:     receiveWindow,
		MaxStreamReceiveWindow:         receiveWindow,
		InitialConnectionReceiveWindow: 64 << 10,
		MaxConnectionReceiveWindow:     64 << 10,
	})
	if err != nil {
		_ = listener.Close()
		t.Fatal(err)
	}
	var serverConn *quic.Conn
	select {
	case serverConn = <-acceptedCh:
	case <-time.After(5 * time.Second):
		_ = clientConn.CloseWithError(0, "")
		_ = listener.Close()
		t.Fatal("timed out waiting for the server connection")
	}

	cleanup := func() {
		_ = clientConn.CloseWithError(0, "")
		_ = serverConn.CloseWithError(0, "")
		_ = listener.Close()
	}

	control, err := clientConn.OpenStreamSync(ctx)
	if err != nil {
		cleanup()
		t.Fatal(err)
	}
	parentCtx, parentCancel := context.WithCancel(clientConn.Context())
	state := &connState{
		quicConn:   clientConn,
		ctx:        parentCtx,
		cancel:     parentCancel,
		activeSend: make(map[uint16]struct{}),
		recv:       make(map[uint16]*recvSlot),
	}
	assoc := newAssociation(state, control, udpModeStream)

	streamAccepted := make(chan struct{})
	go func() {
		if _, err := serverConn.AcceptUniStream(context.Background()); err != nil {
			return
		}
		close(streamAccepted)
	}()

	writeDone := make(chan error, 1)
	go func() {
		_, err := assoc.WriteTo(make([]byte, maxUDPPacketSize), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 53})
		writeDone <- err
	}()

	select {
	case <-streamAccepted:
	case <-time.After(5 * time.Second):
		cleanup()
		t.Fatal("timed out waiting for the UDP stream")
	}
	// Give the writer time to fill the peer's receive window and block.
	time.Sleep(100 * time.Millisecond)
	return assoc, writeDone, cleanup
}

func TestAssociationCloseUnblocksStalledStreamWrite(t *testing.T) {
	assoc, writeDone, cleanup := newStalledStreamAssociation(t)
	defer cleanup()

	closed := make(chan error, 1)
	go func() { closed <- assoc.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close blocked behind a stalled UDP-over-stream write")
	}

	select {
	case err := <-writeDone:
		if err == nil {
			t.Fatal("stalled WriteTo unexpectedly succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WriteTo stayed blocked after Close")
	}
}

func TestAssociationWriteDeadlineUnblocksStreamWrite(t *testing.T) {
	assoc, writeDone, cleanup := newStalledStreamAssociation(t)
	defer cleanup()
	defer assoc.Close()

	if err := assoc.SetWriteDeadline(time.Now()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-writeDone:
		if err == nil {
			t.Fatal("WriteTo unexpectedly succeeded after the deadline expired")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WriteTo did not honor the association write deadline")
	}
}
