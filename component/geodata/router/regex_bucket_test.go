package router_test

import (
	"testing"

	"github.com/Miku0139oao/aster-core/component/geodata/router"
)

// The TLD bucket in the succinct matcher must never drop a match the
// brute-force MPH matcher finds: bucketing is only sound when the extracted
// label is a necessary condition on the matched host.
func TestSuccinctRegexBucketingMatchesMph(t *testing.T) {
	cases := []struct {
		name    string
		pattern string
		hosts   []string
	}{
		{
			name:    "unanchored literal suffix",
			pattern: `.*\.googlevideo\.com`,
			hosts:   []string{"x.googlevideo.com.cn", "x.googlevideo.com", "googlevideo.com", "www.github.com"},
		},
		{
			name:    "unanchored prefix",
			pattern: `(^|\.)foo\.org`,
			hosts:   []string{"foo.org.example", "foo.org", "www.foo.org", "bar.org"},
		},
		{
			name:    "top level alternation",
			pattern: `a\.com$|b\.net$`,
			hosts:   []string{"a.com", "b.net", "c.org", "x.a.com", "a.com.example"},
		},
		{
			name:    "anchored tld",
			pattern: `(^|\.)13mei[5-7]\.buzz$`,
			hosts:   []string{"13mei5.buzz", "x.13mei6.buzz", "13mei5.buzz.example", "13mei8.buzz", "www.github.com"},
		},
		{
			name:    "unescaped dot wildcard",
			pattern: `(^|\.)foo.com$`,
			hosts:   []string{"foo.com", "x.foo.com", "fooXcom", "foo-com", "bar.fooXcom"},
		},
	}
	explicit := map[string]map[string]bool{
		`.*\.googlevideo\.com`: {"x.googlevideo.com.cn": true, "www.github.com": false},
		`(^|\.)foo\.org`:       {"foo.org.example": true, "bar.org": false},
		`a\.com$|b\.net$`:      {"a.com": true, "b.net": true, "c.org": false},
		`(^|\.)13mei[5-7]\.buzz$`: {
			"13mei5.buzz":    true,
			"x.13mei6.buzz":  true,
			"13mei8.buzz":    false,
			"www.github.com": false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			domains := []*router.Domain{{Type: router.Domain_Regex, Value: c.pattern}}
			succinct, err := router.NewSuccinctMatcherGroup(domains)
			if err != nil {
				t.Fatalf("NewSuccinctMatcherGroup(%q): %v", c.pattern, err)
			}
			mph, err := router.NewMphMatcherGroup(domains)
			if err != nil {
				t.Fatalf("NewMphMatcherGroup(%q): %v", c.pattern, err)
			}
			for _, host := range c.hosts {
				want := mph.ApplyDomain(host)
				if got := succinct.ApplyDomain(host); got != want {
					t.Errorf("pattern %q host %q: succinct=%v mph=%v", c.pattern, host, got, want)
				}
				if exp, ok := explicit[c.pattern][host]; ok && want != exp {
					t.Errorf("pattern %q host %q: mph=%v want %v", c.pattern, host, want, exp)
				}
			}
		})
	}
}

func TestSuccinctAnchoredRegexStillIndexed(t *testing.T) {
	tld, ok := router.RegexTLDForTest(`(^|\.)13mei[5-7]\.buzz$`)
	if !ok || tld != "buzz" {
		t.Fatalf("anchored regex should stay indexed, got (%q, %v)", tld, ok)
	}
	domains := []*router.Domain{{Type: router.Domain_Regex, Value: `(^|\.)13mei[5-7]\.buzz$`}}
	m, err := router.NewSuccinctMatcherGroup(domains)
	if err != nil {
		t.Fatal(err)
	}
	if !m.ApplyDomain("x.13mei6.buzz") {
		t.Fatal("anchored regex should match x.13mei6.buzz")
	}
	if m.ApplyDomain("x.13mei6.buzz.example") {
		t.Fatal("anchored regex should not match x.13mei6.buzz.example")
	}
}
