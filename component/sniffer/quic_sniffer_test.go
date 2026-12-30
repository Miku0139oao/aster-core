package sniffer

import (
	"bytes"
	"crypto"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Miku0139oao/aster-core/constant"

	"github.com/metacubex/quic-go/quicvarint"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingSender keeps a copy of every packet forwarded to it.
type recordingSender struct {
	fakeSender
	packets [][]byte
}

func (s *recordingSender) Send(packet constant.PacketAdapter) {
	s.packets = append(s.packets, bytes.Clone(packet.Data()))
	s.fakeSender.Send(packet)
}

func newRecordedQUICSender(t *testing.T) (*quicPacketSender, *recordingSender) {
	t.Helper()
	q, err := NewQUICSniffer(SnifferConfig{})
	require.NoError(t, err)
	next := &recordingSender{}
	sender := q.WrapperSender(next, func(metadata *constant.Metadata, host string) {
		replaceDomain(metadata, host, true)
	}).(*quicPacketSender)
	t.Cleanup(sender.close)
	return sender, next
}

func sendTestDatagram(sender constant.PacketSender, data []byte) {
	packet := &fakeUDPPacket{data: bytes.Clone(data), data2: data}
	sender.Send(constant.NewPacketAdapter(packet, &constant.Metadata{}))
}

func quicSniffingStopped(sender *quicPacketSender) bool {
	select {
	case <-sender.done:
		return true
	default:
		return false
	}
}

// makeSizedQUICPacket returns a long-header packet that ends exactly at size.
// Its header is well-formed, but its payload does not authenticate.
func makeSizedQUICPacket(version *quicStructure, packetType byte, size int) []byte {
	destConnID := []byte("initial dcid")
	packet := []byte{0xc0 | packetType<<4}
	packet = binary.BigEndian.AppendUint32(packet, version.ver)
	packet = append(packet, byte(len(destConnID)))
	packet = append(packet, destConnID...)
	packet = append(packet, 0) // empty source connection ID
	if packetType == version.typeInitial {
		packet = append(packet, 0) // empty token
	}
	const lengthFieldLen = 4
	packet = quicvarint.AppendWithLen(packet, uint64(size-len(packet)-lengthFieldLen), lengthFieldLen)
	for len(packet) < size {
		packet = append(packet, byte(len(packet)))
	}
	return packet
}

func makeQUICCryptoFrame(data []byte) []byte {
	frame := []byte{frameCrypto}
	frame = quicvarint.Append(frame, 0)
	frame = quicvarint.Append(frame, uint64(len(data)))
	return append(frame, data...)
}

func TestHkdfExpandLabelRejectsOversized(t *testing.T) {
	secret := make([]byte, 32)
	_, err := hkdfExpandLabel(secret, "test", 255*crypto.SHA256.Size()+1)
	require.Error(t, err)
}

func TestNewQUICInitialKeySucceedsForKnownVersions(t *testing.T) {
	for _, s := range []*quicStructure{&quicDraft29, &quicV1, &quicV2} {
		key, err := newQUICInitialKey([]byte{0x01, 0x02, 0x03, 0x04}, s)
		require.NoError(t, err, "version %s", s.labelPrefix)
		require.NotEmpty(t, key.hp[:])
		require.NotEmpty(t, key.key[:])
		require.NotEmpty(t, key.iv[:])
		require.NotNil(t, key.hpBlock)
		require.NotNil(t, key.aead)
		require.Equal(t, int64(-1), key.largestPacketNumber)
	}
}

// An oversized Initial is skipped like one that fails authentication: it is
// forwarded unchanged and sniffing continues with what follows.
func TestQUICSnifferSkipsOversizedPacket(t *testing.T) {
	for _, version := range listQUICVersions {
		for _, size := range []int{
			maxQUICInitialPacketSize,
			maxQUICInitialPacketSize + 1,
			maxQUICInitialPacketSize + 6,
			maxQUICInitialPacketSize + 16,
			65535,
		} {
			t.Run(fmt.Sprintf("version %#x size %d", version.ver, size), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					sender, next := newRecordedQUICSender(t)
					packet := makeSizedQUICPacket(version, version.typeInitial, size)
					require.Len(t, packet, size)

					sendTestDatagram(sender, packet)

					require.Len(t, next.packets, 1)
					assert.True(t, bytes.Equal(packet, next.packets[0]), "forwarded packet differs from the original")
					assert.False(t, quicSniffingStopped(sender))

					// Without another Initial the wait ends, and the connection keeps
					// its original destination and keeps relaying.
					metadata := &constant.Metadata{Host: fakeHost}
					start := time.Now()
					require.NoError(t, sender.DoSniff(metadata))
					assert.Equal(t, quicWaitConn, time.Since(start))
					assert.True(t, quicSniffingStopped(sender))
					assert.Equal(t, fakeHost, metadata.Host)
					assert.Empty(t, metadata.SniffHost)

					followUp := makeSizedQUICPacket(version, version.typeInitial, 1200)
					sendTestDatagram(sender, followUp)
					require.Len(t, next.packets, 2)
					assert.True(t, bytes.Equal(followUp, next.packets[1]), "forwarded packet differs from the original")
				})
			})
		}
	}
}

