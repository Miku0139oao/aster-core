package trie

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/Miku0139oao/aster-core/common/utils"
)

type referenceQueueElt struct{ s, e, col int }

// referenceNewDomainSet is the previous construction, kept as the behavioural
// oracle: the trie removes repeated patterns, and a single queue retains every
// node until the whole set is written.
func referenceNewDomainSet(t *DomainTrie[struct{}]) *DomainSet {
	reserveDomains := make([]string, 0)
	t.Foreach(func(domain string, _ struct{}) bool {
		if domain[0] == domainStepByte {
			domain = complexWildcard + domain
		}
		reserveDomains = append(reserveDomains, utils.Reverse(domain))
		return true
	})
	sort.Strings(reserveDomains)
	keys := reserveDomains
	if len(keys) == 0 {
		return nil
	}
	ss := &DomainSet{}
	lIdx := 0

	queue := []referenceQueueElt{{0, len(keys), 0}}
	for i := 0; i < len(queue); i++ {
		elt := queue[i]
		if elt.col == len(keys[elt.s]) {
			elt.s++
			setBit(&ss.leaves, i, 1)
		}

		for j := elt.s; j < elt.e; {
			frm := j
			for ; j < elt.e && keys[j][elt.col] == keys[frm][elt.col]; j++ {
			}
			queue = append(queue, referenceQueueElt{frm, j, elt.col + 1})
			ss.labels = append(ss.labels, keys[frm][elt.col])
			setBit(&ss.labelBitmap, lIdx, 0)
			lIdx++
		}
		setBit(&ss.labelBitmap, lIdx, 1)
		lIdx++
	}

	ss.init()
	return ss
}

// compareDomainSets reports the first difference in the serialized form or in
// the child index that lookups walk.
func compareDomainSets(got, want *DomainSet) error {
	if got == nil || want == nil {
		if got != want {
			return fmt.Errorf("got nil set: %t, want nil set: %t", got == nil, want == nil)
		}
		return nil
	}
	var gotBin, wantBin bytes.Buffer
	if err := got.WriteBin(&gotBin); err != nil {
		return err
	}
	if err := want.WriteBin(&wantBin); err != nil {
		return err
	}
	if !bytes.Equal(gotBin.Bytes(), wantBin.Bytes()) {
		return fmt.Errorf("binary output differs\n got: %x\nwant: %x", gotBin.Bytes(), wantBin.Bytes())
	}
	if !slices.Equal(got.childStart, want.childStart) {
		return fmt.Errorf("child index differs\n got: %v\nwant: %v", got.childStart, want.childStart)
	}
	return nil
}

func randomDomainLabel(r *rand.Rand) string {
	labels := [...]string{
		"a", "b", "c", "ab", "ba", "aB", "B", "com", "Net", "x-1",
		"mijia cloud", "中", "中文", "文中", "é", "É",
	}
	return labels[r.Intn(len(labels))]
}

func randomDomainPattern(r *rand.Rand) string {
	labels := make([]string, 1+r.Intn(4))
	for i := range labels {
		if r.Intn(5) == 0 {
			labels[i] = wildcard
		} else {
			labels[i] = randomDomainLabel(r)
		}
	}
	domain := strings.Join(labels, ".")
	switch r.Intn(10) {
	case 0, 1, 2:
		return "+." + domain
	case 3, 4:
		return "." + domain
	case 5:
		rejected := [...]string{
			"", "+", domain + ".", " " + domain, domain + " ",
			"a.." + domain, domain + ".+", "x*." + domain, "x+." + domain,
		}
		return rejected[r.Intn(len(rejected))]
	}
	return domain
}

func randomDomainPatterns(r *rand.Rand) []string {
	patterns := make([]string, 0, 40)
	for n := 1 + r.Intn(cap(patterns)); n > 0; n-- {
		if len(patterns) == 0 || r.Intn(4) != 0 {
			patterns = append(patterns, randomDomainPattern(r))
			continue
		}
		repeated := patterns[r.Intn(len(patterns))]
		if r.Intn(2) == 0 {
			repeated = strings.ToUpper(repeated)
		}
		patterns = append(patterns, repeated)
	}
	return patterns
}

