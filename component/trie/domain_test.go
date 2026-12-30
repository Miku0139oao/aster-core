package trie_test

import (
	"fmt"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/Miku0139oao/aster-core/component/trie"

	"github.com/stretchr/testify/assert"
)

var localIP = netip.AddrFrom4([4]byte{127, 0, 0, 1})

func TestTrie_Basic(t *testing.T) {
	tree := trie.New[netip.Addr]()
	domains := []string{
		"example.com",
		"google.com",
		"localhost",
	}

	for _, domain := range domains {
		assert.NoError(t, tree.Insert(domain, localIP))
	}

	node := tree.Search("example.com")
	assert.NotNil(t, node)
	assert.True(t, node.Data() == localIP)
	assert.NotNil(t, tree.Insert("", localIP))
	assert.Nil(t, tree.Search(""))
	assert.NotNil(t, tree.Search("localhost"))
	assert.Nil(t, tree.Search("www.google.com"))
}

func TestTrie_Wildcard(t *testing.T) {
	tree := trie.New[netip.Addr]()
	domains := []string{
		"*.example.com",
		"sub.*.example.com",
		"*.dev",
		".org",
		".example.net",
		".apple.*",
		"+.foo.com",
		"+.stun.*.*",
		"+.stun.*.*.*",
		"+.stun.*.*.*.*",
		"stun.l.google.com",
	}

	for _, domain := range domains {
		assert.NoError(t, tree.Insert(domain, localIP))
	}

	assert.NotNil(t, tree.Search("sub.example.com"))
	assert.NotNil(t, tree.Search("sub.foo.example.com"))
	assert.NotNil(t, tree.Search("test.org"))
	assert.NotNil(t, tree.Search("test.example.net"))
	assert.NotNil(t, tree.Search("test.apple.com"))
	assert.NotNil(t, tree.Search("test.foo.com"))
	assert.NotNil(t, tree.Search("foo.com"))
	assert.NotNil(t, tree.Search("global.stun.website.com"))
	assert.Nil(t, tree.Search("foo.sub.example.com"))
	assert.Nil(t, tree.Search("foo.example.dev"))
	assert.Nil(t, tree.Search("example.com"))
}

func TestTrie_Priority(t *testing.T) {
	tree := trie.New[int]()
	domains := []string{
		".dev",
		"example.dev",
		"*.example.dev",
		"test.example.dev",
	}

	assertFn := func(domain string, data int) {
		node := tree.Search(domain)
		assert.NotNil(t, node)
		assert.Equal(t, data, node.Data())
	}

	for idx, domain := range domains {
		assert.NoError(t, tree.Insert(domain, idx+1))
	}

	assertFn("test.dev", 1)
	assertFn("foo.bar.dev", 1)
	assertFn("example.dev", 2)
	assertFn("foo.example.dev", 3)
	assertFn("test.example.dev", 4)
}

func TestTrie_Boundary(t *testing.T) {
	tree := trie.New[netip.Addr]()
	assert.NoError(t, tree.Insert("*.dev", localIP))

	assert.NotNil(t, tree.Insert(".", localIP))
	assert.NotNil(t, tree.Insert("..dev", localIP))
	assert.Nil(t, tree.Search("dev"))
}

func TestTrie_WildcardBoundary(t *testing.T) {
	tree := trie.New[netip.Addr]()
	assert.NoError(t, tree.Insert("+.*", localIP))
	assert.NoError(t, tree.Insert("stun.*.*.*", localIP))

	assert.NotNil(t, tree.Search("example.com"))
}

func TestTrie_InvalidWildcardPlacement(t *testing.T) {
	valid := []string{"+.example.com", "*.example.com", "+.*", "stun.*.*.*", "*", "a.*", "*.a"}
	for _, domain := range valid {
		tree := trie.New[netip.Addr]()
		assert.NoErrorf(t, tree.Insert(domain, localIP), "should accept %q", domain)
	}

	invalid := []string{"stun.+", "a.+.b", "a.+", "+", "+.+.com", "a+b.com", "a*b.com", "*a.com", "a*.com"}
	for _, domain := range invalid {
		tree := trie.New[netip.Addr]()
		assert.ErrorIsf(t, tree.Insert(domain, localIP), trie.ErrInvalidDomain, "should reject %q", domain)
	}

	queries := []string{"example.com", "a.example.com", "com", "x.com", "za.com", "anything.at.all"}
	for _, domain := range valid {
		tree := trie.New[netip.Addr]()
		assert.NoError(t, tree.Insert(domain, localIP))
		set := tree.NewDomainSet()
		for _, query := range queries {
			assert.Equalf(t, tree.Search(query) != nil, set != nil && set.Has(query), "pattern %q query %q", domain, query)
		}
	}
}

