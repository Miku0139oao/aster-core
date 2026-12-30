package http

import (
	"errors"
	URL "net/url"
	"strings"
)

const (
	redactedInvalidURL = "<invalid URL>"

	// invalidLocationPrefix starts the cause the HTTP client reports for a
	// redirect it cannot follow. The rest of that message quotes the address, and
	// the client offers no error value to match on.
	invalidLocationPrefix = "failed to parse Location header"
)

var (
	errInvalidURL      = errors.New("invalid URL")
	errInvalidLocation = errors.New(invalidLocationPrefix)
)

// RedactURL returns a form of raw that is safe for logs and API responses. Only
// the scheme and the host survive; user info and fragment are removed, any path
// becomes "/***" and any query becomes "?***".
func RedactURL(raw string) string {
	parsed, err := URL.Parse(raw)
	if err != nil || parsed.Host == "" {
		return redactedInvalidURL
	}
	var b strings.Builder
	if parsed.Scheme != "" {
		b.WriteString(parsed.Scheme)
		b.WriteByte(':')
	}
	b.WriteString("//")
	b.WriteString(parsed.Host)
	if parsed.Path != "" {
		b.WriteString("/***")
	}
	if parsed.RawQuery != "" || parsed.ForceQuery {
		b.WriteString("?***")
	}
	return b.String()
}

// RedactURLError returns err with the address of its *url.Error replaced by the
// result of RedactURL. The wrapped cause is kept, so errors.Is and errors.As
// still work. Causes of parse failures, including those of a redirect target, are
// replaced as well because they quote parts of the original address. Text added
// around the *url.Error by outer wrappers is dropped. Other errors are returned
// unchanged.
func RedactURLError(err error) error {
	var urlErr *URL.Error
	if !errors.As(err, &urlErr) {
		return err
	}
	redacted := &URL.Error{Op: urlErr.Op, URL: RedactURL(urlErr.URL), Err: urlErr.Err}
	switch {
	case urlErr.Op == "parse":
		redacted.Err = errInvalidURL
	case urlErr.Err != nil && strings.HasPrefix(urlErr.Err.Error(), invalidLocationPrefix):
		redacted.Err = errInvalidLocation
	}
	return redacted
}
