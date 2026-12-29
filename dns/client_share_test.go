package dns

import (
	"context"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Miku0139oao/aster-core/component/trie"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"

	D "github.com/miekg/dns"
)

// recordingDNSClient answers every query with one A and one AAAA record and
// remembers what reached it.
type recordingDNSClient struct {
	mu      sync.Mutex
	queries int
	subnet  string // client subnet of the latest query, empty when it had none
}

func (c *recordingDNSClient) ExchangeContext(_ context.Context, m *D.Msg) (*D.Msg, error) {
	_, _, ecs := countOPTAndSubnet(m.Extra)
	c.mu.Lock()
	c.queries++
	c.subnet = ""
	if ecs != nil {
		c.subnet = fmt.Sprintf("%s/%d", ecs.Address, ecs.SourceNetmask)
	}
	c.mu.Unlock()

	name := m.Question[0].Name
	msg := new(D.Msg)
	msg.SetReply(m)
	msg.Answer = []D.RR{
		&D.A{
			Hdr: D.RR_Header{Name: name, Rrtype: D.TypeA, Class: D.ClassINET, Ttl: 60},
			A:   net.IPv4(192, 0, 2, 1).To4(),
		},
		&D.AAAA{
			Hdr:  D.RR_Header{Name: name, Rrtype: D.TypeAAAA, Class: D.ClassINET, Ttl: 60},
			AAAA: net.ParseIP("2001:db8::1"),
		},
	}
	return msg, nil
}

func (c *recordingDNSClient) Address() string { return "recording" }

func (c *recordingDNSClient) ResetConnection() {}

func (c *recordingDNSClient) snapshot() (queries int, subnet string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.queries, c.subnet
}

func exchangeType(t *testing.T, c dnsClient, qType uint16) *D.Msg {
	t.Helper()
	query := new(D.Msg)
	query.SetQuestion("share.example.", qType)
	msg, err := c.ExchangeContext(context.Background(), query)
	if err != nil {
		t.Fatalf("exchange %s: %v", D.TypeToString[qType], err)
	}
	return msg
}

func hasAnswerType(msg *D.Msg, rrType uint16) bool {
	return slices.ContainsFunc(msg.Answer, func(rr D.RR) bool { return rr.Header().Rrtype == rrType })
}

// clientLayers lists the client types from the outermost wrapper to the transport.
func clientLayers(c dnsClient) []string {
	var layers []string
	for {
		layers = append(layers, fmt.Sprintf("%T", c))
		wrapper, ok := c.(interface{ Unwrap() dnsClient })
		if !ok {
			return layers
		}
		c = wrapper.Unwrap()
	}
}

func clientAddresses(clients []dnsClient) []string {
	addresses := make([]string, 0, len(clients))
	for _, c := range clients {
		addresses = append(addresses, c.Address())
	}
	return addresses
}

func withParam(ns NameServer, key, value string) NameServer {
	params := map[string]string{}
	maps.Copy(params, ns.Params)
	params[key] = value
	ns.Params = params
	return ns
}

