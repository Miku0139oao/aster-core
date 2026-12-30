package route

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Response headers that report a partial success. Browsers can only read them
// when they are listed in the exposed headers of the CORS configuration.
const (
	// headerRestartRequired lists, separated by commas, the names of controller
	// settings that were changed but need a restart or SIGHUP to take effect.
	headerRestartRequired = "X-Aster-Restart-Required"

	// headerWarning explains which part of an otherwise successful request
	// failed. It contains no line breaks and at most 512 bytes.
	headerWarning = "X-Aster-Warning"
)

const maxWarningHeaderBytes = 512

// warningText joins warnings into a single line that is valid as the value of
// headerWarning. It never cuts a UTF-8 sequence in half.
func warningText(warnings []string) string {
	text := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.Join(warnings, "; "))
	if len(text) <= maxWarningHeaderBytes {
		return text
	}
	end := maxWarningHeaderBytes
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}
