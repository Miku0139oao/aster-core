package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Miku0139oao/aster-core/common/utils"
	"github.com/Miku0139oao/aster-core/component/age"
	"github.com/Miku0139oao/aster-core/config"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/hub/executor"
	"github.com/Miku0139oao/aster-core/log"
)

// maxPrintedWarnings limits the warnings of the text format. Errors and the JSON
// format are never cut.
const maxPrintedWarnings = 20

// checkResult is the output of "-t -test-format json".
type checkResult struct {
	// Valid matches the exit code, so it is false for warnings with -strict.
	Valid  bool           `json:"valid"`
	Source string         `json:"source"`
	Issues []config.Issue `json:"issues"`
}

// checkConfiguration validates the configuration without creating or applying
// it. Problems are logged, only the result is written to stdout.
func checkConfiguration(opts *options, stdin io.Reader, stdout io.Writer) int {
	src, content, unreadable := readForCheck(opts, stdin)
	label := src.name
	var issues []config.Issue
	if unreadable != nil {
		issues = []config.Issue{*unreadable}
	} else {
		if bytes.HasPrefix(content, []byte(age.FileHeader)) {
			label += " (decrypted)" // positions do not refer to the file itself
		}
		issues = executor.CheckBytes(content)
	}

	valid := !slices.ContainsFunc(issues, func(issue config.Issue) bool {
		return opts.strict || issue.Severity == config.SeverityError
	})
	code := exitOK
	if !valid {
		code = exitFailure
	}

	if opts.testFormat == formatJSON {
		if issues == nil {
			issues = []config.Issue{} // an empty list instead of null
		}
		encoder := json.NewEncoder(stdout)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(checkResult{Valid: valid, Source: label, Issues: issues}); err != nil {
			log.Errorln("Write test result error: %s", err)
			return exitFailure
		}
		return code
	}

	if unreadable != nil {
		log.Errorln("%s", unreadable.Format("")) // the message names the source
	} else {
		logIssues(label, issues)
	}
	switch {
	case valid && src.isFile:
		_, _ = fmt.Fprintf(stdout, "configuration file %s test is successful\n", src.name)
	case valid:
		_, _ = fmt.Fprintf(stdout, "configuration from %s test is successful\n", src.name)
	case src.isFile:
		_, _ = fmt.Fprintf(stdout, "configuration file %s test failed\n", src.name)
	default:
		_, _ = fmt.Fprintln(stdout, "configuration test failed")
	}
	return code
}

// readForCheck returns the content to check, or the reason why there is none.
func readForCheck(opts *options, stdin io.Reader) (source, []byte, *config.Issue) {
	src, err := loadSource(opts, stdin)
	if err != nil {
		return src, nil, errorIssue(err)
	}
	if !src.isFile {
		return src, src.content, nil
	}

	// This comes first: nothing may be created for a mistyped path.
	if _, err := os.Stat(src.name); errors.Is(err, fs.ErrNotExist) {
		return src, nil, &config.Issue{
			Severity: config.SeverityError,
			Message:  fmt.Sprintf("configuration file %s does not exist", src.name),
			Hint:     similarConfigFile(src.name),
		}
	} else if err != nil {
		return src, nil, errorIssue(err)
	}
	// Geo databases the configuration needs are downloaded into this directory.
	if err := config.EnsureHomeDir(C.Path.HomeDir()); err != nil {
		return src, nil, errorIssue(err)
	}
	content, err := os.ReadFile(src.name)
	if err != nil {
		return src, nil, errorIssue(err)
	}
	if len(content) == 0 {
		return src, nil, errorIssue(fmt.Errorf("configuration file %s is empty", src.name))
	}
	return src, content, nil
}

func errorIssue(err error) *config.Issue {
	return &config.Issue{Severity: config.SeverityError, Message: err.Error()}
}

// similarConfigFile returns the name of the YAML file next to path that path
// most likely stands for, or an empty string.
func similarConfigFile(path string) string {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return "" // the missing file is the problem to report
	}
	missing := filepath.Base(path)
	var names []string
	for _, entry := range entries {
		// A symbolic link to a missing file has the name that does not exist.
		if entry.IsDir() || entry.Name() == missing {
			continue
		}
		switch strings.ToLower(filepath.Ext(entry.Name())) {
		case ".yaml", ".yml":
			names = append(names, entry.Name())
		}
	}
	return utils.ClosestName(missing, names)
}

func logIssues(label string, issues []config.Issue) {
	warnings := 0
	for _, issue := range issues {
		if issue.Severity == config.SeverityError {
			log.Errorln("%s", issue.Format(label))
			continue
		}
		warnings++
		if warnings <= maxPrintedWarnings {
			log.Warnln("%s", issue.Format(label))
		}
	}
	if warnings > maxPrintedWarnings {
		log.Warnln("%s: %d more warning(s) not shown", label, warnings-maxPrintedWarnings)
	}
}
