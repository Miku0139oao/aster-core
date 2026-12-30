package sudoku

import (
	"bufio"
	"bytes"
	crand "crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/Miku0139oao/aster-core/common/pool"
	"github.com/Miku0139oao/aster-core/transport/sudoku/crypto"
	"github.com/Miku0139oao/aster-core/transport/sudoku/obfs/sudoku"
)

// maxProbeDecodeBytes bounds the probe bytes decoded for each candidate table of one connection.
// Every read decodes the whole probe again, so the sum grows with the square of its length when
// the bytes arrive in small pieces.
//
// A complete handshake stays far below it. The longest client hello is one record of 108 bytes:
// length 2, record header 12, KIP header 6, payload 72 and AEAD tag 16. Fully padded that is
// 108*9+1 = 973 bytes on the wire, and decoding them after every single byte adds up to
// 973*974/2 = 473,851 bytes, less than 3% of the budget.
const maxProbeDecodeBytes = 16 * 1024 * 1024

type clientTableChoice struct {
	Table   *sudoku.Table
	Hint    uint32
	HasHint bool
}

func pickClientTable(cfg *ProtocolConfig) (clientTableChoice, error) {
	candidates := cfg.tableCandidates()
	if len(candidates) == 0 {
		return clientTableChoice{}, fmt.Errorf("no table configured")
	}
	if len(candidates) == 1 {
		return clientTableChoice{Table: candidates[0], Hint: candidates[0].Hint()}, nil
	}
	var b [1]byte
	if _, err := crand.Read(b[:]); err != nil {
		return clientTableChoice{}, fmt.Errorf("random table pick failed: %w", err)
	}
	idx := int(b[0]) % len(candidates)
	return clientTableChoice{Table: candidates[idx], Hint: candidates[idx].Hint(), HasHint: true}, nil
}

type readOnlyConn struct {
	*bytes.Reader
}

func (c *readOnlyConn) Write([]byte) (int, error)        { return 0, io.ErrClosedPipe }
func (c *readOnlyConn) Close() error                     { return nil }
func (c *readOnlyConn) LocalAddr() net.Addr              { return nil }
func (c *readOnlyConn) RemoteAddr() net.Addr             { return nil }
func (c *readOnlyConn) SetDeadline(time.Time) error      { return nil }
func (c *readOnlyConn) SetReadDeadline(time.Time) error  { return nil }
func (c *readOnlyConn) SetWriteDeadline(time.Time) error { return nil }

func drainBuffered(r *bufio.Reader) ([]byte, error) {
	n := r.Buffered()
	if n <= 0 {
		return nil, nil
	}
	out := make([]byte, n)
	_, err := io.ReadFull(r, out)
	return out, err
}

func probeHandshakeBytes(probe []byte, cfg *ProtocolConfig, table *sudoku.Table) error {
	rc := &readOnlyConn{Reader: bytes.NewReader(probe)}
	_, obfsConn := buildServerObfsConn(rc, cfg, table, false)
	seed := ServerAEADSeed(cfg.Key)
	pskC2S, pskS2C := derivePSKDirectionalBases(seed)
	// Server side: recv is client->server, send is server->client.
	cConn, err := crypto.NewRecordConn(obfsConn, cfg.AEADMethod, pskS2C, pskC2S)
	if err != nil {
		return err
	}

	msg, err := ReadKIPMessage(cConn)
	if err != nil {
		return err
	}
	if msg.Type != KIPTypeClientHello {
		return fmt.Errorf("unexpected handshake message: %d", msg.Type)
	}
	ch, err := DecodeKIPClientHelloPayload(msg.Payload)
	if err != nil {
		return err
	}
	if absInt64(time.Now().Unix()-ch.Timestamp.Unix()) > int64(kipHandshakeSkew.Seconds()) {
		return fmt.Errorf("time skew/replay")
	}

	return nil
}

func selectTableByProbe(r *bufio.Reader, cfg *ProtocolConfig, tables []*sudoku.Table) (*sudoku.Table, []byte, error) {
	return selectTableByProbeWithBudget(r, cfg, tables, maxProbeDecodeBytes)
}

// selectTableByProbeWithBudget returns the table the client uses and the bytes it read to find
// out. The bytes are also returned when no table is found, so the caller can fall back without
// losing them. decodeBudget bounds the probe bytes decoded for each table.
func selectTableByProbeWithBudget(r *bufio.Reader, cfg *ProtocolConfig, tables []*sudoku.Table, decodeBudget int) (*sudoku.Table, []byte, error) {
	const (
		maxProbeBytes = 64 * 1024
		readChunk     = 4 * 1024
	)
	if len(tables) == 0 {
		return nil, nil, fmt.Errorf("no table candidates")
	}
	if len(tables) > 255 {
		return nil, nil, fmt.Errorf("too many table candidates: %d", len(tables))
	}

	// Copy so we can prune candidates without mutating the caller slice.
	candidates := make([]*sudoku.Table, 0, len(tables))
	for _, t := range tables {
		if t != nil {
			candidates = append(candidates, t)
		}
	}
	if len(candidates) == 0 {
		return nil, nil, fmt.Errorf("no table candidates")
	}

	probe, err := drainBuffered(r)
	if err != nil {
		return nil, nil, fmt.Errorf("drain buffered bytes failed: %w", err)
	}

	// Most handshakes are decided by the bytes bufio already holds, so the read chunk is
	// only taken once another read is needed.
	var chunk []byte
	defer func() { _ = pool.Put(chunk) }()
	// Each round decodes the whole probe once for every remaining table, so one sum covers
	// them all.
	decoded := 0
	for {
		if len(candidates) == 1 {
			tail, err := drainBuffered(r)
			if err != nil {
				return nil, nil, fmt.Errorf("drain buffered bytes failed: %w", err)
			}
			probe = append(probe, tail...)
			return candidates[0], probe, nil
		}

		if len(probe) > decodeBudget-decoded {
			return nil, probe, fmt.Errorf("handshake probe exceeded %d decoded bytes", decodeBudget)
		}
		decoded += len(probe)

		needMore := false
		next := candidates[:0]
		for _, table := range candidates {
			err := probeHandshakeBytes(probe, cfg, table)
			if err == nil {
				tail, err := drainBuffered(r)
				if err != nil {
					return nil, nil, fmt.Errorf("drain buffered bytes failed: %w", err)
				}
				probe = append(probe, tail...)
				return table, probe, nil
			}
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				needMore = true
				next = append(next, table)
			}
			// Definitive mismatch: drop table.
		}
		candidates = next

		if len(candidates) == 0 || !needMore {
			return nil, probe, fmt.Errorf("handshake table selection failed")
		}
		if len(probe) >= maxProbeBytes {
			return nil, probe, fmt.Errorf("handshake probe exceeded %d bytes", maxProbeBytes)
		}

		if chunk == nil {
			chunk = pool.Get(readChunk)
		}
		n, err := r.Read(chunk)
		if n > 0 {
			probe = append(probe, chunk[:n]...)
		}
		if err != nil {
			return nil, probe, fmt.Errorf("handshake probe read failed: %w", err)
		}
	}
}