func TestTrie_Foreach(t *testing.T) {
	tree := trie.New[int]()
	domainList := []string{
		"google.com",
		"stun.*.*.*",
		"test.*.google.com",
		"+.baidu.com",
		"*.baidu.com",
		"*.*.baidu.com",
		"baidu.com",
		".example.org",
	}
	for index, domain := range domainList {
		assert.NoError(t, tree.Insert(domain, index))
	}
	rebuilt := trie.New[int]()
	values := make(map[string]int)
	tree.Foreach(func(domain string, data int) bool {
		assert.NotContains(t, values, domain)
		values[domain] = data
		assert.NoError(t, rebuilt.Insert(domain, data))
		return true
	})
	assert.Equal(t, map[string]int{
		"google.com":        0,
		"stun.*.*.*":        1,
		"test.*.google.com": 2,
		".baidu.com":        3,
		"*.baidu.com":       4,
		"*.*.baidu.com":     5,
		"baidu.com":         6,
		".example.org":      7,
	}, values)
	for _, tree := range []*trie.DomainTrie[int]{tree, rebuilt} {
		for domain, expected := range map[string]int{"google.com": 0, "baidu.com": 6, "a.b.c.baidu.com": 3, "www.example.org": 7} {
			node := tree.Search(domain)
			if assert.NotNil(t, node, domain) {
				assert.Equal(t, expected, node.Data(), domain)
			}
		}
		// A suffix-only rule must not gain an apex match when it is reinserted.
		assert.Nil(t, tree.Search("example.org"))
	}
}

func TestTrie_Space(t *testing.T) {
	validDomain := func(domain string) bool {
		_, ok := trie.ValidAndSplitDomain(domain)
		return ok
	}
	assert.True(t, validDomain("google.com"))
	assert.False(t, validDomain(" google.com"))
	assert.False(t, validDomain(" google.com "))
	assert.True(t, validDomain("Mijia Cloud"))
}

// validAndSplitDomainReference is the previous strings.Split-based
// implementation kept as the behavioural oracle for the zero-allocation scan.
func validAndSplitDomainReference(domain string) ([]string, bool) {
	if domain != "" && domain[len(domain)-1] == '.' {
		return nil, false
	}
	if domain != "" {
		if r, _ := utf8.DecodeRuneInString(domain); unicode.IsSpace(r) {
			return nil, false
		}
		if r, _ := utf8.DecodeLastRuneInString(domain); unicode.IsSpace(r) {
			return nil, false
		}
	}
	domain = strings.ToLower(domain)
	parts := strings.Split(domain, ".")
	if len(parts) == 1 {
		if parts[0] == "" {
			return nil, false
		}
	} else {
		for _, part := range parts[1:] {
			if part == "" {
				return nil, false
			}
		}
	}
	for i, part := range parts {
		if strings.Contains(part, "+") &&
			(part != "+" || i != 0 || len(parts) == 1) {
			return nil, false
		}
		if strings.Contains(part, "*") && part != "*" {
			return nil, false
		}
	}
	return parts, true
}

func domainDifferentialCorpus() []string {
	alphabet := []string{"a", ".", "*", "+", "A", " ", "é", "中", "-"}
	corpus := []string{""}
	level := []string{""}
	for n := 1; n <= 4; n++ {
		next := make([]string, 0, len(level)*len(alphabet))
		for _, prefix := range level {
			for _, r := range alphabet {
				next = append(next, prefix+r)
			}
		}
		corpus = append(corpus, next...)
		level = next
	}
	return append(corpus,
		".", "..", "a.", ".a", "a..b", "*.example.com", "+.example.com",
		"+", "*", "a.*", "*.a", "+.*", "a.*.b", "stun.+", "a.+", "+.+",
		"a*b.com", "a+b.com", "Mijia Cloud", " google.com", "google.com ",
		"\tgoogle.com", "google.com\n", "GOOGLE.COM", "Example.Com",
		"é.example", "中.国", "EXAMPLE.中", "*.", "+.", "sub.*.example.com",
	)
}

