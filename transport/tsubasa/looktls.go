//go:build !no_tsubasa

package tsubasa

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
)

// TLS 1.3 ClientHello/ServerHello shapes used by the Tsubasa looks. The
// handshake carried in them is this package's hybrid handshake, not TLS: these
// messages only give the first flight and the answer the form of a browser's.

const (
	tlsExtServerName           = 0
	tlsExtSupportedGroups      = 10
	tlsExtSignatureAlgorithms  = 13
	tlsExtALPN                 = 16
	tlsExtSupportedVersions    = 43
	tlsExtPSKExchangeModes     = 45
	tlsExtKeyShare             = 51
	tlsExtQUICTransportParams  = 57
	tlsExtEncryptedClientHello = 0xfe0d

	tlsGroupX25519         = 0x001d
	tlsGroupX25519MLKEM768 = 0x11ec

	tlsVersion12 = 0x0303
	tlsVersion13 = 0x0304

	tlsSuiteAES128GCM = 0x1301
	tlsSuiteAES256GCM = 0x1302
	tlsSuiteChaCha20  = 0x1303

	echNonceLen   = 12
	hybridShareSz = 1216 // ML-KEM-768 encapsulation key + X25519 public key
	hybridReplySz = 1120 // ML-KEM-768 ciphertext + X25519 public key
	kemKeyLen     = 1184
	kemCipherLen  = 1088
)

var hrrRandom = [32]byte{
	0xcf, 0x21, 0xad, 0x74, 0xe5, 0x9a, 0x61, 0x11, 0xbe, 0x1d, 0x8c, 0x02, 0x1e, 0x65, 0xb8, 0x91,
	0xc2, 0xa2, 0x11, 0x16, 0x7a, 0xbb, 0x8c, 0x5e, 0x07, 0x9e, 0x09, 0xe2, 0xc8, 0xa8, 0x33, 0x9c,
}

func isGREASE(v uint16) bool {
	return v&0x0f0f == 0x0a0a && v>>8 == v&0xff
}

// randomGREASE returns a fresh RFC 8701 reserved value.
func randomGREASE() (uint16, error) {
	var b [1]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0, err
	}
	v := uint16(b[0]&0x0f)<<4 | 0x0a
	return v<<8 | v, nil
}

func appendU16(b []byte, v uint16) []byte { return binary.BigEndian.AppendUint16(b, v) }

func appendVec8(b, v []byte) []byte {
	b = append(b, byte(len(v)))
	return append(b, v...)
}

func appendVec16(b, v []byte) []byte {
	b = binary.BigEndian.AppendUint16(b, uint16(len(v)))
	return append(b, v...)
}

func appendTLSHelloExt(b []byte, typ uint16, body []byte) []byte {
	b = binary.BigEndian.AppendUint16(b, typ)
	return appendVec16(b, body)
}

func buildSNI(name string) []byte {
	entry := append([]byte{0}, appendVec16(nil, []byte(name))...)
	return appendVec16(nil, entry)
}

func buildKeyShareEntry(group uint16, key []byte) []byte {
	b := binary.BigEndian.AppendUint16(nil, group)
	return appendVec16(b, key)
}

// buildECHBody encodes the outer encrypted_client_hello extension body.
func buildECHBody(configID byte, encKey, payload []byte) []byte {
	b := []byte{0} // outer
	b = appendU16(b, 0x0001)
	b = appendU16(b, 0x0001)
	b = append(b, configID)
	b = appendVec16(b, encKey)
	return appendVec16(b, payload)
}

func parseECHBody(b []byte) ([]byte, error) {
	if len(b) < 1+2+2+1+2+2 || b[0] != 0 {
		return nil, errors.New("tsubasa: malformed encrypted_client_hello")
	}
	p := 1 + 2 + 2 + 1
	encLen := int(binary.BigEndian.Uint16(b[p:]))
	p += 2
	if p+encLen+2 > len(b) {
		return nil, errors.New("tsubasa: malformed encrypted_client_hello")
	}
	p += encLen
	payLen := int(binary.BigEndian.Uint16(b[p:]))
	p += 2
	if p+payLen != len(b) {
		return nil, errors.New("tsubasa: malformed encrypted_client_hello payload")
	}
	return b[p : p+payLen], nil
}

