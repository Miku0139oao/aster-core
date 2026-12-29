package provider

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"

	"github.com/Miku0139oao/aster-core/common/yaml"
)

// referenceRulesParseYAML decodes the whole document first.
func referenceRulesParseYAML(buf []byte, strategy ruleStrategy) (ruleStrategy, error) {
	schema := &RulePayload{}
	if err := yaml.Unmarshal(bytes.TrimSpace(buf), schema); err == nil {
		if len(schema.Payload) > 0 && len(schema.Rules) > 0 {
			return rulesParseYAMLLines(buf, strategy)
		}
		rules := schema.Payload
		if len(rules) == 0 {
			rules = schema.Rules
		}
		if len(rules) == 0 {
			if bytes.IndexByte(buf, '\n') < 0 {
				return nil, ErrNoPayload
			}
			return rulesParseYAMLLines(buf, strategy)
		}
		insertParsedRules(strategy, rules)
		return strategy, nil
	}
	if bytes.IndexByte(buf, '\n') < 0 {
		return nil, ErrNoPayload
	}
	return rulesParseYAMLLines(buf, strategy)
}

type recordingStrategy struct {
	providerTestStrategy
	rules    []string
	finished bool
}

func (s *recordingStrategy) Insert(rule string) { s.rules = append(s.rules, rule) }
func (s *recordingStrategy) FinishInsert()      { s.finished = true }

// compareYAMLWithReference reports whether buf took the fast path, and an error
// when the result differs from decoding the whole document.
func compareYAMLWithReference(buf []byte) (fast bool, err error) {
	rules, fast := rulesParseYAMLFast(buf)
	if fast {
		var got []string
		for rule := range rules {
			got = append(got, string(rule))
		}
		schema := &RulePayload{}
		if err := yaml.Unmarshal(bytes.TrimSpace(buf), schema); err != nil {
			return fast, fmt.Errorf("fast path accepted an invalid document: %w", err)
		}
		if len(schema.Payload) > 0 && len(schema.Rules) > 0 {
			return fast, errors.New("fast path accepted a document with two lists")
		}
		want := schema.Payload
		if len(want) == 0 {
			want = schema.Rules
		}
		if !slices.Equal(got, want) {
			return fast, fmt.Errorf("fast path read %q, want %q", got, want)
		}
	}

	var got, want recordingStrategy
	_, gotErr := rulesParseYAML(buf, &got)
	_, wantErr := referenceRulesParseYAML(buf, &want)
	if !errors.Is(gotErr, wantErr) {
		return fast, fmt.Errorf("parsing returned %v, want %v", gotErr, wantErr)
	}
	if got.finished != want.finished || !slices.Equal(got.rules, want.rules) {
		return fast, fmt.Errorf("parsing inserted %q (finished: %v), want %q (finished: %v)", got.rules, got.finished, want.rules, want.finished)
	}
	return fast, nil
}

var simpleYAMLValues = []string{
	"example.com",
	"+.example.com",
	".example.net",
	"sub.*.example.org",
	"xn--fiqs8s",
	"-dash.example",
	"_under.example",
	"10-0.example",
	"2026-12.example",
	"0x1.example",
	"1.ee",
	"a  b",
	"a -b - c",
	"x:y",
	"nullable.example",
	"DOMAIN,example.com",
	"DOMAIN-SUFFIX,example.com,no-resolve",
	"PROCESS-NAME,Google Chrome",
	"IP-CIDR,10.0.0.0/8",
	"IP-CIDR6,2001:db8::/32,no-resolve",
	"1.1.1.0/24",
	"1.1.1.1",
	"::1/128",
	"2001:db8::/32",
	"'+.example.com'",
	`"*.example.com"`,
	"'*'",
	"''",
	`""`,
	"' padded '",
	"'a: b # c'",
	"'- nested'",
	"'中文.example'",
	`"null"`,
	"'~'",
	"'123'",
	`"[x], {y} & !z | > % @"`,
}

var simpleYAMLComments = []string{
	"",
	"#",
	" comment",
	" 規則清單 🎉",
	" > Telegram & [others] | {more} !",
	" NAME: value",
	"payload:",
	"  - example.com",
	" 'unbalanced \" quotes \\",
	" null",
}

