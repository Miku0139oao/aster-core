package masque

import (
	"context"
	"testing"
)

func TestConnectTunnelRejectsMalformedURI(t *testing.T) {
	const badURI = "https://cloudflareaccess.com/{"
	if _, _, err := ConnectTunnelH2(context.Background(), nil, badURI); err == nil {
		t.Fatal("ConnectTunnelH2 accepted malformed URI template")
	}
	if _, _, err := ConnectTunnel(context.Background(), nil, badURI); err == nil {
		t.Fatal("ConnectTunnel accepted malformed URI template")
	}
}

func TestParseConnectURI(t *testing.T) {
	if _, err := ParseConnectURI(ConnectURI); err != nil {
		t.Fatalf("ParseConnectURI(%q) = %v, want nil", ConnectURI, err)
	}
	if _, err := ParseConnectURI("https://cloudflareaccess.com/{id}"); err == nil {
		t.Fatal("ParseConnectURI accepted template variables (IP flow forwarding)")
	}
}