// randomDomainQuery returns a plain domain that is likely to be near one of the
// patterns: wildcards are replaced, and labels may be added or changed.
func randomDomainQuery(r *rand.Rand, patterns []string) string {
	labels := strings.Split(patterns[r.Intn(len(patterns))], ".")
	if labels[0] == complexWildcard || labels[0] == dotWildcard {
		labels = labels[1:]
	}
	query := make([]string, 0, len(labels)+2)
	for n := r.Intn(3); n > 0; n-- {
		query = append(query, randomDomainLabel(r))
	}
	for _, label := range labels {
		plain := label != "" && !strings.ContainsAny(label, "*+") && strings.TrimSpace(label) == label
		if !plain || r.Intn(10) == 0 {
			label = randomDomainLabel(r)
		}
		query = append(query, label)
	}
	if len(query) == 0 {
		query = append(query, randomDomainLabel(r))
	}
	domain := strings.Join(query, ".")
	if r.Intn(4) == 0 {
		domain = strings.ToUpper(domain)
	}
	return domain
}

func TestDomainSetBuilderMatchesTrie(t *testing.T) {
	const (
		firstSeed = 20261227
		rounds    = 2000
		queries   = 40
	)
	var rejected, repeated, hits, misses int
	for seed := int64(firstSeed); seed < firstSeed+rounds; seed++ {
		r := rand.New(rand.NewSource(seed))
		patterns := randomDomainPatterns(r)

		tree := New[struct{}]()
		var builder DomainSetBuilder
		for _, pattern := range patterns {
			before := len(builder.keys)
			treeErr := tree.Insert(pattern, struct{}{})
			builderErr := builder.Insert(pattern)
			if (treeErr == nil) != (builderErr == nil) {
				t.Fatalf("seed %d: pattern %q: builder error %v, trie error %v", seed, pattern, builderErr, treeErr)
			}
			if builderErr == nil {
				continue
			}
			rejected++
			if !errors.Is(builderErr, ErrInvalidDomain) || builderErr.Error() != treeErr.Error() {
				t.Fatalf("seed %d: pattern %q: builder error %q, trie error %q", seed, pattern, builderErr, treeErr)
			}
			if len(builder.keys) != before {
				t.Fatalf("seed %d: rejected pattern %q changed the builder", seed, pattern)
			}
		}
		if builder.IsEmpty() != tree.IsEmpty() {
			t.Fatalf("seed %d: builder empty: %t, trie empty: %t", seed, builder.IsEmpty(), tree.IsEmpty())
		}
		unique := slices.Clone(builder.keys)
		slices.Sort(unique)
		if len(slices.Compact(unique)) < len(builder.keys) {
			repeated++
		}

		want := referenceNewDomainSet(tree)
		if err := compareDomainSets(tree.NewDomainSet(), want); err != nil {
			t.Fatalf("seed %d: NewDomainSet for %q: %v", seed, patterns, err)
		}
		got := builder.Build()
		if err := compareDomainSets(got, want); err != nil {
			t.Fatalf("seed %d: Build for %q: %v", seed, patterns, err)
		}
		if !builder.IsEmpty() {
			t.Fatalf("seed %d: builder is not empty after Build", seed)
		}

		for range queries {
			query := randomDomainQuery(r, patterns)
			wantHit := tree.Search(query) != nil
			if wantHit {
				hits++
			} else {
				misses++
			}
			if referenceHit := want.Has(query); referenceHit != wantHit {
				t.Fatalf("seed %d: query %q for %q: reference set = %t, trie = %t", seed, query, patterns, referenceHit, wantHit)
			}
			if gotHit := got.Has(query); gotHit != wantHit {
				t.Fatalf("seed %d: query %q for %q: built set = %t, trie = %t", seed, query, patterns, gotHit, wantHit)
			}
		}
	}
	if rejected == 0 || repeated == 0 || hits == 0 || misses == 0 {
		t.Fatalf("generated input is too narrow: rejected=%d repeated=%d hits=%d misses=%d", rejected, repeated, hits, misses)
	}
}

