package generator

import (
	"errors"
	"fmt"
	"os"

	"github.com/Miku0139oao/aster-core/common/utils"
)

// Main runs the generate command on the standard streams. It exits with status
// 2 when the arguments are wrong and with status 1 on any other error.
func Main(args []string) {
	err := Run(args, os.Stdin, os.Stdout)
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