func TestWrapperParamsShareTransport(t *testing.T) {
	const address = "share-transport"
	upstream := &recordingDNSClient{}
	t.Cleanup(RegisterTailscaleDnsClient(address, upstream))

	cases := []struct {
		params  map[string]string
		subnet  string
		a, aaaa bool
	}{
		{params: nil, a: true, aaaa: true},
		{params: map[string]string{"ecs": "198.51.100.0/24"}, subnet: "198.51.100.0/24", a: true, aaaa: true},
		{params: map[string]string{"ecs": "203.0.113.0/24", "ecs-override": "true"}, subnet: "203.0.113.0/24", a: true, aaaa: true},
		{params: map[string]string{"disable-ipv6": "true"}, a: true},
		{params: map[string]string{"disable-ipv4": "true"}, aaaa: true},
		{params: map[string]string{"disable-qtype-28": "true", "ecs": "198.51.100.7"}, subnet: "198.51.100.7/32", a: true},
		{params: map[string]string{"disable-qtype-65": "true"}, a: true, aaaa: true},
	}

	// Which name server builds the transport depends on the order, and a
	// transport found below wrappers must not bring them along.
	for _, reversed := range []bool{false, true} {
		t.Run(fmt.Sprintf("reversed=%t", reversed), func(t *testing.T) {
			ordered := slices.Clone(cases)
			if reversed {
				slices.Reverse(ordered)
			}
			servers := make([]NameServer, 0, len(ordered))
			for _, tc := range ordered {
				servers = append(servers, NameServer{Net: "tailscale", Addr: address, Params: tc.params})
			}

			rs := NewResolver(Config{Main: servers})
			if len(rs.main) != len(ordered) {
				t.Fatalf("clients = %d, want %d", len(rs.main), len(ordered))
			}
			transport := unwrapClient(rs.main[0])

			for i, tc := range ordered {
				client := rs.main[i]
				if unwrapClient(client) != transport {
					t.Errorf("params %v: transport is not shared", tc.params)
				}
				fresh := transform(servers[i:i+1], nil)[0]
				if got, want := clientLayers(client), clientLayers(fresh); !slices.Equal(got, want) {
					t.Errorf("params %v: layers = %v, want %v", tc.params, got, want)
				}

				msg := exchangeType(t, client, D.TypeTXT)
				if _, subnet := upstream.snapshot(); subnet != tc.subnet {
					t.Errorf("params %v: subnet = %q, want %q", tc.params, subnet, tc.subnet)
				}
				if got := hasAnswerType(msg, D.TypeA); got != tc.a {
					t.Errorf("params %v: A in answer = %t, want %t", tc.params, got, tc.a)
				}
				if got := hasAnswerType(msg, D.TypeAAAA); got != tc.aaaa {
					t.Errorf("params %v: AAAA in answer = %t, want %t", tc.params, got, tc.aaaa)
				}

				for qType, allowed := range map[uint16]bool{D.TypeA: tc.a, D.TypeAAAA: tc.aaaa} {
					before, _ := upstream.snapshot()
					exchangeType(t, client, qType)
					after, _ := upstream.snapshot()
					if (after > before) != allowed {
						t.Errorf("params %v: %s query sent = %t, want %t", tc.params, D.TypeToString[qType], after > before, allowed)
					}
				}
			}
		})
	}
}

func TestWrapperParamsShareTransportAcrossLists(t *testing.T) {
	for _, base := range []NameServer{
		{Net: "", Addr: "192.0.2.53:53", ProxyName: "proxy"},
		{Net: "tls", Addr: "192.0.2.53:853", Params: map[string]string{"skip-cert-verify": "true"}},
		{Net: "https", Addr: "https://192.0.2.53:443/dns-query", PreferH3: true},
		{Net: "quic", Addr: "192.0.2.53:853"},
	} {
		t.Run("net="+base.Net, func(t *testing.T) {
			rs := NewResolver(Config{
				Main:         []NameServer{base},
				Fallback:     []NameServer{withParam(base, "ecs", "198.51.100.0/24")},
				Policy:       []Policy{{Domain: "policy.example", NameServers: []NameServer{withParam(base, "disable-ipv6", "true")}}},
				ProxyServer:  []NameServer{withParam(base, "disable-ipv4", "true")},
				DirectServer: []NameServer{withParam(base, "disable-qtype-65", "true")},
			})
			want := unwrapClient(rs.main[0])
			for name, clients := range map[string][]dnsClient{
				"fallback": rs.fallback,
				"policy":   rs.policyClients,
				"proxy":    rs.ProxyResolver.main,
				"direct":   rs.DirectResolver.main,
			} {
				if len(clients) != 1 || unwrapClient(clients[0]) != want {
					t.Errorf("%s clients = %v, want the transport of main", name, clientAddresses(clients))
				}
			}
		})
	}
}

func TestTransportParamsDoNotShare(t *testing.T) {
	base := NameServer{
		Net:       "tls",
		Addr:      "dns.example:853",
		ProxyName: "proxy-a",
		Params:    map[string]string{"ecs": "198.51.100.0/24"},
	}
	otherProxy, noProxy, otherAddr, otherNet, preferH3 := base, base, base, base, base
	otherProxy.ProxyName = "proxy-b"
	noProxy.ProxyName = ""
	otherAddr.Addr = "dns.example:8853"
	otherNet.Net = "quic"
	preferH3.PreferH3 = true

	for name, changed := range map[string]NameServer{
		"disable-reuse":    withParam(base, "disable-reuse", "true"),
		"skip-cert-verify": withParam(base, "skip-cert-verify", "true"),
		"name-cert-verify": withParam(base, "name-cert-verify", "other.example"),
		"h3":               withParam(base, "h3", "true"),
		"unknown param":    withParam(base, "disable-other", "true"),
		"proxy name":       otherProxy,
		"without proxy":    noProxy,
		"address":          otherAddr,
		"network":          otherNet,
		"prefer h3":        preferH3,
	} {
		t.Run(name, func(t *testing.T) {
			for _, servers := range [][]NameServer{{base, changed}, {changed, base}} {
				rs := NewResolver(Config{Main: servers})
				if len(rs.main) != 2 {
					t.Fatalf("clients = %d, want 2", len(rs.main))
				}
				if unwrapClient(rs.main[0]) == unwrapClient(rs.main[1]) {
					t.Fatal("different transport settings share one client")
				}
			}
		})
	}

	// The same key with another value is a different transport as well.
	if withParam(base, "disable-reuse", "true").transportEqual(withParam(base, "disable-reuse", "false")) {
		t.Fatal("different disable-reuse values compare as the same transport")
	}
}