// randomSimpleYAML returns a document the fast path has to accept.
func randomSimpleYAML(rng *rand.Rand) []byte {
	newline := "\n"
	if rng.Intn(4) == 0 {
		newline = "\r\n"
	}
	spaces := func(limit int) string { return strings.Repeat(" ", rng.Intn(limit)) }

	var b strings.Builder
	filler := func() {
		for lines := rng.Intn(5) - 2; lines > 0; lines-- {
			b.WriteString(spaces(6))
			if rng.Intn(2) == 0 {
				b.WriteString("#" + simpleYAMLComments[rng.Intn(len(simpleYAMLComments))])
			}
			b.WriteString(newline)
		}
	}
	filler()
	b.WriteString([]string{"payload:", "rules:"}[rng.Intn(2)] + spaces(3) + newline)
	indent := spaces(5)
	items := 1 + rng.Intn(8)
	for i := 0; i < items; i++ {
		filler()
		b.WriteString(indent + "- " + spaces(3) + simpleYAMLValues[rng.Intn(len(simpleYAMLValues))] + spaces(3))
		if i < items-1 {
			b.WriteString(newline)
		}
	}
	if rng.Intn(4) != 0 {
		b.WriteString(newline)
		filler()
	}
	return []byte(b.String())
}

// mutateYAML makes a few small edits that often change the meaning.
func mutateYAML(rng *rand.Rand, buf []byte) []byte {
	fragments := []string{
		"\t", "\r", "\n", "\r\n", " ", "  ", "#", " #", ":", ": ", "-", "- ", ",", ".", "+", "*", "/", "_",
		"'", `"`, `\`, "&a ", "!", "|", ">", "[", "]", "{", "}", "%", "@", "`", "~", "=", "0", "e",
		"null", "true", "---", "---\n", "...\n", "payload:\n", "rules:\n",
		"\u0085", "\u00a0", "\u2028", "\u2029", "\ufeff", "\ufffd", "\xff", "\x7f",
	}
	for edits := 1 + rng.Intn(3); edits > 0; edits-- {
		start := rng.Intn(len(buf) + 1)
		end := min(len(buf), start+rng.Intn(3))
		var insert []byte
		if rng.Intn(4) != 0 {
			insert = []byte(fragments[rng.Intn(len(fragments))])
		}
		buf = slices.Concat(buf[:start], insert, buf[end:])
	}
	return buf
}

func TestYAMLFastPathMatchesReference(t *testing.T) {
	const (
		firstSeed = 20261227
		documents = 2000
		mutations = 10
	)
	mutatedFast := 0
	for seed := int64(firstSeed); seed < firstSeed+documents; seed++ {
		rng := rand.New(rand.NewSource(seed))
		buf := randomSimpleYAML(rng)
		fast, err := compareYAMLWithReference(buf)
		if err != nil {
			t.Fatalf("seed %d: %v\ndocument: %q", seed, err, buf)
		}
		if !fast {
			t.Fatalf("seed %d: a simple list did not take the fast path\ndocument: %q", seed, buf)
		}
		for i := 0; i < mutations; i++ {
			mutated := mutateYAML(rng, buf)
			if _, fast := rulesParseYAMLFast(mutated); !fast {
				continue // left to the parser the reference uses
			}
			mutatedFast++
			if _, err := compareYAMLWithReference(mutated); err != nil {
				t.Fatalf("seed %d mutation %d: %v\ndocument: %q", seed, i, err, mutated)
			}
		}
	}
	if mutatedFast == 0 {
		t.Fatal("no edited document took the fast path")
	}
}

