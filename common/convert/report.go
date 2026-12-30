package convert

import (
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/Miku0139oao/aster-core/log"
)

const (
	// maxSchemeLen keeps text that merely precedes "://" out of the report.
	maxSchemeLen = 32
	// maxLoggedSkips limits the detail lines logged for one subscription.
	maxLoggedSkips = 10
	// minPartLength is the shortest word that counts as a part of a credential.
	minPartLength = 6
)

// Reasons reported in Skipped. They are logged as they are, so they must never
// contain any part of a link.
const (
	reasonMissingScheme         = "missing link scheme"
	reasonInvalidScheme         = "invalid link scheme"
	reasonUnsupportedScheme     = "unsupported link scheme"
	reasonMalformedLink         = "malformed link"
	reasonMissingHost           = "missing server host"
	reasonMissingPort           = "missing server port"
	reasonInvalidPort           = "invalid server port"
	reasonPortProtocolMismatch  = "port and protocol lists do not match"
	reasonMissingName           = "missing node name"
	reasonMissingRealityKey     = "missing REALITY public key"
	reasonInvalidBase64         = "invalid base64 content"
	reasonInvalidJSON           = "invalid JSON content"
	reasonInvalidCredentials    = "invalid credentials"
	reasonInvalidEarlyData      = "invalid WebSocket early data size"
	reasonUnsupportedParameters = "invalid or unsupported link parameters"
)

// Skipped describes a subscription line that produced no proxy, or only some of
// the proxies it lists. It never contains any part of the link besides its
// scheme.
type Skipped struct {
	// Line is the 1-based line number after base64 decoding.
	Line int
	// Scheme is the lower-case link scheme, empty when the line has none.
	Scheme string
	// Reason is a fixed English phrase without user data.
	Reason string
}

// validScheme reports whether a lower-case scheme follows the URI syntax and is
// short enough to be a scheme instead of arbitrary text.
func validScheme(scheme string) bool {
	if scheme == "" || len(scheme) > maxSchemeLen {
		return false
	}
	for i := 0; i < len(scheme); i++ {
		c := scheme[i]
		if c >= 'a' && c <= 'z' {
			continue
		}
		if i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.') {
			continue
		}
		return false
	}
	return true
}

// DescribeError returns the message of err, or a fixed phrase when it repeats
// any value of proxy other than its name, type and server. The proxy is a
// mapping converted from a link, whose values must not be logged.
func DescribeError(err error, proxy map[string]any) string {
	message := strings.ToLower(err.Error())
	for key, value := range proxy {
		switch key {
		case "name", "type":
			continue
		case "server":
			// Some links hide the credentials in what is taken for the host.
			if server, ok := value.(string); ok && !strings.Contains(server, "@") {
				continue
			}
		}
		if repeatsValue(message, value) {
			return "invalid options"
		}
	}
	return err.Error()
}

// repeatsValue reports whether the lower-case message contains a string of
// value, as it is or quoted, or a part of it such as one key of a list.
func repeatsValue(message string, value any) bool {
	switch value := value.(type) {
	case string:
		if value == "" {
			return false
		}
		value = strings.ToLower(value)
		quoted := strconv.Quote(value)
		if strings.Contains(message, value) || strings.Contains(message, quoted[1:len(quoted)-1]) {
			return true
		}
		words := strings.FieldsFunc(message, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
		return slices.ContainsFunc(words, func(word string) bool {
			return len(word) >= minPartLength && strings.Contains(value, word)
		})
	case []string:
		return slices.ContainsFunc(value, func(item string) bool { return repeatsValue(message, item) })
	case []any:
		return slices.ContainsFunc(value, func(item any) bool { return repeatsValue(message, item) })
	case map[string]any:
		for _, item := range value {
			if repeatsValue(message, item) {
				return true
			}
		}
	}
	return false
}

// logSkipped logs the first skipped lines and the total.
func logSkipped(skipped []Skipped) {
	if len(skipped) == 0 {
		return
	}
	for _, item := range skipped[:min(len(skipped), maxLoggedSkips)] {
		if item.Scheme == "" {
			log.Warnln("[Convert] skipped line %d: %s", item.Line, item.Reason)
		} else {
			log.Warnln("[Convert] skipped line %d (%s): %s", item.Line, item.Scheme, item.Reason)
		}
	}
	log.Warnln("[Convert] %d lines skipped in total", len(skipped))
}