func TestValidAndSplitDomainMatchesReference(t *testing.T) {
	for _, domain := range domainDifferentialCorpus() {
		wantParts, wantOK := validAndSplitDomainReference(domain)
		gotParts, gotOK := trie.ValidAndSplitDomain(domain)
		if gotOK != wantOK || !reflect.DeepEqual(gotParts, wantParts) {
			t.Fatalf("ValidAndSplitDomain(%q) = %#v,%v; want %#v,%v", domain, gotParts, gotOK, wantParts, wantOK)
		}
		if gotOK && cap(gotParts) != cap(wantParts) {
			t.Fatalf("ValidAndSplitDomain(%q) cap = %d, want %d", domain, cap(gotParts), cap(wantParts))
		}
	}
}

func TestInvalidDomainReasons(t *testing.T) {
	tests := []struct {
		domain string
		reason string
	}{
		{"", "domain is empty"},
		{".", "trailing dot is not allowed"},
		{"example.com.", "trailing dot is not allowed"},
		{" example.com", "leading whitespace is not allowed"},
		{"example.com\t", "trailing whitespace is not allowed"},
		{"A..COM", "label 2 is empty"},
		{"..com", "label 2 is empty"},
		{"stun.+", `"+" wildcard is only allowed in the first label`},
		{"a.+.b", `"+" wildcard is only allowed in the first label`},
		{"+.+.com", `"+" wildcard is only allowed in the first label`},
		{"+", `"+" wildcard must be followed by another label`},
		{"a+b.com", `"+" wildcard must occupy the entire label 1`},
		{"a*b.com", `"*" wildcard must occupy the entire label 1`},
		{"www.*a.com", `"*" wildcard must occupy the entire label 2`},
	}
	for _, test := range tests {
		tree := trie.New[netip.Addr]()
		err := tree.Insert(test.domain, localIP)
		assert.ErrorIsf(t, err, trie.ErrInvalidDomain, "should reject %q", test.domain)
		assert.EqualError(t, err, fmt.Sprintf("invalid domain %q: %s", test.domain, test.reason))
		assert.Truef(t, tree.IsEmpty(), "rejected domain %q changed the trie", test.domain)
	}
}

// TestDomainLookupDoesNotAllocate also covers rejected queries: explaining an
// invalid domain is reserved for Insert and ValidateDomain.
func TestDomainLookupDoesNotAllocate(t *testing.T) {
	tree := trie.New[netip.Addr]()
	for _, domain := range []string{"*.example.com", "+.foo.com", "www.google.com"} {
		assert.NoError(t, tree.Insert(domain, localIP))
	}
	set := tree.NewDomainSet()
	queries := []struct {
		domain string
		hit    bool
	}{
		{"www.example.com", true},
		{"a.b.foo.com", true},
		{"www.google.com", true},
		{"www.unknown.dev", false},
		{"www..com", false},
		{"www.example.com.", false},
	}
	for _, query := range queries {
		var searchHit, setHit bool
		allocs := testing.AllocsPerRun(100, func() {
			searchHit = tree.Search(query.domain) != nil
			setHit = set.Has(query.domain)
		})
		assert.Zerof(t, allocs, "query %q allocates", query.domain)
		assert.Equalf(t, query.hit, searchHit, "Search(%q)", query.domain)
		assert.Equalf(t, query.hit, setHit, "Has(%q)", query.domain)
	}
}

var (
	benchmarkParts []string
	benchmarkValid bool
	benchmarkNode  *trie.Node[netip.Addr]
)

func BenchmarkValidAndSplitDomain(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		benchmarkParts, benchmarkValid = trie.ValidAndSplitDomain("www.example.com")
	}
}

func BenchmarkTrieSearch(b *testing.B) {
	tree := trie.New[netip.Addr]()
	rules := []string{"*.example.com", "+.foo.com", "www.google.com", "*.dev", "sub.*.example.com", ".org"}
	for _, rule := range rules {
		if err := tree.Insert(rule, localIP); err != nil {
			b.Fatal(err)
		}
	}
	tree.Optimize()
	queries := []string{"www.example.com", "sub.foo.com", "www.google.com", "www.unknown.dev"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchmarkNode = tree.Search(queries[i%len(queries)])
	}
}
