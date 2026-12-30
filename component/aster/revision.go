package aster

import (
	"fmt"
)

// RevisionConflictError reports a mutation whose expected listener revision is
// no longer current. It matches ErrConflict. Conflicts of the state file itself
// are not reported with this type, because no listener revision resolves them.
type RevisionConflictError struct {
	Expected int64
	Current  int64
}

func (e *RevisionConflictError) Error() string {
	return fmt.Sprintf("%s: expected %d, current %d", ErrConflict, e.Expected, e.Current)
}

func (e *RevisionConflictError) Unwrap() error {
	return ErrConflict
}
