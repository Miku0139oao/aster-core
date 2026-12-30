package trie_test

import (
	"strconv"
	"strings"
	"testing"

	"github.com/Miku0139oao/aster-core/component/trie"

	"github.com/stretchr/testify/assert"
	"golang.org/x/exp/slices"
)

func testDump(t *testing.T, tree *trie.DomainTrie[struct{}], set *trie.DomainSet) {
	var dataSrc []string
	tree.Foreach(func(domain string, data struct{}) bool {
		dataSrc = append(dataSrc, domain)
		return true
	})
	slices.Sort(dataSrc)
	var dataSet []string
	set.Foreach(func(key string) bool {
		dataSet = append(dataSet, key)
		return true
	})
	slices.Sort(dataSet)
	assert.Equal(t, dataSrc, dataSet)
}

func TestDomainSet(t *testing.T) {
	tree := trie.New[struct{}]()
	domainSet := []string{
		"baidu.com",
		"google.com",
		"www.google.com",
		"test.a.net",
		"test.a.oc",
		"Mijia Cloud",
		".qq.com",
		"+.cn",
	}

	for _, domain := range domainSet {
		assert.NoError(t, tree.Insert(domain, struct{}{}))
	}
	assert.False(t, tree.IsEmpty())
	set := tree.NewDomainSet()
	assert.NotNil(t, set)
	assert.True(t, set.Has("test.cn"))
	assert.True(t, set.Has("cn"))
	assert.True(t, set.Has("Mijia Cloud"))
	assert.True(t, set.Has("test.a.net"))
	assert.True(t, set.Has("www.qq.com"))
	assert.True(t, set.Has("google.com"))
	assert.False(t, set.Has("qq.com"))
	assert.False(t, set.Has("www.baidu.com"))
	testDump(t, tree, set)
}

func TestDomainSetComplexWildcard(t *testing.T) {
	tree := trie.New[struct{}]()
	domainSet := []string{
		"+.baidu.com",
		"+.a.baidu.com",
		"www.baidu.com",
		"+.bb.baidu.com",
		"test.a.net",
		"test.a.oc",
		"www.qq.com",
	}

	for _, domain := range domainSet {
		assert.NoError(t, tree.Insert(domain, struct{}{}))
	}
	assert.False(t, tree.IsEmpty())
	set := tree.NewDomainSet()
	assert.NotNil(t, set)
	assert.False(t, set.Has("google.com"))
	assert.True(t, set.Has("www.baidu.com"))
	assert.True(t, set.Has("test.test.baidu.com"))
	testDump(t, tree, set)
}

func TestDomainSetWildcard(t *testing.T) {
	tree := trie.New[struct{}]()
	domainSet := []string{
		"*.*.*.baidu.com",
		"www.baidu.*",
		"stun.*.*",
		"*.*.qq.com",
		"test.*.baidu.com",
		"*.apple.com",
	}

	for _, domain := range domainSet {
		assert.NoError(t, tree.Insert(domain, struct{}{}))
	}
	assert.False(t, tree.IsEmpty())
	set := tree.NewDomainSet()
	assert.NotNil(t, set)
	assert.True(t, set.Has("www.baidu.com"))
	assert.True(t, set.Has("test.test.baidu.com"))
	assert.True(t, set.Has("test.test.qq.com"))
	assert.True(t, set.Has("stun.ab.cd"))
	assert.False(t, set.Has("test.baidu.com"))
	assert.False(t, set.Has("www.google.com"))
	assert.False(t, set.Has("a.www.google.com"))
	assert.False(t, set.Has("test.qq.com"))
	assert.False(t, set.Has("test.test.test.qq.com"))
	testDump(t, tree, set)
}

func TestDomainSetWildcardFallbackAtEnd(t *testing.T) {
	tree := trie.New[struct{}]()
	assert.NoError(t, tree.Insert("*", struct{}{}))
	assert.NoError(t, tree.Insert("a.a", struct{}{}))

	set := tree.NewDomainSet()
	assert.NotNil(t, set)
	assert.True(t, set.Has("a"))
	assert.True(t, set.Has("b"))
	assert.True(t, set.Has("a.a"))
	assert.False(t, set.Has("a.a.a"))
}

// TestDomainSetWildcardShadow covers literal branches that start like a query
// but end elsewhere: they must neither hide a wildcard match nor create one.
func TestDomainSetWildcardShadow(t *testing.T) {
	tests := []struct {
		patterns []string
		hit      string
		miss     string
	}{
		{
			patterns: []string{"*.example.com", "dead.a.example.com"},
			hit:      "a.example.com",
			miss:     "b.a.example.com",
		},
		{
			patterns: []string{"*.*.example.com", "dead.*.a.example.com", "dead.b.a.example.com"},
			hit:      "b.a.example.com",
			miss:     "a.example.com",
		},
		{
			patterns: []string{"*.*.*.example.com", "*.a.example.com"},
			hit:      "b.c.a.example.com",
			miss:     "d.b.c.a.example.com",
		},
	}
	for _, test := range tests {
		tree := trie.New[struct{}]()
		var builder trie.DomainSetBuilder
		for _, pattern := range test.patterns {
			assert.NoError(t, tree.Insert(pattern, struct{}{}))
			assert.NoError(t, builder.Insert(pattern))
		}
		assert.NotNilf(t, tree.Search(test.hit), "trie %q", test.patterns)
		assert.Nilf(t, tree.Search(test.miss), "trie %q", test.patterns)
		for _, set := range []*trie.DomainSet{tree.NewDomainSet(), builder.Build()} {
			assert.Truef(t, set.Has(test.hit), "patterns %q query %q", test.patterns, test.hit)
			assert.Falsef(t, set.Has(test.miss), "patterns %q query %q", test.patterns, test.miss)
		}
	}
}

