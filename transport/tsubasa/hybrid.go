//go:build !no_tsubasa

package tsubasa

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/metacubex/mlkem"
	"golang.org/x/crypto/hkdf"
)

// Hybrid handshake used by the QUIC and TLS looks (protocol section 8.1).
// Both the X25519 and ML-KEM-768 keys cross in the first flight, so the
// post-quantum session keys are ready after one round trip.

const (
	hybridLabel = "tsubasa-hybrid-v1|"

	fieldEnd      = 0
	fieldVersions = 1
	fieldCaps     = 2
	fieldPath     = 3
	fieldHere     = 4

	capPQ       = 1 << 0
	capCarry    = 1 << 5
	capHops     = 1 << 6
	capBack     = 1 << 12
	cap312      = 1 << 15
	hybridMinIn = 8 + 16 + 16 // timestamp | fields | AEAD tag (only the smallest room needed)
)

type pathJoin struct {
	sid  uint32
	path byte
	back bool
}

type hybridInitiator struct {
	psk    []byte
	x25519 *ecdh.PrivateKey
	mlkem  *mlkem.DecapsulationKey768
	ek     []byte
	path   *pathJoin
	caps   uint64
	gone   bool
	here   *byte
}

func newHybridInitiator(psk []byte, caps uint64, path *pathJoin) (*hybridInitiator, error) {
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	dk, err := mlkem.GenerateKey768()
	if err != nil {
		return nil, err
	}
	return &hybridInitiator{
		psk: psk, x25519: priv, mlkem: dk,
		ek: dk.EncapsulationKey().Bytes(), caps: caps, path: path,
	}, nil
}

func appendField(b []byte, typ byte, value []byte) []byte {
	b = append(b, typ, byte(len(value)))
	return append(b, value...)
}

func hybridFields(caps uint64, path *pathJoin) []byte {
	var b []byte
	b = appendField(b, fieldVersions, []byte{wireVersion, wireVersion})
	var capBytes [8]byte
	binary.LittleEndian.PutUint64(capBytes[:], caps)
	b = appendField(b, fieldCaps, capBytes[:])
	if path != nil {
		p := make([]byte, 5, 6)
		binary.BigEndian.PutUint32(p, path.sid)
		p[4] = path.path
		if path.back {
			p = append(p, 1)
		}
		b = appendField(b, fieldPath, p)
	}
	return b
}

// init builds the sealed hybrid init. sealedLen is the ciphertext length
// (including the AEAD tag), not including the 12-byte nonce.
func (h *hybridInitiator) init(sealedLen int) (nonce, sealed []byte, err error) {
	if sealedLen < hybridMinIn {
		return nil, nil, errors.New("tsubasa: hybrid init room too small")
	}
	ephC := h.x25519.PublicKey().Bytes()
	aead, err := packetAEAD(h.psk, "tsubasa-handshake-v1|"+hybridLabel+"init|", ephC)
	if err != nil {
		return nil, nil, err
	}
	nonce = make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, err
	}
	pt := make([]byte, sealedLen-aead.Overhead())
	binary.BigEndian.PutUint64(pt, uint64(time.Now().Unix()))
	fields := hybridFields(h.caps, h.path)
	copy(pt[8:], fields)
	aad := make([]byte, 0, len(ephC)+len(h.ek))
	aad = append(aad, ephC...)
	aad = append(aad, h.ek...)
	return nonce, aead.Seal(nil, nonce, pt, aad), nil
}

type hybridReplyFields struct {
	sid      uint32
	caps     uint64
	versions []byte
	here     *byte
}

func parseHybridResponse(pt []byte) (hybridReplyFields, error) {
	var out hybridReplyFields
	if len(pt) < 12 {
		return out, errors.New("tsubasa: malformed hybrid handshake response")
	}
	now := time.Now().Unix()
	if ts := int64(binary.BigEndian.Uint64(pt[:8])); ts < now-120 || ts > now+120 {
		return out, fmt.Errorf("tsubasa: stale hybrid handshake timestamp %d", ts)
	}
	out.sid = binary.BigEndian.Uint32(pt[8:12])
	fields := pt[12:]
	for len(fields) >= 2 && fields[0] != fieldEnd {
		l := int(fields[1])
		if 2+l > len(fields) {
			return out, errors.New("tsubasa: malformed hybrid handshake fields")
		}
		v := fields[2 : 2+l]
		switch fields[0] {
		case fieldVersions:
			out.versions = append([]byte(nil), v...)
		case fieldCaps:
			var raw [8]byte
			copy(raw[:], v)
			out.caps = binary.LittleEndian.Uint64(raw[:])
		case fieldHere:
			if len(v) != 1 {
				return out, errors.New("tsubasa: malformed hybrid here field")
			}
			here := v[0]
			out.here = &here
		}
		fields = fields[2+l:]
	}
	return out, nil
}

