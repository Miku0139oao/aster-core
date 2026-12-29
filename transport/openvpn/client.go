package openvpn

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/metacubex/tls"
	"golang.org/x/sync/semaphore"
)

const (
	ControlRetransmitDelay = time.Second

	// renegotiateTimeout is the maximum time allowed for a TLS renegotiation
	// (rekey) cycle. OpenVPN servers typically rekey every hour; the
	// renegotiation itself should complete in seconds.
	renegotiateTimeout = 30 * time.Second

	// maxControlPayloadSize bounds the TLS application data accumulated while
	// parsing the key method 2 server record or the pushed options. OpenVPN
	// control strings are far smaller; the cap prevents a misbehaving peer
	// from growing these buffers without limit.
	maxControlPayloadSize = 16 * 1024
)

type Client struct {
	config *ClientConfig
	mux    *PacketMux

	control *ControlChannel
	tlsLock sync.Mutex
	tlsConn *tls.Conn
	data    *DataChannel
	push    *PushReply

	// negotiatedCipher is the data channel cipher selected during the most
	// recent key exchange.
	negotiatedCipher string

	// dataLock protects c.data during TLS renegotiation (rekey), where the
	// DataChannel is atomically replaced.
	dataLock sync.RWMutex

	runCtx context.Context
	cancel context.CancelFunc

	writeSem *semaphore.Weighted

	lastSendNano    atomic.Int64
	lastReceiveNano atomic.Int64
}

func NewClient(config *ClientConfig, io PacketIO) (*Client, error) {
	if config == nil {
		return nil, errors.New("nil openvpn client config")
	}
	if io == nil {
		return nil, errors.New("nil openvpn packet io")
	}
	var crypt ControlCryptor
	if len(config.TLSCryptV2Key) > 0 || len(config.TLSCryptV2WrappedKey) > 0 {
		var err error
		crypt, err = NewTLSCryptV2(config.TLSCryptV2Key, config.TLSCryptV2WrappedKey)
		if err != nil {
			return nil, err
		}
	} else if len(config.TLSCryptKey) > 0 {
		var err error
		crypt, err = NewTLSCrypt(config.TLSCryptKey, true)
		if err != nil {
			return nil, err
		}
	} else if len(config.TLSAuthKey) > 0 {
		var err error
		crypt, err = NewTLSAuth(config.TLSAuthKey, config.KeyDirection, config.Auth)
		if err != nil {
			return nil, err
		}
	}
	local, err := NewSessionID()
	if err != nil {
		return nil, err
	}
	runCtx, cancel := context.WithCancel(context.Background())
	mux := NewPacketMux(io)
	go mux.Run(runCtx)
	client := &Client{
		config:   config,
		mux:      mux,
		control:  NewControlChannel(mux, crypt, local),
		runCtx:   runCtx,
		cancel:   cancel,
		writeSem: semaphore.NewWeighted(1),
	}
	client.markSend()
	client.markReceive()
	return client, nil
}

func (c *Client) Handshake(ctx context.Context) (*PushReply, error) {
	if c == nil {
		return nil, errors.New("nil openvpn client")
	}
	if err := c.control.SendReset(ctx); err != nil {
		return nil, fmt.Errorf("send hard reset: %w", err)
	}
	if err := c.waitServerReset(ctx); err != nil {
		return nil, err
	}

	tlsConfig, err := c.tlsConfig()
	if err != nil {
		return nil, err
	}
	stopRetransmit := c.startControlRetransmit(ctx)
	controlConn := NewControlConn(c.control)
	tlsConn := tls.Client(controlConn, tlsConfig)
	c.setTLSConn(tlsConn)
	if deadline, ok := ctx.Deadline(); ok {
		_ = tlsConn.SetDeadline(deadline)
	}
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		stopRetransmit()
		return nil, fmt.Errorf("openvpn tls handshake: %w", err)
	}

	push, err := c.doKeyExchange(ctx, tlsConn)
	stopRetransmit()
	if err != nil {
		return nil, err
	}
	_ = tlsConn.SetDeadline(time.Time{})
	go c.watchControl()
	return push, nil
}

