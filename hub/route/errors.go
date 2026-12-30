package route

var (
	ErrUnauthorized   = newError("Unauthorized")
	ErrBadRequest     = newError("Body invalid")
	ErrForbidden      = newError("Forbidden")
	ErrNotFound       = newError("Resource not found")
	ErrRequestTimeout = newError("Timeout")
)

// HTTPError is custom HTTP error for API
type HTTPError struct {
	Message string `json:"message"`
	// Detail optionally explains the cause. It must not contain credentials or
	// unredacted addresses.
	Detail string `json:"detail,omitempty"`
}

func (e *HTTPError) Error() string {
	return e.Message
}

func newError(msg string) *HTTPError {
	return &HTTPError{Message: msg}
}

// newErrorDetail keeps the established message of an error and adds its cause.
func newErrorDetail(message, detail string) *HTTPError {
	return &HTTPError{Message: message, Detail: detail}
}
