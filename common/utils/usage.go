package utils

// UsageError reports a command invoked with missing or unknown arguments.
// Commands exit with status 2 for it and with status 1 for any other error.
type UsageError struct {
	Message string
}

func (e *UsageError) Error() string {
	return e.Message
}