// doKeyExchange performs the OpenVPN key method 2 exchange over the TLS
// control channel and creates a fresh data channel. It is used both for the
// initial handshake and for subsequent TLS renegotiations (rekeys).
// On success, c.data is atomically replaced with the new DataChannel.
func (c *Client) doKeyExchange(ctx context.Context, tlsConn *tls.Conn) (*PushReply, error) {
	primaryCipher := c.config.Cipher
	if len(c.config.DataCiphers) > 0 {
		primaryCipher = normalizeCipher(c.config.DataCiphers[0])
	}

	clientRecord, err := NewClientKeyMethod2Record(
		InstallScriptOptionsString(c.config.Proto, primaryCipher, c.config.Auth, c.config.CompLZO),
		InstallScriptPeerInfo(primaryCipher, c.config.DataCiphers, c.config.CompLZO, c.config.PeerInfo),
		strings.TrimSpace(c.config.Username),
		c.config.Password,
	)
	if err != nil {
		return nil, err
	}
	clientBytes, err := clientRecord.MarshalClient()
	if err != nil {
		return nil, err
	}
	if _, err := tlsConn.Write(clientBytes); err != nil {
		return nil, fmt.Errorf("write key method 2 client record: %w", err)
	}
	serverRecord, err := c.readServerKeyMethod(ctx, tlsConn)
	if err != nil {
		return nil, err
	}

	// Derive keys using the maximum cipher key length (32 bytes). The actual
	// cipher is determined after the push reply, and keys are sliced to the
	// correct length at that point.
	sources := clientRecord.Sources
	sources.Server = serverRecord.Sources.Server
	keys, err := DeriveClientKeyMaterial(sources, c.control.LocalSessionID(), c.control.RemoteSessionID(), 32)
	if err != nil {
		return nil, fmt.Errorf("derive data channel keys: %w", err)
	}

	if _, err := tlsConn.Write([]byte(PushRequest + "\x00")); err != nil {
		return nil, fmt.Errorf("write push request: %w", err)
	}
	push, err := c.readPushReply(ctx, tlsConn)
	if err != nil {
		return nil, err
	}
	if push == nil {
		return nil, errors.New("openvpn push reply is empty")
	}
	c.push = push

	// Negotiate the data channel cipher based on the push reply.
	negotiatedCipher, err := c.config.NegotiateCipher(push.DataCiphers, push.Cipher)
	if err != nil {
		return nil, fmt.Errorf("negotiate data cipher: %w", err)
	}
	c.negotiatedCipher = negotiatedCipher

	// Slice the derived keys to the negotiated cipher's key length.
	cipherKeyLen := CipherKeyLength(negotiatedCipher)
	keys.SendCipherKey = keys.SendCipherKey[:cipherKeyLen]
	keys.RecvCipherKey = keys.RecvCipherKey[:cipherKeyLen]

	newData, err := NewDataChannel(keys, negotiatedCipher, c.config.Auth, push.PeerID, c.control.KeyID())
	if err != nil {
		return nil, err
	}
	c.dataLock.Lock()
	oldData := c.data
	c.data = newData
	c.dataLock.Unlock()
	_ = oldData
	c.markSend()
	c.markReceive()
	return push, nil
}

func (c *Client) WriteIPPacket(ctx context.Context, packet []byte) error {
	return c.writeDataPacket(ctx, packet, true)
}

func (c *Client) WritePing(ctx context.Context) error {
	// OpenVPN sends pings through the compression layer, so comp-lzo pings
	// carry the same framing (0xFA when not compressed) as data packets.
	return c.writeDataPacket(ctx, openVPNPingPacket, true)
}

