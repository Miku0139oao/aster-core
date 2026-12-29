package config

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIssueCollectorStopsAtFirstError(t *testing.T) {
	issues := &issueCollector{}
	err := errors.New("unsupported type")

	assert.Same(t, err, issues.fail("proxies[2]", "HK-02", "ss", err))
	assert.Same(t, err, issues.failItem("proxies[2]", "HK-02", err))

	located := issues.failAt("dns.nameserver[1]", err)
	assert.EqualError(t, located, "dns.nameserver[1]: unsupported type")
	assert.ErrorIs(t, located, err)

	rule := issues.failRule("rules[3]", "DOMAIN,example.com,HK", err)
	assert.EqualError(t, rule, "rules[3] [DOMAIN,example.com,HK] error: unsupported type")
	assert.ErrorIs(t, rule, err)

	assert.Empty(t, issues.issues)

	// Warnings are kept in this mode as well.
	issues.warn("hosts", "", "", "the entry is ignored")
	assert.Equal(t, []Issue{
		{Severity: SeverityWarning, Path: "hosts", Message: "the entry is ignored"},
	}, issues.issues)
}

func TestIssueCollectorKeepsGoing(t *testing.T) {
	issues := &issueCollector{keepGoing: true}
	err := errors.New("unsupported type")

	assert.NoError(t, issues.fail("proxies[2]", "HK-02", "ss", err))
	assert.NoError(t, issues.failItem("proxies[3]", "HK-03", err))
	assert.NoError(t, issues.failAt("dns.nameserver[1]", err))
	assert.NoError(t, issues.failRule("rules[3]", "DOMAIN,example.com,HK", err))
	issues.warn("hosts", "", "", "the entry is ignored")

	assert.Equal(t, []Issue{
		{Severity: SeverityError, Path: "proxies[2]", Message: `"HK-02": unsupported type`, Hint: "ss"},
		{Severity: SeverityError, Path: "proxies[3]", Message: `"HK-03": unsupported type`},
		{Severity: SeverityError, Path: "dns.nameserver[1]", Message: "unsupported type"},
		{Severity: SeverityError, Path: "rules[3]", Message: `"DOMAIN,example.com,HK": unsupported type`},
		{Severity: SeverityWarning, Path: "hosts", Message: "the entry is ignored"},
	}, issues.issues)
}

func TestIssueCollectorFailedNames(t *testing.T) {
	issues := &issueCollector{}
	assert.False(t, issues.hasFailed(kindProxy, "ads"))

	issues.markFailed(kindRuleProvider, "ads")
	assert.True(t, issues.hasFailed(kindRuleProvider, "ads"))
	assert.False(t, issues.hasFailed(kindProxy, "ads"))
	assert.False(t, issues.hasFailed(kindRuleProvider, "ad"))
}

func TestIssueCollectorMissingReference(t *testing.T) {
	searches := 0
	missing := &notFoundError{kindProxy, "HK-1", "proxy [HK-1] not found", func() []string {
		searches++
		return []string{"DIRECT", "HK-01"}
	}}

	t.Run("first error", func(t *testing.T) {
		searches = 0
		issues := &issueCollector{}
		issues.markFailed(kindProxy, "HK-1")
		assert.Same(t, missing, issues.failItem("rules[0]", "", missing))
		assert.Zero(t, searches, "a hint is only needed when issues are recorded")
	})

	t.Run("suggestion", func(t *testing.T) {
		searches = 0
		issues := &issueCollector{keepGoing: true}
		for i := range 3 {
			require.NoError(t, issues.failItem(elementPath("rules", i), "", missing))
		}
		require.Len(t, issues.issues, 3)
		for _, issue := range issues.issues {
			assert.Equal(t, "HK-01", issue.Hint)
			assert.Equal(t, "proxy [HK-1] not found", issue.Message)
		}
		assert.Equal(t, 1, searches, "the same name should be searched for once")
	})

	t.Run("item that failed itself", func(t *testing.T) {
		issues := &issueCollector{keepGoing: true}
		issues.markFailed(kindProxy, "HK-1")
		assert.NoError(t, issues.failItem("rules[0]", "", missing))
		assert.NoError(t, issues.failAt("tunnels[0]", missing))
		assert.NoError(t, issues.failRule("rules[1]", "MATCH,HK-1", missing))
		assert.Empty(t, issues.issues)
	})
}

func TestIssueCollectorResolve(t *testing.T) {
	root := parseTestDocument(t, `mode: rule
proxies:
  - name: a
  - name: b
dns:
  enable: true
`)
	issues := &issueCollector{keepGoing: true}
	issues.warn("made.up", "", "", "no position")
	issues.warn("dns.enable", "", "", "last")
	issues.warn("proxies[1].type", "", "", "closest parent")
	issues.warn("proxies[1].name", "", "", "same position")
	issues.warn("mode", "", "", "first")
	issues.warn("", "", "", "no path")
	issues.resolve(root)

	type position struct {
		message      string
		line, column int
	}
	positions := make([]position, 0, len(issues.issues))
	for _, issue := range issues.issues {
		positions = append(positions, position{issue.Message, issue.Line, issue.Column})
	}
	assert.Equal(t, []position{
		{"first", 1, 1},
		{"closest parent", 4, 5},
		{"same position", 4, 5},
		{"last", 6, 3},
		{"no position", 0, 0},
		{"no path", 0, 0},
	}, positions)
}