// buildQUICTransportParams returns a browser-like set of QUIC transport
// parameters. The server does not interpret them; they are part of the look.
func buildQUICTransportParams() []byte {
	var b []byte
	put := func(id uint64, val []byte) {
		b = binary.AppendUvarint(b, id)
		b = binary.AppendUvarint(b, uint64(len(val)))
		b = append(b, val...)
	}
	put(0x01, []byte{0x80, 0x00, 0x75, 0x30}) // max_idle_timeout 30s
	put(0x03, []byte{0x45, 0xc0})             // max_udp_payload_size 1472
	put(0x04, []byte{0x80, 0xf0, 0x00, 0x00}) // initial_max_data 15 MiB
	put(0x05, []byte{0x80, 0x60, 0x00, 0x00})
	put(0x06, []byte{0x80, 0x60, 0x00, 0x00})
	put(0x07, []byte{0x80, 0x60, 0x00, 0x00})
	put(0x08, []byte{0x40, 0x64})
	put(0x09, []byte{0x40, 0x67})
	put(0x0f, nil)
	put(0x20, []byte{0x80, 0x01, 0x00, 0x00})
	put(0x3128, []byte("ORIG"))
	vi := binary.BigEndian.AppendUint32(nil, 1)
	vi = binary.BigEndian.AppendUint32(vi, 1)
	b = binary.AppendUvarint(b, 0x11)
	b = binary.AppendUvarint(b, uint64(len(vi)))
	b = append(b, vi...)
	return b
}

type lookClientHello struct {
	raw             []byte
	sessionID       []byte
	offeredSuites   []uint16
	offeredGroups   []uint16
	offeredExts     map[uint16]bool
	offersTLS13     bool
	offersHybridKey bool
}