func (c *Client) writeDataPacket(ctx context.Context, packet []byte, compress bool) error {
	if err := c.writeSem.Acquire(ctx, 1); err != nil {
		return err
	}
	defer c.writeSem.Release(1)
	// Acquire the data channel after securing the write semaphore, since a
	// rekey may swap c.data while Acquire is blocked.
	c.dataLock.RLock()
	data := c.data
	c.dataLock.RUnlock()
	if data == nil {
		return errors.New("openvpn data channel is not ready")
	}
	if compress && c.config.CompLZO == CompLzoYes {
		compressed, err := lzo1xCompressSafe(packet)
		if err != nil {
			return err
		}
		packet = compressed
	}
	encrypted, err := data.Encrypt(packet)
	if err != nil {
		return err
	}
	err = c.mux.WritePacket(ctx, encrypted)
	if err != nil {
		return err
	}
	c.markSend()
	return nil
}

func (c *Client) ReadIPPacket(ctx context.Context) ([]byte, error) {
	for {
		packet, pooled, err := c.mux.readPacketOwned(ctx, false)
		if err != nil {
			return nil, err
		}
		// Re-acquire the data channel after reading, since a rekey may have
		// swapped c.data while ReadPacket was blocked.
		c.dataLock.RLock()
		data := c.data
		c.dataLock.RUnlock()
		if data == nil {
			releasePooledPacket(packet, pooled)
			return nil, errors.New("openvpn data channel is not ready")
		}
		plain, err := data.Decrypt(packet)
		if err != nil {
			releasePooledPacket(packet, pooled)
			continue
		}
		c.markReceive()
		// OpenVPN runs pings through the compression layer: with comp-lzo the
		// peer prepends 0xFA (or compresses) before sending the 16-byte ping
		// string, and OpenVPN checks for the ping only after decompression.
		if c.config.CompLZO == CompLzoYes && len(plain) > 0 {
			plain, err = lzo1xDecompressSafe(plain)
			if err != nil {
				// OpenVPN drops packets that fail LZO decompression instead of
				// tearing down the tunnel.
				releasePooledPacket(packet, pooled)
				continue
			}
		}
		if IsPingPacket(plain) {
			releasePooledPacket(packet, pooled)
			continue
		}
		// AEAD decryption allocates a fresh plaintext buffer, so the pooled
		// input can be recycled immediately. CBC decryption (and pass-through
		// LZO) return a slice aliasing the input; detach it before recycling,
		// including the zero-length plaintext case (len==0, cap>0) whose slice
		// still references the pooled backing array.
		if pooled && data.recvAEAD == nil {
			plain = append([]byte(nil), plain...)
		}
		releasePooledPacket(packet, pooled)
		return plain, nil
	}
}

// watchControl monitors the control channel for TLS renegotiation requests
// (soft resets / rekeys). When the server initiates a rekey, the client
// performs a full TLS renegotiation followed by a new key method 2 exchange,
// then atomically swaps in a fresh DataChannel. If renegotiation fails or
// the control channel stops, the client is terminated.
func (c *Client) watchControl() {
	for {
		serverKeyID, err := c.control.waitForSoftReset(c.runCtx)
		if err != nil {
			c.cancel()
			_ = c.mux.Close()
			return
		}
		if err := c.renegotiate(serverKeyID); err != nil {
			c.cancel()
			_ = c.mux.Close()
			return
		}
	}
}

// errRenegotiateNoTLS is returned when renegotiate() is called before a TLS
// connection has been established.
var errRenegotiateNoTLS = errors.New("cannot renegotiate: tls connection not established")

