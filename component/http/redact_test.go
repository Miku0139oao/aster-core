package http

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
)

func TestRedactURL(t *testing.T) {
	for _, test := range []struct {
		name string
		raw  string
		want string
	}{
		{name: "path and query", raw: "https://example.com/sub/abc?token=SECRET", want: "https://example.com/***?***"},
		{name: "single path segment", raw: "https://example.com:8443/SECRET", want: "https://example.com:8443/***"},
		{name: "user info", raw: "https://user:SECRET@example.com/", want: "https://example.com/***"},
		{name: "host only", raw: "https://example.com", want: "https://example.com"},
		{name: "query without path", raw: "https://example.com?token=SECRET", want: "https://example.com?***"},
		{name: "empty query", raw: "https://example.com?", want: "https://example.com?***"},
		{name: "fragment", raw: "https://example.com/#SECRET", want: "https://example.com/***"},
		{name: "IPv6 host", raw: "http://[::1]:8080/SECRET", want: "http://[::1]:8080/***"},
		{name: "no scheme", raw: "//example.com/SECRET", want: "//example.com/***"},
		{name: "empty", raw: "", want: redactedInvalidURL},
		{name: "relative", raw: "/sub/SECRET", want: redactedInvalidURL},
		{name: "host without scheme", raw: "example.com/SECRET", want: redactedInvalidURL},
		{name: "opaque", raw: "mailto:SECRET", want: redactedInvalidURL},
		{name: "invalid escape", raw: "https://example.com/%zzSECRET", want: redactedInvalidURL},
		{name: "invalid port", raw: "https://example.com:SECRET/", want: redactedInvalidURL},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := RedactURL(test.raw); got != test.want {
				t.Fatalf("RedactURL(%q) = %q, want %q", test.raw, got, test.want)
			}
		})
	}
}

func TestRedactURLError(t *testing.T) {
	if err := RedactURLError(nil); err != nil {
		t.Fatalf("nil error became %v", err)
	}

	plain := errors.New("plain")
	if err := RedactURLError(plain); err != plain {
		t.Fatalf("unrelated error became %v", err)
	}

	const raw = "https://example.com/SECRET"
	original := &url.Error{Op: "Get", URL: raw, Err: context.DeadlineExceeded}
	err := RedactURLError(original)
	if got, want := err.Error(), `Get "https://example.com/***": context deadline exceeded`; got != want {
		t.Fatalf("error = %q, want %q", got, want)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error %v no longer wraps its cause", err)
	}
	if original.URL != raw {
		t.Fatalf("the original error was modified: %q", original.URL)
	}

	for _, address := range []string{
		"https://example.com:SECRET/",
		"https://example.com/%zzSECRET",
	} {
		_, parseErr := url.Parse(address)
		if parseErr == nil {
			t.Fatalf("address %q was expected to be invalid", address)
		}
		err := RedactURLError(parseErr)
		if strings.Contains(err.Error(), "SECRET") {
			t.Fatalf("parse error %q quotes the address", err)
		}
		var urlErr *url.Error
		if !errors.As(err, &urlErr) || urlErr.Op != "parse" {
			t.Fatalf("parse error became %#v", err)
		}
	}
}
