package shadowquic

import (
	"testing"

	"github.com/metacubex/jls-quic-go"
)

func TestParseQUICVersionProfile(t *testing.T) {
	supported, versionNegotiation, err := ParseQUICVersionProfile([]string{
		"v1",
		"v2",
		"rfc9000",
		"rfc-9369",
		"v1",
	})
	if err != nil {
		t.Fatal(err)
	}

	wantSupported := []quic.Version{quic.Version1, quic.Version2}
	if !equalQUICVersions(supported, wantSupported) {
		t.Fatalf("supported versions = %v, want %v", supported, wantSupported)
	}

	wantVN := []quic.Version{quic.Version1, quic.Version2}
	if !equalQUICVersions(versionNegotiation, wantVN) {
		t.Fatalf("VN versions = %v, want %v", versionNegotiation, wantVN)
	}
}

func TestParseQUICVersionProfileKeepsConfiguredOrder(t *testing.T) {
	supported, versionNegotiation, err := ParseQUICVersionProfile([]string{"v2", "v1"})
	if err != nil {
		t.Fatal(err)
	}
	if !equalQUICVersions(supported, []quic.Version{quic.Version2, quic.Version1}) {
		t.Fatalf("supported versions = %v", supported)
	}
	if !equalQUICVersions(versionNegotiation, []quic.Version{quic.Version2, quic.Version1}) {
		t.Fatalf("VN versions = %v", versionNegotiation)
	}
}

func TestParseQUICVersionProfileRejectsUnsupportedVersions(t *testing.T) {
	for _, version := range []string{"draft-29", "0xabcd0000", "v3"} {
		t.Run(version, func(t *testing.T) {
			if _, _, err := ParseQUICVersionProfile([]string{version}); err == nil {
				t.Fatalf("ParseQUICVersionProfile(%q) succeeded", version)
			}
		})
	}
}

func TestNormalizeQUICVersionProfileFallsBackToV1Support(t *testing.T) {
	supported, versionNegotiation := NormalizeQUICVersionProfile([]quic.Version{0xff00001d, 0xabcd0000})
	wantSupported := []quic.Version{quic.Version1}
	if !equalQUICVersions(supported, wantSupported) {
		t.Fatalf("supported versions = %v, want %v", supported, wantSupported)
	}
	wantVN := []quic.Version{quic.Version1}
	if !equalQUICVersions(versionNegotiation, wantVN) {
		t.Fatalf("VN versions = %v, want %v", versionNegotiation, wantVN)
	}
}

func equalQUICVersions(a, b []quic.Version) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