// renegotiate performs a single TLS renegotiation cycle in reply to a server
// soft reset advertising serverKeyID:
// 1. Send our own soft reset at the server-advertised key epoch
// 2. Run a brand-new TLS handshake for the new key epoch
// 3. Exchange fresh key method 2 records and derive new data channel keys
// 4. Atomically replace c.data with the new DataChannel
func (c *Client) renegotiate(serverKeyID uint8) error {
	if c.getTLSConn() == nil {
		return errRenegotiateNoTLS
	}
	renegCtx, cancel := context.WithTimeout(c.runCtx, renegotiateTimeout)
	defer cancel()

	if err := c.control.SendSoftResetTo(renegCtx, serverKeyID); err != nil {
		return fmt.Errorf("send soft reset: %w", err)
	}

	tlsConfig, err := c.tlsConfig()
	if err != nil {
		return err
	}
	// OpenVPN signals a rekey with a soft reset and expects the client to
	// start a brand-new TLS session (new key state, new SSL session) by
	// sending a ClientHello. HandshakeContext on the already-completed
	// tls.Conn is a no-op in crypto/tls, so build a fresh client over a new
	// ControlConn for the new epoch and swap it in only once the rekey
	// succeeds.
	next := tls.Client(NewControlConn(c.control), tlsConfig)
	defer func() { _ = next.SetDeadline(time.Time{}) }()
	if deadline, ok := renegCtx.Deadline(); ok {
		_ = next.SetDeadline(deadline)
	}

	stopRetransmit := c.startControlRetransmit(renegCtx)
	if err := next.HandshakeContext(renegCtx); err != nil {
		stopRetransmit()
		return fmt.Errorf("tls renegotiation: %w", err)
	}

	if _, err := c.doKeyExchange(renegCtx, next); err != nil {
		stopRetransmit()
		return fmt.Errorf("rekey exchange: %w", err)
	}
	stopRetransmit()

	// Clear the renegotiation deadlines; otherwise the control channel's
	// stored read deadline leaks into the post-rekey watch loop.
	_ = next.SetDeadline(time.Time{})
	c.setTLSConn(next)
	return nil
}