// buildLookClientHello assembles a browser-like TLS 1.3 ClientHello carrying
// the hybrid key share and ECH payload. For QUIC, sessionID is empty and
// quicParams is included; for the TLS look over fake-TCP, sessionID is 32
// bytes and quicParams is nil.
func buildLookClientHello(sessionID []byte, serverName string, hybridKey, x25519Key, echPayload, quicParams []byte) (*lookClientHello, error) {
	if len(hybridKey) != hybridShareSz || len(x25519Key) != 32 || !bytes.Equal(hybridKey[kemKeyLen:], x25519Key) {
		return nil, errors.New("tsubasa: invalid hybrid key shares")
	}
	if len(sessionID) != 0 && len(sessionID) != 32 {
		return nil, errors.New("tsubasa: invalid session id length")
	}
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, err
	}
	grease1, err := randomGREASE()
	if err != nil {
		return nil, err
	}
	grease2, err := randomGREASE()
	if err != nil {
		return nil, err
	}
	for grease2 == grease1 {
		grease2, _ = randomGREASE()
	}
	cipherSuites := []uint16{grease1, tlsSuiteAES128GCM, tlsSuiteAES256GCM, tlsSuiteChaCha20}
	var suites []byte
	for _, s := range cipherSuites {
		suites = appendU16(suites, s)
	}

	// Group list including GREASE, the hybrid group and X25519.
	var groups []byte
	for _, g := range []uint16{grease2, tlsGroupX25519MLKEM768, tlsGroupX25519, 0x0017, 0x0018} {
		groups = appendU16(groups, g)
	}

	var shareList []byte
	shareList = append(shareList, buildKeyShareEntry(grease2, []byte{0})...)
	shareList = append(shareList, buildKeyShareEntry(tlsGroupX25519MLKEM768, hybridKey)...)
	shareList = append(shareList, buildKeyShareEntry(tlsGroupX25519, x25519Key)...)

	var versions []byte
	versions = appendU16(versions, grease2)
	versions = appendU16(versions, tlsVersion13)
	versions = appendU16(versions, tlsVersion12)
	versionsBody := append([]byte{byte(len(versions))}, versions...)

	var sigAlgs []byte
	for _, v := range []uint16{0x0403, 0x0804, 0x0401, 0x0503, 0x0805, 0x0501, 0x0806, 0x0601} {
		sigAlgs = appendU16(sigAlgs, v)
	}

	alpn := "h3"
	if quicParams == nil {
		alpn = "http/1.1"
	}
	var alpnList []byte
	alpnList = append(alpnList, byte(len(alpn)))
	alpnList = append(alpnList, alpn...)

	var exts []byte
	// Chrome places GREASE extensions at the ends; the rest is a plausible
	// TLS 1.3 browser list.
	exts = appendTLSHelloExt(exts, grease1, nil)
	exts = appendTLSHelloExt(exts, tlsExtServerName, buildSNI(serverName))
	exts = appendTLSHelloExt(exts, tlsExtSupportedGroups, appendVec16(nil, groups))
	exts = appendTLSHelloExt(exts, tlsExtSignatureAlgorithms, appendVec16(nil, sigAlgs))
	exts = appendTLSHelloExt(exts, tlsExtALPN, appendVec16(nil, alpnList))
	exts = appendTLSHelloExt(exts, tlsExtSupportedVersions, versionsBody)
	exts = appendTLSHelloExt(exts, tlsExtPSKExchangeModes, []byte{1, 1})
	exts = appendTLSHelloExt(exts, tlsExtKeyShare, appendVec16(nil, shareList))
	if quicParams != nil {
		exts = appendTLSHelloExt(exts, tlsExtQUICTransportParams, quicParams)
	}
	exts = appendTLSHelloExt(exts, tlsExtEncryptedClientHello, echPayload)
	exts = appendTLSHelloExt(exts, grease2^0x1010, nil)

	var body []byte
	body = appendU16(body, tlsVersion12)
	body = append(body, random[:]...)
	body = appendVec8(body, sessionID)
	body = appendVec16(body, suites)
	body = append(body, 1, 0) // legacy compression: null
	body = appendVec16(body, exts)
	raw := []byte{1, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}
	raw = append(raw, body...)

	ch := &lookClientHello{
		raw: raw, sessionID: append([]byte(nil), sessionID...),
		offeredSuites: cipherSuites,
		offeredGroups: []uint16{tlsGroupX25519MLKEM768, tlsGroupX25519, 0x0017, 0x0018},
		offeredExts:   map[uint16]bool{grease1: true, tlsExtServerName: true, tlsExtSupportedGroups: true, tlsExtSignatureAlgorithms: true, tlsExtALPN: true, tlsExtSupportedVersions: true, tlsExtPSKExchangeModes: true, tlsExtKeyShare: true, tlsExtEncryptedClientHello: true, grease2 ^ 0x1010: true},
		offersTLS13:   true, offersHybridKey: true,
	}
	if quicParams != nil {
		ch.offeredExts[tlsExtQUICTransportParams] = true
	}
	return ch, nil
}

