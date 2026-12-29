package common

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net/netip"
	"strconv"
	"testing"

	"github.com/Miku0139oao/aster-core/component/mmdb"
	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/oschwald/maxminddb-golang"
)

const (
	testASN             = 15169
	testASNOrganization = "Test Network"
)

var (
	testASNKnownIP   = netip.MustParseAddr("1.2.3.4")
	testASNUnknownIP = netip.MustParseAddr("200.0.0.1")
)

// testASNDatabase encodes a small GeoLite2-ASN database. IPv4 addresses below
// 128.0.0.0 belong to the test network, all others are absent.
func testASNDatabase() []byte {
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
	b.Write(binary.BigEndian.AppendUint32(nil, testASN))
	str("autonomous_system_organization")
	str(testASNOrganization)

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

// useTestASNDatabase makes IP-ASN rules query the test database and counts the
// lookups.
func useTestASNDatabase(tb testing.TB) (reader *maxminddb.Reader, lookups *int) {
	tb.Helper()
	reader, err := maxminddb.FromBytes(testASNDatabase())
	if err != nil {
		tb.Fatal(err)
	}
	lookups = new(int)
	old := lookupASN
	tb.Cleanup(func() { lookupASN = old })
	lookupASN = func(ip netip.Addr) (string, string) {
		*lookups++
		return mmdb.ASNReader{Reader: reader}.LookupASN(ip.AsSlice())
	}
	return reader, lookups
}

func newTestASNRule(asn int, isSourceIP bool) *ASN {
	return &ASN{asn: strconv.Itoa(asn), adapter: "PROXY", noResolveIP: true, isSourceIP: isSourceIP}
}

// referenceASNMatch queries the database for every rule.
func referenceASNMatch(reader *maxminddb.Reader, rule *ASN, metadata *C.Metadata) bool {
	ip := metadata.DstIP
	if rule.isSourceIP {
		ip = metadata.SrcIP
	}
	if !ip.IsValid() {
		return false
	}
	var result mmdb.GeoLite2
	_ = reader.Lookup(ip.AsSlice(), &result)
	asn, aso := fmt.Sprint(result.AutonomousSystemNumber), result.AutonomousSystemOrganization
	if rule.isSourceIP {
		metadata.SrcIPASN = asn + " " + aso
	} else {
		metadata.DstIPASN = asn + " " + aso
	}
	return rule.asn == asn
}

func TestASNLookupIsReused(t *testing.T) {
	helper := C.RuleMatchHelper{}
	known := strconv.Itoa(testASN) + " " + testASNOrganization
	assertMatch := func(t *testing.T, rule *ASN, metadata *C.Metadata, want bool) {
		t.Helper()
		matched, adapter := rule.Match(metadata, helper)
		if matched != want || adapter != "PROXY" {
			t.Fatalf("AS%s: Match = (%v, %q), want (%v, PROXY)", rule.asn, matched, adapter, want)
		}
	}

	t.Run("later rules", func(t *testing.T) {
		_, lookups := useTestASNDatabase(t)
		metadata := &C.Metadata{DstIP: testASNKnownIP}
		assertMatch(t, newTestASNRule(1, false), metadata, false)
		assertMatch(t, newTestASNRule(1516, false), metadata, false)
		assertMatch(t, newTestASNRule(testASN, false), metadata, true)
		if *lookups != 1 {
			t.Fatalf("looked up %d times, want 1", *lookups)
		}
		if metadata.DstIPASN != known || metadata.SrcIPASN != "" {
			t.Fatalf("metadata holds (%q, %q), want only the destination %q", metadata.SrcIPASN, metadata.DstIPASN, known)
		}
	})

	t.Run("source and destination", func(t *testing.T) {
		_, lookups := useTestASNDatabase(t)
		metadata := &C.Metadata{SrcIP: testASNUnknownIP, DstIP: testASNKnownIP}
		for i := 0; i < 2; i++ {
			assertMatch(t, newTestASNRule(testASN, true), metadata, false)
			assertMatch(t, newTestASNRule(testASN, false), metadata, true)
		}
		if *lookups != 2 {
			t.Fatalf("looked up %d times, want once per address", *lookups)
		}
		if metadata.SrcIPASN != "0 " || metadata.DstIPASN != known {
			t.Fatalf("metadata holds (%q, %q), want (%q, %q)", metadata.SrcIPASN, metadata.DstIPASN, "0 ", known)
		}
	})

	t.Run("unknown address", func(t *testing.T) {
		_, lookups := useTestASNDatabase(t)
		metadata := &C.Metadata{DstIP: testASNUnknownIP}
		assertMatch(t, newTestASNRule(testASN, false), metadata, false)
		assertMatch(t, newTestASNRule(1, false), metadata, false)
		if *lookups != 1 {
			t.Fatalf("looked up %d times, want 1", *lookups)
		}
	})

	t.Run("empty result", func(t *testing.T) {
		useTestASNDatabase(t)
		lookups := 0
		lookupASN = func(netip.Addr) (string, string) {
			lookups++
			return "", ""
		}
		metadata := &C.Metadata{DstIP: testASNUnknownIP}
		assertMatch(t, newTestASNRule(testASN, false), metadata, false)
		assertMatch(t, newTestASNRule(1, false), metadata, false)
		if lookups != 1 {
			t.Fatalf("looked up %d times, want 1", lookups)
		}
	})

	t.Run("no address", func(t *testing.T) {
		_, lookups := useTestASNDatabase(t)
		metadata := &C.Metadata{Host: "example.com"}
		if matched, _ := newTestASNRule(testASN, false).Match(metadata, helper); matched {
			t.Fatal("matched without an address")
		}
		if *lookups != 0 || metadata.DstIPASN != "" {
			t.Fatalf("looked up %d times and stored %q without an address", *lookups, metadata.DstIPASN)
		}
	})

	t.Run("same results as separate lookups", func(t *testing.T) {
		reader, _ := useTestASNDatabase(t)
		for _, src := range []netip.Addr{{}, testASNKnownIP, testASNUnknownIP} {
			for _, dst := range []netip.Addr{{}, testASNKnownIP, testASNUnknownIP} {
				got := &C.Metadata{SrcIP: src, DstIP: dst}
				want := &C.Metadata{SrcIP: src, DstIP: dst}
				for _, asn := range []int{0, 1, testASN} {
					for _, isSourceIP := range []bool{false, true} {
						rule := newTestASNRule(asn, isSourceIP)
						matched, _ := rule.Match(got, helper)
						if expected := referenceASNMatch(reader, rule, want); matched != expected {
							t.Fatalf("src %s dst %s: AS%d (source %v) = %v, reference %v", src, dst, asn, isSourceIP, matched, expected)
						}
						if got.SrcIPASN != want.SrcIPASN || got.DstIPASN != want.DstIPASN {
							t.Fatalf("src %s dst %s: metadata (%q, %q), reference (%q, %q)", src, dst, got.SrcIPASN, got.DstIPASN, want.SrcIPASN, want.DstIPASN)
						}
					}
				}
			}
		}
	})

	t.Run("no allocations", func(t *testing.T) {
		useTestASNDatabase(t)
		metadata := &C.Metadata{DstIP: testASNKnownIP}
		rule := newTestASNRule(1, false)
		assertMatch(t, rule, metadata, false)
		if allocs := testing.AllocsPerRun(100, func() { rule.Match(metadata, helper) }); allocs != 0 {
			t.Fatalf("a reused lookup allocates %v times, want 0", allocs)
		}
	})
}

// A chain of rules should cost about as much as its first lookup.
func BenchmarkASNMatchChain16(b *testing.B) {
	reader, _ := useTestASNDatabase(b)
	rules := make([]*ASN, 16)
	for i := range rules {
		rules[i] = newTestASNRule(64512+i, false)
	}
	matchNew := func(rule *ASN, metadata *C.Metadata) bool {
		matched, _ := rule.Match(metadata, C.RuleMatchHelper{})
		return matched
	}
	matchOld := func(rule *ASN, metadata *C.Metadata) bool {
		return referenceASNMatch(reader, rule, metadata)
	}
	run := func(rules []*ASN, match func(*ASN, *C.Metadata) bool) func(b *testing.B) {
		return func(b *testing.B) {
			metadata := &C.Metadata{}
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				*metadata = C.Metadata{DstIP: testASNKnownIP}
				for _, rule := range rules {
					if match(rule, metadata) {
						b.Fatal("unexpected match")
					}
				}
			}
		}
	}
	b.Run("old", run(rules, matchOld))
	b.Run("new", run(rules, matchNew))
	b.Run("single", run(rules[:1], matchNew))
}
