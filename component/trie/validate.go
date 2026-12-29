package trie

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ValidateDomain reports whether domain is an acceptable pattern for Insert.
// The returned error matches ErrInvalidDomain and says why it was rejected.
func ValidateDomain(domain string) error {
	var stack [8]string
	if _, valid := splitDomainTo(domain, stack[:0]); valid {
		return nil
	}
	return explainInvalidDomain(domain)
}

// explainInvalidDomain describes why splitDomainTo rejected domain. Call it only
// after a failed validation: it allocates, which lookups must not do.
func explainInvalidDomain(domain string) error {
	return fmt.Errorf("%w %q: %s", ErrInvalidDomain, domain, invalidDomainReason(domain))
}

func invalidDomainReason(domain string) string {
	if domain == "" {
		return "domain is empty"
	}
	if strings.HasSuffix(domain, domainStep) {
		return "trailing dot is not allowed"
	}
	if r, _ := utf8.DecodeRuneInString(domain); unicode.IsSpace(r) {
		return "leading whitespace is not allowed"
	}
	if r, _ := utf8.DecodeLastRuneInString(domain); unicode.IsSpace(r) {
		return "trailing whitespace is not allowed"
	}
	parts := strings.Split(domain, domainStep)
	for i, part := range parts {
		if part == "" && i > 0 {
			return fmt.Sprintf("label %d is empty", i+1)
		}
	}
	for i, part := range parts {
		if strings.Contains(part, complexWildcard) {
			switch {
			case part != complexWildcard:
				return fmt.Sprintf("%q wildcard must occupy the entire label %d", complexWildcard, i+1)
			case i != 0:
				return fmt.Sprintf("%q wildcard is only allowed in the first label", complexWildcard)
			case len(parts) == 1:
				return fmt.Sprintf("%q wildcard must be followed by another label", complexWildcard)
			}
		}
		if strings.Contains(part, wildcard) && part != wildcard {
			return fmt.Sprintf("%q wildcard must occupy the entire label %d", wildcard, i+1)
		}
	}
	return "unsupported pattern"
}
