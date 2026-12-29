package dns

import (
	"github.com/Miku0139oao/aster-core/component/trie"
	C "github.com/Miku0139oao/aster-core/constant"
)

type dnsPolicy interface {
	Match(domain string) []dnsClient
	ResetConnection()
}

type domainTriePolicy struct {
	*trie.DomainTrie[[]dnsClient]
}

func (p domainTriePolicy) Match(domain string) []dnsClient {
	record := p.DomainTrie.Search(domain)
	if record != nil {
		return record.Data()
	}
	return nil
}

func (p domainTriePolicy) ResetConnection() {
	if p.DomainTrie == nil {
		return
	}
	p.DomainTrie.Foreach(func(_ string, clients []dnsClient) bool {
		for _, client := range clients {
			client.ResetConnection()
		}
		return true
	})
}

type domainMatcherPolicy struct {
	matcher    C.DomainMatcher
	dnsClients []dnsClient
}

func (p domainMatcherPolicy) Match(domain string) []dnsClient {
	if p.matcher.MatchDomain(domain) {
		return p.dnsClients
	}
	return nil
}

func (p domainMatcherPolicy) ResetConnection() {
	for _, client := range p.dnsClients {
		client.ResetConnection()
	}
}