func TestDomainSetCase(t *testing.T) {
	tree := trie.New[struct{}]()
	for _, domain := range []string{"example.com", "+.mixed.example.org"} {
		assert.NoError(t, tree.Insert(domain, struct{}{}))
	}
	set := tree.NewDomainSet()
	assert.NotNil(t, set)
	assert.True(t, set.Has("EXAMPLE.COM"))
	assert.True(t, set.Has("ExAmPlE.cOm"))
	assert.True(t, set.Has("WWW.MIXED.EXAMPLE.ORG"))
	assert.False(t, set.Has("EXAMPLE.NET"))
}

// TestDomainSetUnicode covers keys that are not ASCII, which take a different
// path than the byte-wise one because the set is built with rune-wise reversal.
func TestDomainSetUnicode(t *testing.T) {
	tree := trie.New[struct{}]()
	for _, domain := range []string{"中文.example", "+.测试.cn"} {
		assert.NoError(t, tree.Insert(domain, struct{}{}))
	}
	set := tree.NewDomainSet()
	assert.NotNil(t, set)
	assert.True(t, set.Has("中文.example"))
	assert.True(t, set.Has("www.测试.cn"))
	assert.False(t, set.Has("日本語.example"))
}

func TestDomainSetForeach(t *testing.T) {
	tree := trie.New[struct{}]()
	for _, domain := range []string{".example.com", "+.example.org", "example.net"} {
		assert.NoError(t, tree.Insert(domain, struct{}{}))
	}
	set := tree.NewDomainSet()
	var keys []string
	set.Foreach(func(key string) bool {
		keys = append(keys, key)
		return true
	})
	assert.ElementsMatch(t, []string{".example.com", ".example.org", "example.org", "example.net"}, keys)

	rebuilt := trie.New[struct{}]()
	for _, key := range keys {
		assert.NoError(t, rebuilt.Insert(key, struct{}{}))
	}
	rebuiltSet := rebuilt.NewDomainSet()
	assert.NotNil(t, rebuiltSet)
	for _, set := range []*trie.DomainSet{set, rebuiltSet} {
		for domain, expected := range map[string]bool{
			"example.com":     false,
			"www.example.com": true,
			"example.org":     true,
			"www.example.org": true,
			"example.net":     true,
			"www.example.net": false,
		} {
			assert.Equal(t, expected, set.Has(domain), domain)
		}
	}
}

func TestDomainSetOversizedKey(t *testing.T) {
	tree := trie.New[struct{}]()
	assert.NoError(t, tree.Insert("+.example.com", struct{}{}))
	set := tree.NewDomainSet()
	assert.NotNil(t, set)

	var builder strings.Builder
	for builder.Len() < 300 {
		builder.WriteString("label.")
	}
	assert.True(t, set.Has(builder.String()+"example.com"))
	assert.False(t, set.Has(builder.String()+"example.net"))
}

func TestDomainSetHasMatchesTrie(t *testing.T) {
	tree := trie.New[struct{}]()
	domains := []string{
		"example.com", "+.google.com", "*.apple.com", "stun.*.*",
		"www.baidu.com", "+.cn", ".qq.com", "Mijia Cloud", "中文.example",
	}
	for i := 0; i < 200; i++ {
		domains = append(domains, strconv.Itoa(i)+".range.example.net")
	}
	for _, domain := range domains {
		assert.NoError(t, tree.Insert(domain, struct{}{}))
	}
	set := tree.NewDomainSet()
	assert.NotNil(t, set)
	queries := []string{
		"example.com", "EXAMPLE.COM", "www.google.com", "a.b.apple.com",
		"stun.ab.cd", "www.baidu.com", "test.cn", "www.qq.com", "Mijia Cloud",
		"中文.example", "42.range.example.net", "no-such.example.org",
		"qq.com", "apple.com", "a.a.a",
	}
	for _, q := range queries {
		assert.Equalf(t, tree.Search(q) != nil, set.Has(q), "query %q", q)
	}
}

func BenchmarkDomainSetHas(b *testing.B) {
	tree := trie.New[struct{}]()
	for i := 0; i < 10000; i++ {
		assert.NoError(b, tree.Insert("+."+strconv.Itoa(i)+".example.com", struct{}{}))
	}
	set := tree.NewDomainSet()

	// Keys are split by length because the Go compiler only keeps a
	// non-constant sized allocation off the heap up to 32 bytes, so hostnames
	// longer than that used to take a different path.
	benchmarks := []struct {
		name string
		keys []string
	}{
		{"short", []string{
			"www.4242.example.com",
			"a.b.c.9999.example.com",
			"no-such-host.example.net",
			"WWW.1234.EXAMPLE.COM",
		}},
		{"long", []string{
			"ec2-52-201-13-44.compute-1.4242.example.com",
			"prod-eu-west-1-api.metrics.9999.example.com",
			"abcdef123456.dualstack.us-east-1.elb.example.net",
			"EC2-52-201-13-44.COMPUTE-1.1234.EXAMPLE.COM",
		}},
	}
	for _, benchmark := range benchmarks {
		b.Run(benchmark.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				set.Has(benchmark.keys[i%len(benchmark.keys)])
			}
		})
	}
}
