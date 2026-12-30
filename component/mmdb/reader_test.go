package mmdb

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/oschwald/maxminddb-golang"
)

// optResetMMDBState restores the package-level readers to their unloaded state so
// tests do not leak state into each other.
func optResetMMDBState(t *testing.T) {
	t.Helper()
	optCloseMMDBReaders()
	t.Cleanup(optCloseMMDBReaders)
}

func optCloseMMDBReaders() {
	ipMu.Lock()
	closeDatabase(setIPReader(nil))
	ipMu.Unlock()

	asnMu.Lock()
	closeDatabase(setASNReader(nil))
	asnMu.Unlock()
}

// optSetTestHomeDir points the core at dir. Call it after t.TempDir: its cleanup
// then runs first and closes the databases in dir, which Windows does not delete
// while they are mapped.
func optSetTestHomeDir(t *testing.T, dir string) {
	t.Helper()
	old := C.Path.HomeDir()
	C.SetHomeDir(dir)
	t.Cleanup(func() {
		optCloseMMDBReaders()
		C.SetHomeDir(old)
	})
}

// optASNDatabase encodes a small GeoLite2-ASN database. IPv4 addresses below
// 128.0.0.0 belong to the given network, all others are absent.
func optASNDatabase(number uint32, organization string) []byte {
	const (
		nodeCount     = 1
		separatorSize = 16
		firstRecord   = nodeCount + separatorSize
	)
	var b bytes.Buffer
	str := func(s string) {
		if len(s) < 29 {
			b.WriteByte(0x40 | byte(len(s)))
		} else {
			b.Write([]byte{0x40 | 29, byte(len(s) - 29)})
		}
		b.WriteString(s)
	}

	// Search tree: a single node with two 24-bit records.
	b.Write([]byte{0, 0, firstRecord, 0, 0, nodeCount})
	b.Write(make([]byte, separatorSize))

	b.WriteByte(0xe0 | 2) // map with two entries
	str("autonomous_system_number")
	b.WriteByte(0xc0 | 4) // uint32
	b.Write(binary.BigEndian.AppendUint32(nil, number))
	str("autonomous_system_organization")
	str(organization)

	b.WriteString("\xab\xcd\xefMaxMind.com")
	b.WriteByte(0xe0 | 6) // map with six entries
	str("binary_format_major_version")
	b.Write([]byte{0xa0 | 1, 2}) // uint16
	str("binary_format_minor_version")
	b.WriteByte(0xa0)
	str("database_type")
	str("GeoLite2-ASN")
	str("ip_version")
	b.Write([]byte{0xa0 | 1, 4})
	str("node_count")
	b.Write([]byte{0xc0 | 1, nodeCount})
	str("record_size")
	b.Write([]byte{0xa0 | 1, 24})
	return b.Bytes()
}

func TestLookupASNGeoLite2(t *testing.T) {
	for _, number := range []uint32{1, 15169, 4294967295} {
		reader, err := maxminddb.FromBytes(optASNDatabase(number, "Test Network"))
		if err != nil {
			t.Fatal(err)
		}
		direct := ASNReader{Reader: reader}
		if asn, name := direct.LookupASN(net.ParseIP("1.2.3.4")); asn != fmt.Sprint(number) || name != "Test Network" {
			t.Errorf("LookupASN hit = (%q, %q), want (%d, Test Network)", asn, name, number)
		}
		if asn, name := direct.LookupASN(net.ParseIP("200.0.0.1")); asn != "0" || name != "" {
			t.Errorf("LookupASN miss = (%q, %q), want (0, empty)", asn, name)
		}
	}
}

func TestLookupWithoutDatabaseReturnsEmpty(t *testing.T) {
	optResetMMDBState(t)
	optSetTestHomeDir(t, t.TempDir())

	if got := IPInstance().LookupCode(net.ParseIP("1.2.3.4")); len(got) != 0 {
		t.Fatalf("LookupCode without MMDB = %#v, want empty", got)
	}
	if asn, name := ASNInstance().LookupASN(net.ParseIP("1.2.3.4")); asn != "" || name != "" {
		t.Fatalf("LookupASN without MMDB = (%q, %q), want empty", asn, name)
	}
}

