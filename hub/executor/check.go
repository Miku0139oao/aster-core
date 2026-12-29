package executor

import (
	"github.com/Miku0139oao/aster-core/config"
)

// CheckBytes validates a configuration without applying it and returns every
// problem found, in document order. The configuration is usable when no issue
// has error severity. Like every parse it holds the configuration lock.
func CheckBytes(buf []byte) []config.Issue {
	mux.Lock()
	defer mux.Unlock()
	_, issues := config.Check(buf)
	return issues
}
