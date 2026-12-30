package config

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIssueFormat(t *testing.T) {
	for _, test := range []struct {
		name   string
		source string
		issue  Issue
		want   string
	}{
		{
			"everything", "config.yaml",
			Issue{Path: "proxies[1].type", Line: 9, Column: 5, Message: "unknown type", Hint: "ss"},
			`config.yaml:9:5: proxies[1].type: unknown type (did you mean "ss"?)`,
		},
		{"no hint", "config.yaml", Issue{Path: "mode", Line: 1, Column: 7, Message: "invalid"}, "config.yaml:1:7: mode: invalid"},
		{"no column", "config.yaml", Issue{Line: 3, Message: "invalid YAML"}, "config.yaml:3: invalid YAML"},
		{"column without a line", "config.yaml", Issue{Column: 3, Message: "invalid"}, "config.yaml: invalid"},
		{"no position", "config.yaml", Issue{Path: "dns", Message: "invalid"}, "config.yaml: dns: invalid"},
		{"no source", "", Issue{Path: "dns", Message: "invalid"}, "dns: invalid"},
		{"only a message", "", Issue{Message: "invalid"}, "invalid"},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, test.issue.Format(test.source))
		})
	}
}

func TestIssueJSON(t *testing.T) {
	for _, test := range []struct {
		issue Issue
		want  string
	}{
		{
			Issue{Severity: SeverityError, Path: "proxies[37].type", Line: 120, Column: 5, Message: "invalid", Hint: "ss"},
			`{"severity":"error","path":"proxies[37].type","line":120,"column":5,"message":"invalid","hint":"ss"}`,
		},
		{
			Issue{Severity: SeverityWarning, Message: "ignored"},
			`{"severity":"warning","message":"ignored"}`,
		},
	} {
		encoded, err := json.Marshal(test.issue)
		require.NoError(t, err)
		assert.Equal(t, test.want, string(encoded))
	}
}