// finish checks the responder's hybrid reply and derives the post-quantum
// session keys. It returns the fields as well as the session so callers can
// inspect the path-join "here" field.
func (h *hybridInitiator) finish(ephS, ct, nonce, sealed []byte) (*sessionKeys, hybridReplyFields, error) {
	var fields hybridReplyFields
	if len(ephS) != 32 || len(ct) != mlkem.CiphertextSize768 || len(nonce) != 12 || len(sealed) < 28 {
		return nil, fields, errors.New("tsubasa: invalid hybrid reply lengths")
	}
	ephC := h.x25519.PublicKey().Bytes()
	aead, err := packetAEAD(h.psk, "tsubasa-handshake-v1|"+hybridLabel+"reply|", append(append([]byte(nil), ephC...), ephS...))
	if err != nil {
		return nil, fields, err
	}
	aad := append(append([]byte(nil), ephS...), ct...)
	pt, err := aead.Open(nil, nonce, sealed, aad)
	if err != nil {
		return nil, fields, errors.New("tsubasa: hybrid handshake authentication failed")
	}
	fields, err = parseHybridResponse(pt)
	if err != nil {
		return nil, fields, err
	}
	if fields.sid == 0 {
		if len(fields.versions) == 2 {
			return nil, fields, fmt.Errorf("tsubasa: incompatible server versions %d-%d, expected v2", fields.versions[0], fields.versions[1])
		}
		return nil, fields, errors.New("tsubasa: invalid hybrid session id")
	}
	if len(fields.versions) != 1 || fields.versions[0] != wireVersion {
		return nil, fields, errors.New("tsubasa: server selected an invalid protocol version")
	}
	if fields.here != nil {
		h.here = fields.here
		if *fields.here == 0 && h.path != nil && h.path.back {
			h.gone = true
		}
	}
	peer, err := ecdh.X25519().NewPublicKey(ephS)
	if err != nil {
		return nil, fields, err
	}
	dh, err := h.x25519.ECDH(peer)
	if err != nil {
		return nil, fields, err
	}
	shared, err := h.mlkem.Decapsulate(ct)
	if err != nil {
		return nil, fields, errors.New("tsubasa: hybrid KEM decapsulation failed")
	}

	// The base keys and chain are those of the classic handshake, with the
	// post-quantum capability forced into the negotiated set.
	caps := (h.caps | capPQ) & (fields.caps | capPQ)
	if h.caps&capStreams != 0 && caps&capStreams == 0 {
		return nil, fields, errNoStreams
	}
	prk := hkdf.Extract(sha256.New, dh, h.psk)
	transcript := append(append([]byte(nil), ephC...), ephS...)
	transcript = append(transcript, wireVersion)
	c2s, err := expandKeyBytes(prk, "tsubasa key c2s v0|", transcript)
	if err != nil {
		return nil, fields, err
	}
	s2c, err := expandKeyBytes(prk, "tsubasa key s2c v0|", transcript)
	if err != nil {
		return nil, fields, err
	}
	// silence unused: the first-phase keys are never sent under for a hybrid
	// session (the server keeps neither); deriving them above keeps parity with
	// the reference's transcript construction.
	_ = c2s
	_ = s2c
	chainInfo := append(append([]byte(nil), transcript...), make([]byte, 8)...)
	binary.LittleEndian.PutUint64(chainInfo[len(transcript):], caps)
	chain, err := expandKeyBytes(prk, "tsubasa chain v1|", chainInfo)
	if err != nil {
		return nil, fields, err
	}
	prk2 := hkdf.Extract(sha256.New, shared, chain)
	digest := sha256.Sum256(append(append([]byte(hybridLabel), h.ek...), ct...))
	sendKey, err := expandKeyBytes(prk2, "tsubasa key c2s pq v1|", digest[:])
	if err != nil {
		return nil, fields, err
	}
	recvKey, err := expandKeyBytes(prk2, "tsubasa key s2c pq v1|", digest[:])
	if err != nil {
		return nil, fields, err
	}
	sendBlock, err := aes.NewCipher(sendKey)
	if err != nil {
		return nil, fields, err
	}
	recvBlock, err := aes.NewCipher(recvKey)
	if err != nil {
		return nil, fields, err
	}
	send, err := cipher.NewGCM(sendBlock)
	if err != nil {
		return nil, fields, err
	}
	recv, err := cipher.NewGCM(recvBlock)
	if err != nil {
		return nil, fields, err
	}
	s := &sessionKeys{
		id:        fields.sid,
		caps:      caps,
		send:      send,
		recv:      recv,
		datagrams: caps&capDatagrams != 0,
		phase:     phaseBit,
	}
	// Keep the negotiated capabilities with the initiator for path joins and
	// tests; they are not needed after the session is created.
	h.caps = caps
	return s, fields, nil
}

func expandKeyBytes(prk []byte, label string, transcript []byte) ([]byte, error) {
	key := make([]byte, 32)
	_, err := io.ReadFull(hkdf.Expand(sha256.New, prk, append([]byte(label), transcript...)), key)
	return key, err
}