// parseLookServerHello validates a TLS 1.3 ServerHello against the
// ClientHello and returns the selected cipher suite and hybrid key share
// (ML-KEM ciphertext || server X25519 public key).
func parseLookServerHello(raw []byte, ch *lookClientHello) (suite uint16, keyShare []byte, err error) {
	if len(raw) < 4 || raw[0] != 2 {
		return 0, nil, errors.New("tsubasa: malformed ServerHello")
	}
	n := int(raw[1])<<16 | int(raw[2])<<8 | int(raw[3])
	if n > len(raw)-4 {
		return 0, nil, errors.New("tsubasa: truncated ServerHello")
	}
	b := raw[4 : 4+n]
	p := 0
	take := func(k int) ([]byte, error) {
		if k < 0 || p+k > len(b) {
			return nil, errors.New("tsubasa: truncated ServerHello")
		}
		v := b[p : p+k]
		p += k
		return v, nil
	}
	ver, err := take(2)
	if err != nil || binary.BigEndian.Uint16(ver) != tlsVersion12 {
		return 0, nil, errors.New("tsubasa: bad ServerHello legacy version")
	}
	random, err := take(32)
	if err != nil || bytes.Equal(random, hrrRandom[:]) {
		return 0, nil, errors.New("tsubasa: unsupported HelloRetryRequest")
	}
	sidLenB, err := take(1)
	if err != nil {
		return 0, nil, err
	}
	sid, err := take(int(sidLenB[0]))
	if err != nil || !bytes.Equal(sid, ch.sessionID) {
		return 0, nil, errors.New("tsubasa: ServerHello did not echo the session id")
	}
	suiteB, err := take(2)
	if err != nil {
		return 0, nil, err
	}
	suite = binary.BigEndian.Uint16(suiteB)
	if !slices.Contains(ch.offeredSuites, suite) {
		return 0, nil, fmt.Errorf("tsubasa: ServerHello chose unoffered suite %#04x", suite)
	}
	comp, err := take(1)
	if err != nil || comp[0] != 0 {
		return 0, nil, errors.New("tsubasa: invalid ServerHello compression")
	}
	extLenB, err := take(2)
	if err != nil {
		return 0, nil, err
	}
	extLen := int(binary.BigEndian.Uint16(extLenB))
	extBytes, err := take(extLen)
	if err != nil || p != len(b) {
		return 0, nil, errors.New("tsubasa: malformed ServerHello extensions")
	}
	seen := map[uint16]bool{}
	var selectedVersion uint16
	var group uint16
	for len(extBytes) > 0 {
		if len(extBytes) < 4 {
			return 0, nil, errors.New("tsubasa: malformed ServerHello extension")
		}
		typ := binary.BigEndian.Uint16(extBytes[:2])
		l := int(binary.BigEndian.Uint16(extBytes[2:4]))
		if 4+l > len(extBytes) {
			return 0, nil, errors.New("tsubasa: truncated ServerHello extension")
		}
		data := extBytes[4 : 4+l]
		extBytes = extBytes[4+l:]
		if seen[typ] || !ch.offeredExts[typ] {
			return 0, nil, errors.New("tsubasa: unexpected or duplicate ServerHello extension")
		}
		seen[typ] = true
		switch typ {
		case tlsExtSupportedVersions:
			if len(data) != 2 {
				return 0, nil, errors.New("tsubasa: malformed selected version")
			}
			selectedVersion = binary.BigEndian.Uint16(data)
		case tlsExtKeyShare:
			if len(data) < 4 {
				return 0, nil, errors.New("tsubasa: malformed ServerHello key share")
			}
			group = binary.BigEndian.Uint16(data[:2])
			kl := int(binary.BigEndian.Uint16(data[2:4]))
			if 4+kl != len(data) {
				return 0, nil, errors.New("tsubasa: malformed ServerHello key share length")
			}
			if group != tlsGroupX25519MLKEM768 || kl != hybridReplySz {
				return 0, nil, fmt.Errorf("tsubasa: unexpected ServerHello key share group %#04x len %d", group, kl)
			}
			keyShare = append([]byte(nil), data[4:]...)
		}
	}
	if selectedVersion != tlsVersion13 || !ch.offersTLS13 {
		return 0, nil, errors.New("tsubasa: ServerHello did not select TLS 1.3")
	}
	if !slices.Contains(ch.offeredGroups, group) || keyShare == nil {
		return 0, nil, errors.New("tsubasa: ServerHello has no hybrid key share")
	}
	return suite, keyShare, nil
}

// parseClientHelloHeader returns the total TLS handshake message length from
// its first four bytes, or 0 if more bytes are needed.
func tlsHandshakeMessageLen(b []byte) int {
	if len(b) < 4 {
		return 0
	}
	return 4 + (int(b[1])<<16 | int(b[2])<<8 | int(b[3]))
}