// uncomparableProxyAdapter makes == on the interface panic when used by value.
type uncomparableProxyAdapter struct {
	C.ProxyAdapter
	_ []string
}

func TestTransportEqualProxyAdapter(t *testing.T) {
	ns := NameServer{Net: "tls", Addr: "dns.example:853"}

	ns.ProxyAdapter = uncomparableProxyAdapter{}
	if ns.transportEqual(ns) {
		t.Fatal("uncomparable proxy adapters must not share a transport")
	}

	ns.ProxyAdapter = &uncomparableProxyAdapter{}
	if !ns.transportEqual(withParam(ns, "disable-ipv6", "true")) {
		t.Fatal("the same proxy adapter should share a transport")
	}
	other := ns
	other.ProxyAdapter = &uncomparableProxyAdapter{}
	if ns.transportEqual(other) {
		t.Fatal("different proxy adapters must not share a transport")
	}
}

type uncomparableDNSClient struct {
	dnsClient
	_ []string
}

func TestAppendTransportsDeduplicates(t *testing.T) {
	first, second := &recordingDNSClient{}, &recordingDNSClient{}
	got := appendTransports(nil,
		first,
		rewrapClient(first, map[string]string{"disable-ipv6": "true", "ecs": "198.51.100.0/24"}),
		second,
		first,
		newRCodeClient("refused"),
		newRCodeClient("refused"),
	)
	if len(got) != 3 || got[0] != dnsClient(first) || got[1] != dnsClient(second) {
		t.Fatalf("transports = %v, want first, second and one rcode client", clientAddresses(got))
	}

	odd := uncomparableDNSClient{dnsClient: first}
	if got := appendTransports(nil, odd, odd); len(got) != 2 {
		t.Fatalf("uncomparable clients = %d, want 2", len(got))
	}
}

func TestInvalidPolicyDomainIsSkippedWithWarning(t *testing.T) {
	previous := log.Level()
	log.SetLevel(log.WARNING)
	t.Cleanup(func() { log.SetLevel(previous) })

	const invalid = "*broken.policy.example"
	reason := trie.ValidateDomain(invalid)
	if reason == nil {
		t.Fatalf("%q should be invalid", invalid)
	}

	server := func(addr string) []NameServer { return []NameServer{{Net: "tls", Addr: addr}} }
	rs := NewResolver(Config{
		Main: server("192.0.2.1:853"),
		Policy: []Policy{
			{Domain: "+.earlier.example", NameServers: server("192.0.2.2:853")},
			{Domain: invalid, NameServers: server("192.0.2.3:853")},
			{Domain: "later.example", NameServers: server("192.0.2.4:853")},
		},
	})

	for host, want := range map[string]string{
		"www.earlier.example.": "tls://192.0.2.2:853",
		"later.example.":       "tls://192.0.2.4:853",
	} {
		query := new(D.Msg)
		query.SetQuestion(host, D.TypeA)
		if got := clientAddresses(rs.matchPolicy(query)); !slices.Equal(got, []string{want}) {
			t.Errorf("policy for %s = %v, want %s", host, got, want)
		}
	}
	if got, want := clientAddresses(rs.policyClients), []string{"tls://192.0.2.2:853", "tls://192.0.2.4:853"}; !slices.Equal(got, want) {
		t.Errorf("policy clients = %v, want %v", got, want)
	}
	if !slices.ContainsFunc(log.Recent(), func(entry log.RecentEntry) bool {
		return entry.Level == log.WARNING && strings.Contains(entry.Message, reason.Error())
	}) {
		t.Errorf("no warning with %q", reason)
	}

	onlyInvalid := NewResolver(Config{
		Main:   server("192.0.2.1:853"),
		Policy: []Policy{{Domain: invalid, NameServers: server("192.0.2.3:853")}},
	})
	if len(onlyInvalid.policy) != 0 || len(onlyInvalid.policyClients) != 0 {
		t.Errorf("policy = %d, clients = %d, want none", len(onlyInvalid.policy), len(onlyInvalid.policyClients))
	}
}
