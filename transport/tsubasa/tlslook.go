//go:build !no_tsubasa

package tsubasa

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"time"

	N "github.com/Miku0139oao/aster-core/common/net"

	"golang.org/x/crypto/hkdf"
)

// TLS look over fake-TCP (protocol section 9): the hybrid handshake is carried
// as a browser's TLS 1.3 records split into 1400-byte segments; after the
// handshake every segment is an application-data record holding one data
// packet, masked under the TLS-record header-protection key.

const (
	tlsLookSegment  = 1400
	tlsRecHandshake = 22
	tlsRecAppData   = 23
)

func appendTLSRecord(dst []byte, contentType byte, legacyVersion uint16, body []byte) []byte {
	var head [5]byte
	head[0] = contentType
	binary.BigEndian.PutUint16(head[1:3], legacyVersion)
	binary.BigEndian.PutUint16(head[3:5], uint16(len(body)))
	dst = append(dst, head[:]...)
	return append(dst, body...)
}

type tlsLookHandshake struct {
	psk       []byte
	hello     *lookClientHello
	hybrid    *hybridInitiator
	x25519Pub []byte
	segments  [][]byte
}

func startTLSLookHandshake(psk []byte, serverName string, path *pathJoin, announce uint64) (*tlsLookHandshake, error) {
	hi, err := newHybridInitiator(psk, announce, path)
	if err != nil {
		return nil, err
	}
	const payloadLen = 176
	nonce, sealed, err := hi.init(payloadLen - echNonceLen)
	if err != nil {
		return nil, err
	}
	payload := append(append([]byte(nil), nonce...), sealed...)
	var encKey [32]byte
	var cfgID [1]byte
	sessionID := make([]byte, 32)
	if _, err := rand.Read(encKey[:]); err != nil {
		return nil, err
	}
	if _, err := rand.Read(cfgID[:]); err != nil {
		return nil, err
	}
	if _, err := rand.Read(sessionID); err != nil {
		return nil, err
	}
	echPayload := echOuterBody(cfgID[0], encKey[:], payload)
	hybridKey := append(append([]byte(nil), hi.ek...), hi.x25519.PublicKey().Bytes()...)
	ch, err := buildLookClientHello(sessionID, serverName, hybridKey, hi.x25519.PublicKey().Bytes(), echPayload, nil)
	if err != nil {
		return nil, err
	}
	record := appendTLSRecord(nil, tlsRecHandshake, 0x0301, ch.raw)
	h := &tlsLookHandshake{psk: psk, hello: ch, hybrid: hi, x25519Pub: hi.x25519.PublicKey().Bytes()}
	for off := 0; off < len(record); off += tlsLookSegment {
		end := min(off+tlsLookSegment, len(record))
		h.segments = append(h.segments, record[off:end])
	}
	return h, nil
}

// receive consumes one segment (or a coalesced run) of the server's answer.
func (h *tlsLookHandshake) receive(seg []byte) (*sessionKeys, error) {
	if len(seg) < 5 || seg[0] != tlsRecHandshake || seg[1] != 3 {
		return nil, nil
	}
	recLen := int(binary.BigEndian.Uint16(seg[3:5]))
	if recLen == 0 || 5+recLen > len(seg) {
		return nil, nil
	}
	body := seg[5 : 5+recLen]
	rest := seg[5+recLen:]
	_, keyShare, err := parseLookServerHello(body, h.hello)
	if err != nil || len(keyShare) != kemCipherLen+32 {
		return nil, nil
	}
	ct, ephS := keyShare[:kemCipherLen], keyShare[kemCipherLen:]
	for len(rest) >= 5 {
		typ := rest[0]
		if rest[1] != 3 {
			return nil, nil
		}
		sz := int(binary.BigEndian.Uint16(rest[3:5]))
		if sz == 0 {
			return nil, nil
		}
		avail := len(rest) - 5
		take := sz
		if take > avail {
			take = avail
		}
		rbody := rest[5 : 5+take]
		if typ == tlsRecAppData && len(rbody) >= echNonceLen+28 {
			sess, _, err := h.hybrid.finish(ephS, ct, rbody[:echNonceLen], rbody[echNonceLen:])
			if err == nil {
				return sess, nil
			}
			if !errors.Is(err, errHybridAuth) {
				// The reply authenticated but the server rejected the session
				// (no streams, version mismatch, ...): retrying cannot succeed.
				return nil, err
			}
		}
		if take < sz {
			break
		}
		rest = rest[5+take:]
	}
	return nil, nil
}

