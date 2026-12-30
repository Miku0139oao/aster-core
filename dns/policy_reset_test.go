package dns

import (
	"sync/atomic"
	"testing"

	"github.com/Miku0139oao/aster-core/component/trie"
)

type countingResetClient struct {
	stubDNSClient
	resets atomic.Int32
}

func (c *countingResetClient) ResetConnection() { c.resets.Add(1) }

type policyMatcher string

func (m policyMatcher) MatchDomain(domain string) bool { return string(m) == domain }

func TestResetConnectionResetsPolicyClients(t *testing.T) {
	mainClient := &countingResetClient{stubDNSClient: stubDNSClient{addr: "main"}}
	trieClient := &countingResetClient{stubDNSClient: stubDNSClient{addr: "trie"}}
	matcherClient := &countingResetClient{stubDNSClient: stubDNSClient{addr: "matcher"}}

	triePolicy := trie.New[[]dnsClient]()
	if err := triePolicy.Insert("trie.example", []dnsClient{trieClient}); err != nil {
		t.Fatal(err)
	}
	if err := triePolicy.Insert("+.wild.example", []dnsClient{trieClient}); err != nil {
		t.Fatal(err)
	}
	triePolicy.Optimize()

	r := &Resolver{
		main: []dnsClient{mainClient},
		policy: []dnsPolicy{
			domainTriePolicy{triePolicy},
			domainMatcherPolicy{
				matcher:    policyMatcher("matcher.example"),
				dnsClients: []dnsClient{matcherClient},
			},
		},
		policyClients: []dnsClient{trieClient, matcherClient},
	}
	r.ResetConnection()

	if got := mainClient.resets.Load(); got != 1 {
		t.Fatalf("main client resets = %d, want 1", got)
	}
	if got := trieClient.resets.Load(); got == 0 {
		t.Fatal("trie policy client was not reset")
	}
	if got := matcherClient.resets.Load(); got != 1 {
		t.Fatalf("matcher policy client resets = %d, want 1", got)
	}
}