// startControlRetransmit runs the reliable-layer retransmission timer while a
// UDP handshake or rekey exchange is in progress. OpenVPN retransmits
// unacknowledged control packets every tls-timeout; without this a single
// dropped datagram stalls the handshake until the context deadline. On TCP the
// stream provides reliability and no timer is started. The returned function
// stops the driver and waits for it to exit.
func (c *Client) startControlRetransmit(ctx context.Context) func() {
	if c.config == nil || c.config.Proto != ProtoUDP || c.control == nil {
		return func() {}
	}
	retransmitCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(ControlRetransmitDelay)
		defer ticker.Stop()
		for {
			select {
			case <-retransmitCtx.Done():
				return
			case <-ticker.C:
				// A failed datagram write is retried on the next tick; the
				// handshake context or stop ends the driver.
				_ = c.control.RetransmitPending(retransmitCtx)
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func (c *Client) setTLSConn(conn *tls.Conn) {
	c.tlsLock.Lock()
	c.tlsConn = conn
	c.tlsLock.Unlock()
}

func (c *Client) getTLSConn() *tls.Conn {
	c.tlsLock.Lock()
	defer c.tlsLock.Unlock()
	return c.tlsConn
}

func (c *Client) SinceSend() time.Duration {
	return time.Duration(int64(time.Since(start)) - c.lastSendNano.Load())
}

func (c *Client) SinceReceive() time.Duration {
	return time.Duration(int64(time.Since(start)) - c.lastReceiveNano.Load())
}

func (c *Client) markSend() {
	c.lastSendNano.Store(int64(time.Since(start)))
}

func (c *Client) markReceive() {
	c.lastReceiveNano.Store(int64(time.Since(start)))
}

// The absolute value doesn't matter, but it should be in the past,
// so that every timestamp obtained with Now() is non-zero,
// even on systems with low timer resolutions (e.g. Windows).
var start = time.Now().Add(-time.Hour)

func (c *Client) Close() error {
	if c.cancel != nil {
		c.cancel()
	}
	if tlsConn := c.getTLSConn(); tlsConn != nil {
		_ = tlsConn.Close()
	}
	if c.mux != nil {
		return c.mux.Close()
	}
	return nil
}

func (c *Client) waitServerReset(ctx context.Context) error {
	retransmits := 0
	for {
		readCtx := ctx
		cancel := func() {}
		if c.config.Proto == ProtoUDP {
			readCtx, cancel = context.WithTimeout(ctx, ControlRetransmitDelay)
		}
		packet, err := c.control.Read(readCtx)
		cancel()
		if err != nil {
			if c.config.Proto == ProtoUDP && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				if err := c.control.RetransmitPending(ctx); err != nil {
					return fmt.Errorf("retransmit hard reset: %w", err)
				}
				retransmits++
				continue
			}
			return fmt.Errorf("read hard reset response after %d retransmits: %w", retransmits, err)
		}
		switch packet.Opcode {
		case PControlHardResetServerV2:
			return c.control.SendAck(ctx)
		case PControlHardResetServerV1:
			return fmt.Errorf("openvpn server replied with unsupported key method 1 reset")
		}
	}
}

func (c *Client) readServerKeyMethod(ctx context.Context, tlsConn *tls.Conn) (*KeyMethod2Record, error) {
	var buf []byte
	tmp := make([]byte, 4096)
	for {
		if deadline, ok := ctx.Deadline(); ok {
			_ = tlsConn.SetReadDeadline(deadline)
		}
		n, err := tlsConn.Read(tmp)
		if err != nil {
			return nil, fmt.Errorf("read key method 2 server record: %w", err)
		}
		if len(buf)+n > maxControlPayloadSize {
			return nil, fmt.Errorf("read key method 2 server record: control payload exceeds %d bytes", maxControlPayloadSize)
		}
		buf = append(buf, tmp[:n]...)
		record, err := ParseServerKeyMethod2Record(buf)
		if err == nil {
			return record, nil
		}
		if !strings.Contains(err.Error(), "truncated") && !errors.Is(err, ioStringEOF) && !errors.Is(err, errKeyMethodTruncated) {
			return nil, err
		}
	}
}

func (c *Client) readPushReply(ctx context.Context, tlsConn *tls.Conn) (*PushReply, error) {
	var buf []byte
	tmp := make([]byte, 4096)
	for {
		if deadline, ok := ctx.Deadline(); ok {
			_ = tlsConn.SetReadDeadline(deadline)
		}
		n, err := tlsConn.Read(tmp)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil, fmt.Errorf("read push reply: %w: truncated control message %q", err, buf)
			}
			return nil, fmt.Errorf("read push reply: %w", err)
		}
		if len(buf)+n > maxControlPayloadSize {
			return nil, fmt.Errorf("read push reply: control payload exceeds %d bytes", maxControlPayloadSize)
		}
		buf = append(buf, tmp[:n]...)
		// OpenVPN control messages are NUL-terminated strings. Once the
		// terminator is present the message is complete: either it is a valid
		// PUSH_REPLY or an OpenVPN status/error string such as AUTH_FAILED,
		// RESTART or EXIT, which must be reported instead of ignored.
		if idx := bytes.IndexByte(buf, 0); idx >= 0 {
			reply, err := ParsePushReply(string(buf[:idx]))
			if err != nil {
				return nil, fmt.Errorf("read push reply: %w", err)
			}
			return reply, nil
		}
	}
}

func (c *Client) tlsConfig() (*tls.Config, error) {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(c.config.CA) {
		return nil, errors.New("parse openvpn ca certificate")
	}
	verify := func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("openvpn server did not provide certificate")
		}
		intermediates := x509.NewCertPool()
		for _, cert := range cs.PeerCertificates[1:] {
			intermediates.AddCert(cert)
		}
		_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{
			Roots:         roots,
			Intermediates: intermediates,
			KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		})
		return err
	}
	cfg := &tls.Config{
		InsecureSkipVerify: true,
		VerifyConnection:   verify,
		// Allow the server to initiate TLS renegotiation (rekey). OpenVPN
		// servers rekey the control channel at regular intervals (default 1h).
		Renegotiation: tls.RenegotiateFreelyAsClient,
	}
	certPEM := bytes.TrimSpace(c.config.Cert)
	keyPEM := bytes.TrimSpace(c.config.Key)
	if len(certPEM) > 0 && len(keyPEM) > 0 {
		cert, err := tls.X509KeyPair(c.config.Cert, c.config.Key)
		if err != nil {
			return nil, fmt.Errorf("parse client certificate/key: %w", err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	return cfg, nil
}

var _ net.Conn = (*ControlConn)(nil)