func TestDomainSetBuilderLifecycle(t *testing.T) {
	var missing *DomainSetBuilder
	if !missing.IsEmpty() {
		t.Fatal("nil builder is not empty")
	}

	var builder DomainSetBuilder
	if !builder.IsEmpty() {
		t.Fatal("zero builder is not empty")
	}
	if err := builder.Insert("invalid..example"); !errors.Is(err, ErrInvalidDomain) {
		t.Fatalf("Insert error = %v, want ErrInvalidDomain", err)
	}
	if !builder.IsEmpty() {
		t.Fatal("rejected pattern was kept")
	}
	if set := builder.Build(); set != nil || set.Has("example.com") {
		t.Fatal("empty builder returned a set")
	}

	insert := func(domains ...string) {
		t.Helper()
		for _, domain := range domains {
			if err := builder.Insert(domain); err != nil {
				t.Fatal(err)
			}
		}
	}
	check := func(set *DomainSet, want map[string]bool) {
		t.Helper()
		for domain, hit := range want {
			if set.Has(domain) != hit {
				t.Errorf("Has(%q) = %t, want %t", domain, !hit, hit)
			}
		}
	}

	insert("+.example.com", "example.com", "+.EXAMPLE.com", ".example.org")
	first := builder.Build()
	firstWant := map[string]bool{
		"example.com":     true,
		"www.example.com": true,
		"example.org":     false,
		"www.example.org": true,
		"other.example":   false,
	}
	check(first, firstWant)
	var patterns []string
	first.Foreach(func(pattern string) bool {
		patterns = append(patterns, pattern)
		return true
	})
	slices.Sort(patterns)
	if want := []string{".example.com", ".example.org", "example.com"}; !slices.Equal(patterns, want) {
		t.Errorf("Foreach patterns = %q, want %q", patterns, want)
	}

	if !builder.IsEmpty() {
		t.Fatal("builder is not empty after Build")
	}
	insert("other.example")
	check(builder.Build(), map[string]bool{"other.example": true, "example.com": false})
	check(first, firstWant)

	insert("discard.example")
	builder.Reset()
	if !builder.IsEmpty() || builder.Build() != nil {
		t.Fatal("Reset kept a pattern")
	}
}

var benchmarkBuiltSet *DomainSet

func BenchmarkDomainSetBuild(b *testing.B) {
	suffixes := [...]string{
		"google.com", "github.io", "cloudflare.net", "mozilla.org",
		"amazonaws.com", "apple.com", "telegram.org", "example.co.uk",
	}
	domains := make([]string, 10000)
	for i := range domains {
		domain := strconv.Itoa(i) + "." + suffixes[i%len(suffixes)]
		switch i % 20 {
		case 0:
			domains[i] = domain
		case 1:
			domains[i] = "." + domain
		case 2:
			domains[i] = "*." + domain
		case 3:
			domains[i] = "stun.*." + domain
		default:
			domains[i] = "+." + domain
		}
		if i%50 == 49 {
			domains[i] = domains[i-1]
		}
	}

	b.Run("old", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			tree := New[struct{}]()
			for _, domain := range domains {
				if err := tree.Insert(domain, struct{}{}); err != nil {
					b.Fatal(err)
				}
			}
			benchmarkBuiltSet = referenceNewDomainSet(tree)
		}
	})
	b.Run("new", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			var builder DomainSetBuilder
			for _, domain := range domains {
				if err := builder.Insert(domain); err != nil {
					b.Fatal(err)
				}
			}
			benchmarkBuiltSet = builder.Build()
		}
	})
}
