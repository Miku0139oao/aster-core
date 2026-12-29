package dns

import (
	"context"
	"net"
	"net/netip"
	"testing"

	"github.com/Miku0139oao/aster-core/component/kerneldirect"
	"github.com/Miku0139oao/aster-core/component/resolver"
	"github.com/Miku0139oao/aster-core/component/trie"
	C "github.com/Miku0139oao/aster-core/constant"
	icontext "github.com/Miku0139oao/aster-core/context"

	D "github.com/miekg/dns"
)

func registerDirectObserver(t *testing.T) *kerneldirect.DecisionSets {
	t.Helper()
	var current kerneldirect.DecisionSets
	closer := kerneldirect.Register(func(string, netip.Addr) bool { return true }, func(sets kerneldirect.DecisionSets) {
		current = sets
	})
	t.Cleanup(func() { _ = closer.Close() })
	return &current
}

func TestFakeIPReplyDoesNotEchoRequestExtraToKernelDirect(t *testing.T) {
	current := registerDirectObserver(t)
	h, _ := newFakeIPMappingHandler(t, false)

	attacker := net.ParseIP("8.8.4.4").To4()
	request := new(D.Msg)
	request.SetQuestion("direct.example.", D.TypeA)
	request.Extra = []D.RR{&D.A{
		Hdr: D.RR_Header{Name: "direct.example.", Rrtype: D.TypeA, Class: D.ClassINET, Ttl: 60},
		A:   attacker,
	}}

	response, err := h(icontext.NewDNSContext(context.Background()), request)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(response.Extra) != 0 {
		t.Fatalf("fake-ip reply echoed request Extra: %v", response.Extra)
	}
	if current.Direct != nil && current.Direct.Contains(netip.MustParseAddr("8.8.4.4")) {
		t.Fatal("request-supplied A record reached kernel-direct observation")
	}
}

func TestHostsReplyDoesNotEchoRequestRecordsToKernelDirect(t *testing.T) {
	current := registerDirectObserver(t)

	tree := trie.New[resolver.HostValue]()
	value, err := resolver.NewHostValue([]string{"93.184.216.34"})
	if err != nil {
		t.Fatal(err)
	}
	if err = tree.Insert("hosts.example", value); err != nil {
		t.Fatal(err)
	}
	prevHosts := resolver.DefaultHosts
	resolver.DefaultHosts = resolver.NewHosts(tree)
	t.Cleanup(func() { resolver.DefaultHosts = prevHosts })

	mapper := NewEnhancer(EnhancerConfig{EnhancedMode: C.DNSNormal, UseHosts: true})
	h := newHandler(&fakeIPMappingResolver{ip: net.ParseIP("8.8.8.8").To4()}, mapper)

	attacker := netip.MustParseAddr("8.8.4.4")
	request := new(D.Msg)
	request.SetQuestion("hosts.example.", D.TypeA)
	request.Answer = []D.RR{&D.A{
		Hdr: D.RR_Header{Name: "hosts.example.", Rrtype: D.TypeA, Class: D.ClassINET, Ttl: 60},
		A:   attacker.AsSlice(),
	}}
	request.Extra = []D.RR{&D.A{
		Hdr: D.RR_Header{Name: "hosts.example.", Rrtype: D.TypeA, Class: D.ClassINET, Ttl: 60},
		A:   attacker.AsSlice(),
	}}

	response, err := h(icontext.NewDNSContext(context.Background()), request)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(response.Answer) != 1 {
		t.Fatalf("hosts reply answers = %v, want 1", response.Answer)
	}
	for _, section := range [][]D.RR{response.Answer, response.Ns, response.Extra} {
		for _, rr := range section {
			if a, ok := rr.(*D.A); ok {
				if addr, ok := netip.AddrFromSlice(a.A); ok && addr.Unmap() == attacker {
					t.Fatalf("hosts reply echoed request record %v", attacker)
				}
			}
		}
	}
	if current.Direct != nil && current.Direct.Contains(attacker) {
		t.Fatal("request-supplied A record reached kernel-direct observation")
	}
	if current.Direct == nil || !current.Direct.Contains(netip.MustParseAddr("93.184.216.34")) {
		t.Fatal("hosts answer did not reach kernel-direct observation")
	}
}
