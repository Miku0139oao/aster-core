package config

import (
	"errors"
	"fmt"
	"sort"

	"github.com/Miku0139oao/aster-core/common/utils"
	"github.com/Miku0139oao/aster-core/common/yaml"
)

// The kinds of names one part of a configuration uses to refer to another, as
// passed to markFailed. Proxies and proxy groups share one namespace.
const (
	kindProxy         = "proxy"
	kindProxyProvider = "proxy-provider"
	kindRuleProvider  = "rule-provider"
	kindSubRule       = "sub-rule"
	kindListener      = "listener"
	kindSniffer       = "sniffer"
)

// issueCollector decides what a parse function does with a problem. The zero
// value hands the first error back to the caller, which is how a configuration
// is loaded. With keepGoing set errors are recorded instead and parsing goes on
// with the next item, which is how a configuration is checked. Warnings are
// recorded in both modes.
type issueCollector struct {
	keepGoing bool
	issues    []Issue
	failed    map[string]struct{}
	hints     map[string]string
}

// fail handles an error found at path. name is the user-chosen name of the item
// and hint a suggested replacement, both may be empty. When fail returns nil the
// caller continues with the next item, otherwise it returns the error, which is
// err itself.
func (c *issueCollector) fail(path, name, hint string, err error) error {
	if !c.keepGoing {
		return err
	}
	c.add(SeverityError, path, name, hint, err.Error())
	return nil
}

// failItem is fail for an error that may be a notFoundError. The closest
// existing name becomes the hint, and nothing is recorded when the item is only
// missing because it could not be parsed itself.
func (c *issueCollector) failItem(path, name string, err error) error {
	hint := ""
	var missing *notFoundError
	if c.keepGoing && errors.As(err, &missing) {
		if c.hasFailed(missing.kind, missing.name) {
			return nil
		}
		hint = c.closestName(missing)
	}
	return c.fail(path, name, hint, err)
}

// failAt is failItem for a value that has no name. The returned error starts
// with path.
func (c *issueCollector) failAt(path string, err error) error {
	if err := c.failItem(path, "", err); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// failRule is failItem for a rule. The returned error starts with path and the
// rule as it is written.
func (c *issueCollector) failRule(path, line string, err error) error {
	if err := c.failItem(path, line, err); err != nil {
		return fmt.Errorf("%s [%s] error: %w", path, line, err)
	}
	return nil
}

// warn records a problem that does not prevent the configuration from working.
func (c *issueCollector) warn(path, name, hint, message string) {
	c.add(SeverityWarning, path, name, hint, message)
}

func (c *issueCollector) add(severity Severity, path, name, hint, message string) {
	if name != "" {
		message = fmt.Sprintf("%q: %s", name, message)
	}
	c.issues = append(c.issues, Issue{Severity: severity, Path: path, Message: message, Hint: hint})
}

// markFailed remembers an item that could not be parsed, so that references to
// it are not reported as a second problem. kind separates the namespaces, for
// example kindProxy and kindRuleProvider.
func (c *issueCollector) markFailed(kind, name string) {
	if c.failed == nil {
		c.failed = make(map[string]struct{})
	}
	c.failed[kind+"\x00"+name] = struct{}{}
}

func (c *issueCollector) hasFailed(kind, name string) bool {
	_, ok := c.failed[kind+"\x00"+name]
	return ok
}

// closestName returns the existing name a missing one most likely stands for. A
// misspelled name can be used by thousands of rules, so the search is done once
// for each name.
func (c *issueCollector) closestName(missing *notFoundError) string {
	key := missing.kind + "\x00" + missing.name
	hint, ok := c.hints[key]
	if !ok {
		hint = utils.ClosestName(missing.name, missing.known())
		if c.hints == nil {
			c.hints = make(map[string]string)
		}
		c.hints[key] = hint
	}
	return hint
}

// resolve fills in the missing positions from the document the configuration was
// decoded from and sorts the issues by position. Issues without a position come
// last.
func (c *issueCollector) resolve(root *yaml.Node) {
	for i := range c.issues {
		issue := &c.issues[i]
		if issue.Line == 0 && issue.Path != "" {
			issue.Line, issue.Column = locate(root, issue.Path)
		}
	}
	sort.SliceStable(c.issues, func(i, j int) bool {
		a, b := c.issues[i], c.issues[j]
		if (a.Line == 0) != (b.Line == 0) {
			return a.Line != 0
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.Column < b.Column
	})
}

// notFoundError is a reference to a name that does not exist.
type notFoundError struct {
	kind    string
	name    string
	message string
	// known lists the names that do exist. It is only called to find a
	// suggestion.
	known func() []string
}

func (e *notFoundError) Error() string { return e.message }