func TestQUICSnifferAcceptsPacketsWithinLimit(t *testing.T) {
	const host = "example.com"
	destConnID := []byte("initial dcid")
	key, err := newQUICInitialKey(destConnID, &quicV1)
	require.NoError(t, err)
	hello := makeQUICCryptoFrame(makeTestClientHello(host, 0))
	initial, _ := makeProtectedQUICInitialPacket(t, destConnID, &key, 0, 1, hello)

	assertSniffed := func(t *testing.T, sender *quicPacketSender, host string) {
		t.Helper()
		require.True(t, quicSniffingStopped(sender))
		metadata := &constant.Metadata{Host: fakeHost}
		require.NoError(t, sender.DoSniff(metadata))
		assert.Equal(t, host, metadata.SniffHost)
		assert.Equal(t, host, metadata.Host)
	}

	t.Run("initial packet at the limit", func(t *testing.T) {
		overhead := len(initial) - len(hello)
		padded := make([]byte, maxQUICInitialPacketSize-overhead)
		copy(padded, hello)
		packet, _ := makeProtectedQUICInitialPacket(t, destConnID, &key, 0, 1, padded)
		require.Len(t, packet, maxQUICInitialPacketSize)

		sender, next := newRecordedQUICSender(t)
		sendTestDatagram(sender, packet)

		require.Len(t, next.packets, 1)
		assert.True(t, bytes.Equal(packet, next.packets[0]))
		assertSniffed(t, sender, host)
	})

	t.Run("continues after an unauthenticated packet at the limit", func(t *testing.T) {
		sender, next := newRecordedQUICSender(t)
		sendTestDatagram(sender, makeSizedQUICPacket(&quicV1, quicV1.typeInitial, maxQUICInitialPacketSize))
		require.False(t, quicSniffingStopped(sender))

		packet, err := hex.DecodeString(quicGoogleInitialHex)
		require.NoError(t, err)
		sendTestDatagram(sender, packet)

		assert.Len(t, next.packets, 2)
		assertSniffed(t, sender, "www.google.com")
	})

	t.Run("continues after an oversized packet", func(t *testing.T) {
		oversized := makeSizedQUICPacket(&quicV1, quicV1.typeInitial, maxQUICInitialPacketSize+1)

		sender, next := newRecordedQUICSender(t)
		sendTestDatagram(sender, oversized)
		require.False(t, quicSniffingStopped(sender))
		sendTestDatagram(sender, initial)
		assert.Len(t, next.packets, 2)
		assertSniffed(t, sender, host)

		// The same in one datagram.
		sender, next = newRecordedQUICSender(t)
		sendTestDatagram(sender, append(oversized, initial...))
		assert.Len(t, next.packets, 1)
		assertSniffed(t, sender, host)
	})

	t.Run("limit does not apply to the whole datagram", func(t *testing.T) {
		const packetTypeHandshake = 0b10
		handshake := makeSizedQUICPacket(&quicV1, packetTypeHandshake, maxQUICInitialPacketSize+1)
		datagram := append(bytes.Clone(initial), handshake...)

		sender, next := newRecordedQUICSender(t)
		sendTestDatagram(sender, datagram)

		require.Len(t, next.packets, 1)
		assert.True(t, bytes.Equal(datagram, next.packets[0]))
		assertSniffed(t, sender, host)
	})
}

func TestQUICOversizedPacketAllocations(t *testing.T) {
	measure := func(size int) float64 {
		sender := &quicPacketSender{done: make(chan struct{})}
		defer sender.close()
		packet := makeSizedQUICPacket(&quicV1, quicV1.typeInitial, size)
		return testing.AllocsPerRun(100, func() {
			_, _ = sender.readQUICPacket(packet, false)
		})
	}

	processed := measure(maxQUICInitialPacketSize)
	rejected := measure(maxQUICInitialPacketSize + 1)
	assert.LessOrEqual(t, rejected, processed, "rejecting a packet must not allocate more than processing one")
}

func FuzzReadQUICPacket(f *testing.F) {
	authenticated, err := hex.DecodeString(quicGoogleInitialHex)
	require.NoError(f, err)
	f.Add(authenticated, false)
	f.Add(authenticated[:len(authenticated)-1], false)
	for _, version := range listQUICVersions {
		packet := makeSizedQUICPacket(version, version.typeInitial, 1200)
		f.Add(packet, false)
		f.Add(packet, true)
		// coalesced packets, followed by a short-header packet
		coalesced := append(bytes.Clone(packet), packet...)
		f.Add(append(coalesced, 0x40, 0x01, 0x02, 0x03), false)
		// truncated payload and truncated header
		f.Add(packet[:len(packet)/2], false)
		f.Add(packet[:10], false)
		f.Add(makeSizedQUICPacket(version, version.typeInitial, maxQUICInitialPacketSize), false)
		f.Add(makeSizedQUICPacket(version, version.typeInitial, maxQUICInitialPacketSize+1), false)
	}

	f.Fuzz(func(t *testing.T, data []byte, coalesced bool) {
		original := bytes.Clone(data)

		single := &quicPacketSender{done: make(chan struct{})}
		defer single.close()
		packetLen, err := single.readQUICPacket(data, coalesced)
		if err == nil && (packetLen <= 0 || packetLen > len(data)) {
			t.Fatalf("packet length %d is outside the %d-byte datagram", packetLen, len(data))
		}

		whole := &quicPacketSender{done: make(chan struct{})}
		defer whole.close()
		_ = whole.readQUICData(data)

		if !bytes.Equal(original, data) {
			t.Fatal("input was modified")
		}
	})
}
