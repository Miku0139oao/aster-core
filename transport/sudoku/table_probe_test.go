package sudoku

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/Miku0139oao/aster-core/transport/sudoku/crypto"
	sudokuobfs "github.com/Miku0139oao/aster-core/transport/sudoku/obfs/sudoku"
)

// trickleConn returns one byte per read, as if every byte arrived on its own.
type trickleConn struct {
	scriptConn
}

func newTrickleConn(input []byte) *trickleConn {
	return &trickleConn{scriptConn: scriptConn{reader: bytes.NewReader(input)}}
}

func (c *trickleConn) Read(p []byte) (int, error) {
	if len(p) > 1 {
		p = p[:1]
	}
	return c.scriptConn.Read(p)
}

// captureConn keeps what is written to it.
type captureConn struct {
	scriptConn
	written bytes.Buffer
}

func (c *captureConn) Write(p []byte) (int, error) { return c.written.Write(p) }

func newProbeConfig(padding int, tables []*sudokuobfs.Table) *ProtocolConfig {
	cfg := DefaultConfig()
	cfg.Key = "probe-budget-key"
	cfg.Tables = tables
	cfg.PaddingMin = padding
	cfg.PaddingMax = padding
	cfg.DisableHTTPMask = true
	return cfg
}

// encodeClientHello returns the wire bytes a client using table opens its handshake with.
func encodeClientHello(t *testing.T, cfg *ProtocolConfig, table *sudokuobfs.Table) []byte {
	t.Helper()
	conn := &captureConn{}
	pskC2S, pskS2C := derivePSKDirectionalBases(ClientAEADSeed(cfg.Key))
	rc, err := crypto.NewRecordConn(buildClientObfsConn(conn, cfg, table), cfg.AEADMethod, pskC2S, pskS2C)
	if err != nil {
		t.Fatalf("setup crypto: %v", err)
	}
	hello := newKIPClientHello(kipUserHashFromKey(cfg.Key), [kipHelloNonceSize]byte{1}, [kipHelloPubSize]byte{2}, KIPFeatAll, table.Hint(), true)
	if err := WriteKIPMessage(rc, KIPTypeClientHello, hello.EncodePayload()); err != nil {
		t.Fatalf("write client hello: %v", err)
	}
	return conn.written.Bytes()
}

// checkNothingLost verifies that the returned bytes and the unread rest make up the input.
func checkNothingLost(t *testing.T, returned []byte, conn *trickleConn, input []byte) {
	t.Helper()
	rest, err := io.ReadAll(conn.reader)
	if err != nil {
		t.Fatalf("read rest: %v", err)
	}
	got := append(append([]byte(nil), returned...), rest...)
	if !bytes.Equal(got, input) {
		t.Fatalf("%d returned and %d unread bytes do not make up the %d input bytes", len(returned), len(rest), len(input))
	}
}

func TestTableProbeDecodeBudget(t *testing.T) {
	// These tables share the padding bytes, so a stream of nothing but padding never tells
	// them apart.
	paddingTables := []*sudokuobfs.Table{
		sudokuobfs.NewTable("probe-seed-a", "prefer_ascii"),
		sudokuobfs.NewTable("probe-seed-b", "prefer_ascii"),
	}
	padding := paddingTables[0].PaddingPool[:1]
	patterns := []string{"xpxvvpvv", "vxpvxvvp"}

	t.Run("stops at the budget", func(t *testing.T) {
		const budget = 64 * 1024
		input := bytes.Repeat(padding, 64*1024)
		conn := newTrickleConn(input)
		table, probe, err := selectTableByProbeWithBudget(bufio.NewReader(conn), newProbeConfig(0, paddingTables), paddingTables, budget)
		if err == nil || !strings.Contains(err.Error(), "handshake probe exceeded") {
			t.Fatalf("err = %v, want the probe limit error", err)
		}
		if table != nil {
			t.Fatal("a table was selected from padding only")
		}
		// Probes of 0 to n-1 bytes were decoded. The one of n bytes no longer fit.
		n := len(probe)
		if decoded := n * (n - 1) / 2; decoded > budget {
			t.Fatalf("decoded %d bytes for each table, want at most %d", decoded, budget)
		}
		if n*(n+1)/2 <= budget {
			t.Fatalf("gave up after %d bytes, before the budget was used", n)
		}
		checkNothingLost(t, probe, conn, input)
	})

	t.Run("fallback gets every byte", func(t *testing.T) {
		input := bytes.Repeat(padding, 8*1024)
		conn := newTrickleConn(input)
		_, _, err := ServerHandshake(conn, newProbeConfig(0, paddingTables))
		if err == nil || !strings.Contains(err.Error(), "handshake probe exceeded") {
			t.Fatalf("err = %v, want the probe limit error", err)
		}
		var suspicious *SuspiciousError
		if !errors.As(err, &suspicious) {
			t.Fatalf("err is %T, want *SuspiciousError", err)
		}
		recorder, ok := suspicious.Conn.(interface{ GetBufferedAndRecorded() []byte })
		if !ok {
			t.Fatalf("%T does not expose the bytes read so far", suspicious.Conn)
		}
		checkNothingLost(t, recorder.GetBufferedAndRecorded(), conn, input)
	})

	t.Run("split handshake selects its table", func(t *testing.T) {
		tables, err := NewServerTablesWithCustomPatterns("probe-seed", "prefer_entropy", "", patterns)
		if err != nil {
			t.Fatalf("build tables: %v", err)
		}
		for _, percent := range []int{0, 30, 100} {
			cfg := newProbeConfig(percent, tables)
			for i, want := range tables {
				wire := encodeClientHello(t, cfg, want)
				conn := newTrickleConn(wire)
				got, probe, err := selectTableByProbe(bufio.NewReader(conn), cfg, tables)
				if err != nil {
					t.Fatalf("table %d, padding %d%%: %v", i, percent, err)
				}
				if got != want {
					t.Fatalf("table %d, padding %d%%: another table was selected", i, percent)
				}
				checkNothingLost(t, probe, conn, wire)
			}
		}
	})

	t.Run("longest client hello fits", func(t *testing.T) {
		// Both tables have the same uplink, so neither is ruled out before the hello is
		// complete. The hint inside it tells them apart afterwards.
		tables, err := NewServerTablesWithCustomPatterns("probe-seed", "up_ascii_down_entropy", "", patterns)
		if err != nil {
			t.Fatalf("build tables: %v", err)
		}
		if len(tables) != 2 {
			t.Fatalf("got %d tables, want 2", len(tables))
		}
		cfg := newProbeConfig(100, tables)
		wire := encodeClientHello(t, cfg, tables[1])
		// The size maxProbeDecodeBytes was chosen for.
		if len(wire) != 973 {
			t.Fatalf("fully padded client hello takes %d bytes, want 973", len(wire))
		}

		conn := newTrickleConn(wire)
		got, probe, err := selectTableByProbe(bufio.NewReader(conn), cfg, tables)
		if err != nil {
			t.Fatalf("probe: %v", err)
		}
		if got != tables[0] {
			t.Fatal("want the first of the tables that decode the hello")
		}
		// Only the padding byte behind the last hint is not needed.
		if len(probe) != len(wire)-1 {
			t.Fatalf("decided after %d bytes, want %d", len(probe), len(wire)-1)
		}
		checkNothingLost(t, probe, conn, wire)
	})
}
