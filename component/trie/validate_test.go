package trie_test

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/Miku0139oao/aster-core/component/trie"
)

// TestValidateDomainMatchesInsert checks that every entry point accepts the same
// patterns and gives the same explanation for the others.
func TestValidateDomainMatchesInsert(t *testing.T) {
	corpus := append(domainDifferentialCorpus(), "\xff", "a.\xff", "\xff..a", "\u3000a", "a\u3000", "a.b.c.d.e.f.g.h.i.*j")
	accepted, rejected := 0, 0
	for _, domain := range corpus {
		_, valid := trie.ValidAndSplitDomain(domain)
		err := trie.ValidateDomain(domain)
		treeErr := trie.New[struct{}]().Insert(domain, struct{}{})
		var builder trie.DomainSetBuilder
		builderErr := builder.Insert(domain)

		if valid {
			accepted++
			if err != nil || treeErr != nil || builderErr != nil {
				t.Fatalf("%q is valid: ValidateDomain = %v, DomainTrie.Insert = %v, DomainSetBuilder.Insert = %v", domain, err, treeErr, builderErr)
			}
			continue
		}

		rejected++
		if err == nil || treeErr == nil || builderErr == nil {
			t.Fatalf("%q is invalid: ValidateDomain = %v, DomainTrie.Insert = %v, DomainSetBuilder.Insert = %v", domain, err, treeErr, builderErr)
		}
		if !errors.Is(err, trie.ErrInvalidDomain) || !errors.Is(treeErr, trie.ErrInvalidDomain) || !errors.Is(builderErr, trie.ErrInvalidDomain) {
			t.Fatalf("errors for %q do not match ErrInvalidDomain: %v, %v, %v", domain, err, treeErr, builderErr)
		}
		if treeErr.Error() != err.Error() || builderErr.Error() != err.Error() {
			t.Fatalf("errors for %q differ: %q, %q, %q", domain, err, treeErr, builderErr)
		}
		reason, named := strings.CutPrefix(err.Error(), "invalid domain "+strconv.Quote(domain)+": ")
		if !named || reason == "" {
			t.Fatalf("error for %q does not name the domain and the reason: %q", domain, err)
		}
		if reason == "unsupported pattern" {
			t.Fatalf("rejection of %q is not explained", domain)
		}
	}
	if accepted == 0 || rejected == 0 {
		t.Fatalf("corpus is too narrow: accepted=%d rejected=%d", accepted, rejected)
	}
}