func TestYAMLFastPathLeavesOtherDocuments(t *testing.T) {
	documents := map[string]string{
		"empty":                    "",
		"no list":                  "# comment\n",
		"empty list":               "payload:\n",
		"empty list with comment":  "payload:\n  # none\n",
		"flow list":                "payload: [example.com, example.org]\n",
		"flow list on one line":    "payload: [example.com, example.org]",
		"text":                     "example.com\n",
		"two lists":                "payload:\n  - a.example\nrules:\n  - b.example\n",
		"repeated list":            "payload:\n  - a.example\npayload:\n  - b.example\n",
		"other key before":         "name: test\npayload:\n  - a.example\n",
		"other key after":          "payload:\n  - a.example\nname: test\n",
		"unknown key":              "domains:\n  - a.example\n",
		"quoted key":               "\"payload\":\n  - a.example\n",
		"indented key":             "  payload:\n    - a.example\n",
		"scalar instead of list":   "payload: a.example\n",
		"byte order mark":          "\ufeffpayload:\n  - a.example\n",
		"document start":           "---\npayload:\n  - a.example\n",
		"document end":             "payload:\n  - a.example\n...\n",
		"directive":                "%YAML 1.2\n---\npayload:\n  - a.example\n",
		"tab indentation":          "payload:\n\t- a.example\n",
		"trailing tab":             "payload:\n  - a.example\t\n",
		"tab in comment":           "# a\tb\npayload:\n  - a.example\n",
		"trailing comment":         "payload:\n  - a.example # comment\n",
		"comment after quotes":     "payload:\n  - 'a.example' # comment\n",
		"comment after key":        "payload: # comment\n  - a.example\n",
		"mapping item":             "payload:\n  - a: b\n",
		"mapping item without key": "payload:\n  - a:\n",
		"nested list":              "payload:\n  - - a.example\n",
		"empty item":               "payload:\n  -\n  - a.example\n",
		"blank item":               "payload:\n  -  \n  - a.example\n",
		"continued item":           "payload:\n  - a\n    b\n",
		"deeper item":              "payload:\n  - a\n   - b\n",
		"shallower item":           "payload:\n   - a\n  - b\n",
		"missing space":            "payload:\n  -a.example\n",
		"alias":                    "payload:\n  - *.example.com\n",
		"anchor":                   "payload:\n  - &a a.example\n",
		"tag":                      "payload:\n  - !!str a.example\n",
		"literal block":            "payload:\n  - |\n    a.example\n",
		"folded block":             "payload:\n  - >\n    a.example\n",
		"flow item":                "payload:\n  - [a, b]\n",
		"flow mapping":             "payload:\n  - {a: b}\n",
		"leading comma":            "payload:\n  - ,a\n",
		"escaped single quote":     "payload:\n  - 'it''s'\n",
		"escape sequence":          "payload:\n  - \"a\\x2eexample\"\n",
		"backslash":                "payload:\n  - 'DOMAIN-REGEX,^a\\.example$'\n",
		"other characters":         "payload:\n  - DOMAIN-REGEX,^ad[0-9]$\n",
		"unterminated quote":       "payload:\n  - 'a.example\n",
		"text after quotes":        "payload:\n  - 'a' b\n",
		"null":                     "payload:\n  - null\n  - a.example\n",
		"tilde":                    "payload:\n  - ~\n  - a.example\n",
		"boolean":                  "payload:\n  - true\n",
		"integer":                  "payload:\n  - 123\n",
		"signed integer":           "payload:\n  - -5\n",
		"hexadecimal":              "payload:\n  - 0xFF\n",
		"float":                    "payload:\n  - 1.50\n",
		"exponent":                 "payload:\n  - 1e3\n",
		"infinity":                 "payload:\n  - +.inf\n",
		"date":                     "payload:\n  - 2026-12-27\n",
		"date and time":            "payload:\n  - 2026-12-27 10:00:00\n",
		"control character":        "# a\x01b\npayload:\n  - a.example\n",
		"not UTF-8":                "# a\xffb\npayload:\n  - a.example\n",
		"next line character":      "# a\u0085b\npayload:\n  - a.example\n",
		"line separator":           "# a\u2028b\npayload:\n  - a.example\n",
		"separator in quotes":      "payload:\n  - 'a\u2029b'\n",
		"carriage returns only":    "payload:\r  - a.example\r",
		"extra carriage return":    "payload:\n  - a.example\r\r\n",
	}
	for name, document := range documents {
		t.Run(name, func(t *testing.T) {
			fast, err := compareYAMLWithReference([]byte(document))
			if err != nil {
				t.Fatal(err)
			}
			if fast {
				t.Fatalf("%q took the fast path", document)
			}
		})
	}
}

func TestYAMLFastPathStopsEarly(t *testing.T) {
	rules, ok := rulesParseYAMLFast([]byte("payload:\n  - a.example\n  - b.example\n"))
	if !ok {
		t.Fatal("a simple list did not take the fast path")
	}
	var got []string
	rules(func(rule []byte) bool {
		got = append(got, string(rule))
		return false
	})
	if !slices.Equal(got, []string{"a.example"}) {
		t.Fatalf("got %q", got)
	}
}

func FuzzYAMLFastPath(f *testing.F) {
	for seed := int64(1); seed <= 20; seed++ {
		f.Add(randomSimpleYAML(rand.New(rand.NewSource(seed))))
	}
	f.Fuzz(func(t *testing.T, buf []byte) {
		if _, fast := rulesParseYAMLFast(buf); !fast {
			t.Skip()
		}
		if _, err := compareYAMLWithReference(buf); err != nil {
			t.Fatalf("%v\ndocument: %q", err, buf)
		}
	})
}
