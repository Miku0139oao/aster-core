package config

import (
	"fmt"
	"strings"
)

// Severity classifies an Issue.
type Severity string

const (
	// SeverityError marks a problem that prevents the configuration from being
	// used.
	SeverityError Severity = "error"
	// SeverityWarning marks a problem that is ignored when the configuration is
	// applied.
	SeverityWarning Severity = "warning"
)

// Issue describes one problem found in a configuration. The JSON form is part
// of the output of "-t -test-format json".
type Issue struct {
	Severity Severity `json:"severity"`
	// Path is the location in the document, for example "proxies[37].type".
	Path string `json:"path,omitempty"`
	// Line and Column are 1-based and zero when the position is unknown.
	Line    int    `json:"line,omitempty"`
	Column  int    `json:"column,omitempty"`
	Message string `json:"message"`
	// Hint is the suggested replacement, if there is a close match.
	Hint string `json:"hint,omitempty"`
}

// Format renders the issue as "source:line:column: path: message", leaving out
// the parts that are unknown.
func (i Issue) Format(source string) string {
	var b strings.Builder
	b.WriteString(source)
	if i.Line > 0 {
		fmt.Fprintf(&b, ":%d", i.Line)
		if i.Column > 0 {
			fmt.Fprintf(&b, ":%d", i.Column)
		}
	}
	if b.Len() > 0 {
		b.WriteString(": ")
	}
	if i.Path != "" {
		b.WriteString(i.Path)
		b.WriteString(": ")
	}
	b.WriteString(i.Message)
	if i.Hint != "" {
		fmt.Fprintf(&b, " (did you mean %q?)", i.Hint)
	}
	return b.String()
}
