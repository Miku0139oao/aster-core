package provider

import (
	"slices"
	"strings"
	"testing"

	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/stretchr/testify/assert"
)

func TestDomainStrategySkipsInvalidDomains(t *testing.T) {
	previousLevel := log.Level()
	log.SetLevel(log.WARNING)
	t.Cleanup(func() { log.SetLevel(previousLevel) })

	strategy := NewDomainStrategy()
	strategy.Reset()
	for _, domain := range []string{"a..skipped.example", "slash.example/path", "valid.example"} {
		strategy.Insert(domain)
	}
	strategy.FinishInsert()

	assert.Equal(t, 1, strategy.Count())
	assert.Nil(t, strategy.domainTrie)
	assert.True(t, strategy.Match(&C.Metadata{Host: "valid.example"}, C.RuleMatchHelper{}))
	for _, want := range []string{
		`invalid domain "a..skipped.example": label 2 is empty`,
		`invalid domain "slash.example/path": slash is not allowed`,
	} {
		assert.True(t, slices.ContainsFunc(log.Recent(), func(entry log.RecentEntry) bool {
			return strings.Contains(entry.Message, want)
		}), "no warning contains %q", want)
	}

	strategy.Reset()
	strategy.Insert("trailing.example.")
	strategy.FinishInsert()
	assert.Nil(t, strategy.domainSet)
	assert.Equal(t, 0, strategy.Count())
	assert.False(t, strategy.Match(&C.Metadata{Host: "valid.example"}, C.RuleMatchHelper{}))
}

func TestDomainStrategyDumpMrs(t *testing.T) {
	tests := []struct {
		name     string
		domains  []string
		expected []string
		queries  map[string]bool
	}{
		{
			"suffix-only",
			[]string{".example.com"},
			[]string{".example.com"},
			map[string]bool{"example.com": false, "www.example.com": true},
		},
		{
			"exact-only",
			[]string{"example.com"},
			[]string{"example.com"},
			map[string]bool{"example.com": true, "www.example.com": false},
		},
		{
			"merge-terminals",
			[]string{"example.com", ".example.com"},
			[]string{"+.example.com"},
			map[string]bool{"example.com": true, "www.example.com": true},
		},
		{
			"deduplicate",
			[]string{"+.example.com", "+.example.com", "example.com", ".example.com"},
			[]string{"+.example.com"},
			map[string]bool{"example.com": true, "www.example.com": true},
		},
		{
			"mixed",
			[]string{".example.com", "example.net", "example.org", ".example.org"},
			[]string{"+.example.org", ".example.com", "example.net"},
			map[string]bool{
				"example.com":     false,
				"www.example.com": true,
				"example.net":     true,
				"www.example.net": false,
				"example.org":     true,
				"www.example.org": true,
			},
		},
		{
			"wildcards",
			[]string{"*.example.com", "+.example.org", "test.*.google.com", ".test.*.google.com", ".example.net"},
			[]string{"*.example.com", "+.example.org", "+.test.*.google.com", ".example.net"},
			map[string]bool{
				"example.com":             false,
				"www.example.com":         true,
				"example.org":             true,
				"www.example.org":         true,
				"test.www.google.com":     true,
				"www.test.www.google.com": true,
				"example.net":             false,
				"www.example.net":         true,
			},
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			strategy := NewDomainStrategy()
			strategy.Reset()
			for _, domain := range testCase.domains {
				strategy.Insert(domain)
			}
			strategy.FinishInsert()
			rebuilt := NewDomainStrategy()
			rebuilt.Reset()
			var domains []string
			strategy.DumpMrs(func(domain string) bool {
				domains = append(domains, domain)
				rebuilt.Insert(domain)
				return true
			})
			rebuilt.FinishInsert()
			assert.Equal(t, testCase.expected, domains)
			for domain, expected := range testCase.queries {
				metadata := &C.Metadata{Host: domain}
				assert.Equal(t, expected, strategy.Match(metadata, C.RuleMatchHelper{}), domain)
				assert.Equal(t, expected, rebuilt.Match(metadata, C.RuleMatchHelper{}), domain)
			}
		})
	}
}

func TestDomainStrategyDumpMrsEarlyStop(t *testing.T) {
	strategy := NewDomainStrategy()
	strategy.Reset()
	for _, domain := range []string{"a.example.com", "b.example.com", "c.example.com"} {
		strategy.Insert(domain)
	}
	strategy.FinishInsert()

	count := 0
	strategy.DumpMrs(func(string) bool {
		count++
		return false
	})
	assert.Equal(t, 1, count)
}

// Provider domain rules are lowercased on insert by trie.ValidAndSplitDomain and
// matched through trie.DomainSet.Has, which folds ASCII case as it walks. No
// per-call lowering is needed, so this locks the behavior in.
func TestDomainStrategyFoldsHostCase(t *testing.T) {
	strategy := NewDomainStrategy()
	strategy.Reset()
	for _, domain := range []string{"example.com", ".suffix.example.org", "*.wild.example.net", "中文.example"} {
		strategy.Insert(domain)
	}
	strategy.FinishInsert()

	hosts := map[string]bool{
		"EXAMPLE.COM":            true,
		"WWW.SUFFIX.EXAMPLE.ORG": true,
		"www.wild.example.net":   true,
		"中文.EXAMPLE":             true,
		"www.中文.example":         false,
		"EXAMPLE.INVALID":        false,
	}
	for host, want := range hosts {
		metadata := &C.Metadata{Host: host}
		assert.Equal(t, want, strategy.Match(metadata, C.RuleMatchHelper{}), host)
	}
}
