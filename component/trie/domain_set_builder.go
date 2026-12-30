package trie

import (
	"strings"

	"github.com/Miku0139oao/aster-core/common/utils"
)

// DomainSetBuilder collects domain patterns and builds a DomainSet without an
// intermediate DomainTrie. The zero value is ready to use. It is not safe for
// concurrent use.
type DomainSetBuilder struct {
	// keys holds the reversed patterns in insertion order. They may repeat.
	keys []string
}

// Insert adds a pattern with the same syntax and meaning as DomainTrie.Insert.
// A rejected pattern leaves the builder unchanged and returns the error of
// ValidateDomain.
func (b *DomainSetBuilder) Insert(domain string) error {
	var stack [8]string
	parts, valid := splitDomainTo(domain, stack[:0])
	if !valid {
		return explainInvalidDomain(domain)
	}

	// splitDomainTo lowercases the same way, so this is what joining the labels
	// again would return.
	pattern := strings.ToLower(domain)
	switch parts[0] {
	case complexWildcard:
		// "+.example.com" also matches example.com itself. Reversed, that key
		// is a prefix of the wildcard key, so both share one string.
		key := utils.Reverse(pattern)
		b.keys = append(b.keys, key[:len(key)-len(complexWildcard+domainStep)], key)
	case dotWildcard:
		// The set marks a suffix-only pattern with '+'; see NewDomainSet.
		b.keys = append(b.keys, utils.Reverse(complexWildcard+pattern))
	default:
		b.keys = append(b.keys, utils.Reverse(pattern))
	}
	return nil
}

// IsEmpty reports whether nothing was inserted. It is safe on a nil builder.
func (b *DomainSetBuilder) IsEmpty() bool {
	return b == nil || len(b.keys) == 0
}

// Reset drops every inserted pattern and releases the memory they used.
func (b *DomainSetBuilder) Reset() {
	b.keys = nil
}

// Build returns the set of all inserted patterns, or nil when there are none.
// The result is identical to DomainTrie.NewDomainSet for the same patterns.
// The builder is empty afterwards.
func (b *DomainSetBuilder) Build() *DomainSet {
	if b.IsEmpty() {
		return nil
	}
	keys := b.keys
	b.keys = nil
	return buildDomainSet(keys)
}