func lookTLSHandshakeCaps(ctx context.Context, conn net.Conn, psk []byte, serverName string, path *pathJoin, announce uint64) (_ *sessionKeys, _ *lookTLSState, err error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	defer N.SetupContextForConn(ctx, conn)(&err)
	state, err := startTLSLookHandshake(psk, serverName, path, announce)
	if err != nil {
		return nil, nil, err
	}
	buf := make([]byte, 65535)
	wait := 300 * time.Millisecond
	for {
		for _, seg := range state.segments {
			if _, err := conn.Write(seg); err != nil {
				return nil, nil, err
			}
		}
		deadline := time.Now().Add(wait)
		if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
			deadline = d
		}
		if err := conn.SetReadDeadline(deadline); err != nil {
			return nil, nil, err
		}
		for {
			n, readErr := conn.Read(buf)
			if readErr != nil {
				if ne, ok := readErr.(net.Error); ok && ne.Timeout() {
					break
				}
				if ctx.Err() != nil {
					return nil, nil, ctx.Err()
				}
				return nil, nil, readErr
			}
			sess, err := state.receive(buf[:n])
			if err != nil {
				return nil, nil, err
			}
			if sess != nil {
				_ = conn.SetReadDeadline(time.Time{})
				look, err := newLookTLSState(psk, sess.id)
				if err != nil {
					return nil, nil, err
				}
				return sess, look, nil
			}
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		wait *= 2
		if wait > 5*time.Second {
			wait = 5 * time.Second
		}
	}
}

type lookTLSState struct {
	hpBlock cipher.Block
}

func newLookTLSState(psk []byte, _ uint32) (*lookTLSState, error) {
	key := make([]byte, 16)
	if _, err := io.ReadFull(hkdf.Expand(sha256.New, psk, []byte("tsubasa tls record hp v1")), key); err != nil {
		return nil, err
	}
	hp, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return &lookTLSState{hpBlock: hp}, nil
}

func (l *lookTLSState) wrapClient(pkt []byte) ([]byte, error) {
	if len(pkt) < 12+16 {
		return nil, errors.New("tsubasa: short session packet for TLS look")
	}
	var mask [16]byte
	l.hpBlock.Encrypt(mask[:], pkt[12:28])
	out := make([]byte, 5+len(pkt))
	out[0], out[1], out[2] = 0x17, 3, 3
	binary.BigEndian.PutUint16(out[3:5], uint16(len(pkt)))
	for i := 0; i < 12; i++ {
		out[5+i] = pkt[i] ^ mask[i]
	}
	copy(out[17:], pkt[12:])
	return out, nil
}

func (l *lookTLSState) unwrapServer(wire []byte) ([]byte, error) {
	if len(wire) < 5+12+16 || wire[0] != 0x17 || wire[1] != 3 || wire[2] != 3 {
		return nil, errors.New("tsubasa: not a TLS look record")
	}
	n := int(binary.BigEndian.Uint16(wire[3:5]))
	if n < 12+16 || 5+n > len(wire) {
		return nil, errors.New("tsubasa: malformed TLS look record")
	}
	body := wire[5 : 5+n]
	var mask [16]byte
	l.hpBlock.Encrypt(mask[:], body[12:28])
	pkt := make([]byte, len(body))
	for i := 0; i < 12; i++ {
		pkt[i] = body[i] ^ mask[i]
	}
	copy(pkt[12:], body[12:])
	return pkt, nil
}
