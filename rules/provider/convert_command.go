package provider

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/Miku0139oao/aster-core/common/utils"
	P "github.com/Miku0139oao/aster-core/constant/provider"
)

const (
	convertUsage = "usage: aster-core convert-ruleset <behavior> <format> <source file> <target file>"

	convertedFileMode fs.FileMode = 0o644
)

// RunConvert executes the convert-ruleset command with the arguments that follow
// its name: <behavior> <format> <source file> <target file>. Wrong usage returns
// a *utils.UsageError, every other failure a plain error. The target file is
// left untouched unless the whole conversion succeeded.
func RunConvert(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) < 4 {
		return &utils.UsageError{Message: convertUsage}
	}
	behavior, err := P.ParseBehavior(args[0])
	if err != nil {
		return convertArgumentError(err, args[0], "domain", "ipcidr")
	}
	if behavior == P.Classical {
		return &utils.UsageError{Message: "behavior classical cannot be stored as mrs; supported: domain, ipcidr"}
	}
	format, err := P.ParseRuleFormat(args[1])
	if err != nil {
		return convertArgumentError(err, args[1], "yaml", "text", "mrs")
	}

	source, err := os.ReadFile(args[2])
	if err != nil {
		return err
	}
	var converted bytes.Buffer
	if err := ConvertToMrs(source, behavior, format, &converted); err != nil {
		return err
	}
	// Write in place instead of renaming a temporary file: the target may be a
	// device such as /dev/stdout or a symbolic link.
	return os.WriteFile(args[3], converted.Bytes(), convertedFileMode)
}

func convertArgumentError(err error, value string, supported ...string) error {
	message := err.Error()
	if closest := utils.ClosestName(value, supported); closest != "" {
		message += fmt.Sprintf(" (did you mean %q?)", closest)
	}
	return &utils.UsageError{Message: message + "\n" + convertUsage}
}

// ConvertMain runs the convert-ruleset command on the standard streams. It exits
// with status 2 when the arguments are wrong and with status 1 on any other
// error.
func ConvertMain(args []string) {
	err := RunConvert(args, os.Stdin, os.Stdout)
	if err == nil {
		return
	}
	fmt.Fprintln(os.Stderr, err)
	var usageErr *utils.UsageError
	if errors.As(err, &usageErr) {
		os.Exit(2)
	}
	os.Exit(1)
}