func TestLookupASNIPInfoHitAndMiss(t *testing.T) {
	optResetMMDBState(t)
	dir := t.TempDir()
	optSetTestHomeDir(t, dir)

	asnPath := C.Path.ASN()
	if asnPath == "" {
		t.Fatal("empty ASN path")
	}
	if err := os.WriteFile(asnPath, optMMDBFixture(t, "ipinfo-a"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		ip       string
		wantASN  string
		wantName string
	}{
		{"1.2.3.4", "12345", "TestNet"},
		{"192.168.1.1", "", ""}, // private address absent from the DB
		{"8.8.8.8", "", ""},     // public address absent from the DB
		{"1.2.3.5", "", ""},     // "AS" prefix only
		{"1.2.3.6", "", ""},     // empty asn
		{"1.2.3.7", "", ""},     // missing asn field
	}
	for _, c := range cases {
		asn, name := ASNInstance().LookupASN(net.ParseIP(c.ip))
		if asn != c.wantASN || name != c.wantName {
			t.Errorf("LookupASN(%s) = (%q, %q), want (%q, %q)", c.ip, asn, name, c.wantASN, c.wantName)
		}
	}
}

func TestLookupASNIPInfoDirectAndClosedReader(t *testing.T) {
	reader, err := maxminddb.FromBytes(optMMDBFixture(t, "ipinfo-a"))
	if err != nil {
		t.Fatal(err)
	}
	direct := ASNReader{Reader: reader}
	if asn, name := direct.LookupASN(net.ParseIP("1.2.3.4")); asn != "12345" || name != "TestNet" {
		t.Fatalf("direct LookupASN hit = (%q, %q)", asn, name)
	}
	if asn, name := direct.LookupASN(net.ParseIP("192.168.1.1")); asn != "" || name != "" {
		t.Fatalf("direct LookupASN miss = (%q, %q)", asn, name)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	// A closed reader makes Lookup return an error; it must yield an empty
	// result instead of panicking on result.ASN slicing.
	if asn, name := direct.LookupASN(net.ParseIP("1.2.3.4")); asn != "" || name != "" {
		t.Fatalf("closed LookupASN = (%q, %q), want empty", asn, name)
	}
}

func TestLookupCodeDirectMetaV0Reader(t *testing.T) {
	reader, err := maxminddb.FromBytes(optMMDBFixture(t, "meta-v0"))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	ip := IPReader{Reader: reader, databaseType: typeMetaV0}
	if got := ip.LookupCode(net.ParseIP("1.2.3.4")); !reflect.DeepEqual(got, []string{"AA", "BB"}) {
		t.Fatalf("direct LookupCode = %#v", got)
	}
}

func TestLookupCodeMetaV0SkipsNonStringElements(t *testing.T) {
	optResetMMDBState(t)
	LoadFromBytes(optMMDBFixture(t, "meta-v0"))
	if ipType != typeMetaV0 {
		t.Fatalf("database type = %d, want typeMetaV0", ipType)
	}

	cases := []struct {
		ip   string
		want []string
	}{
		{"1.2.3.4", []string{"AA", "BB"}}, // slice with a non-string element
		{"1.2.3.5", []string{"SINGLE"}},
		{"192.168.1.1", []string{}},
	}
	for _, c := range cases {
		got := IPInstance().LookupCode(net.ParseIP(c.ip))
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("LookupCode(%s) = %#v, want %#v", c.ip, got, c.want)
		}
	}
}

func TestReplaceIPFailureKeepsOldReader(t *testing.T) {
	optResetMMDBState(t)
	LoadFromBytes(optMMDBFixture(t, "sing-a"))
	ip := net.ParseIP("1.2.3.4")
	assertCodes := func(want []string) {
		t.Helper()
		if got := IPInstance().LookupCode(ip); !reflect.DeepEqual(got, want) {
			t.Fatalf("LookupCode(%s) = %#v, want %#v", ip, got, want)
		}
	}
	assertCodes([]string{"aa"})

	// Validation failure must not touch the live reader.
	if err := ReplaceIP(filepath.Join(t.TempDir(), "geoip.metadb"), []byte("<html>error page</html>")); err == nil {
		t.Fatal("ReplaceIP accepted invalid data")
	}
	assertCodes([]string{"aa"})

	// Staging failure (directory does not exist) must not touch the live reader.
	missing := filepath.Join(t.TempDir(), "no-such-dir", "geoip.metadb")
	if err := ReplaceIP(missing, optMMDBFixture(t, "sing-b")); err == nil {
		t.Fatal("ReplaceIP succeeded with nonexistent parent directory")
	}
	assertCodes([]string{"aa"})
}

func TestReplaceASNFailureKeepsOldReader(t *testing.T) {
	optResetMMDBState(t)
	dir := t.TempDir()
	optSetTestHomeDir(t, dir)
	asnPath := C.Path.ASN()
	if err := os.WriteFile(asnPath, optMMDBFixture(t, "ipinfo-a"), 0o644); err != nil {
		t.Fatal(err)
	}
	ip := net.ParseIP("1.2.3.4")
	assertASN := func(wantASN, wantName string) {
		t.Helper()
		asn, name := ASNInstance().LookupASN(ip)
		if asn != wantASN || name != wantName {
			t.Fatalf("LookupASN(%s) = (%q, %q), want (%q, %q)", ip, asn, name, wantASN, wantName)
		}
	}
	assertASN("12345", "TestNet")

	if err := ReplaceASN(filepath.Join(t.TempDir(), "ASN.mmdb"), []byte("<html>error page</html>")); err == nil {
		t.Fatal("ReplaceASN accepted invalid data")
	}
	assertASN("12345", "TestNet")

	missing := filepath.Join(t.TempDir(), "no-such-dir", "ASN.mmdb")
	if err := ReplaceASN(missing, optMMDBFixture(t, "ipinfo-b")); err == nil {
		t.Fatal("ReplaceASN succeeded with nonexistent parent directory")
	}
	assertASN("12345", "TestNet")
}
