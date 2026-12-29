package route

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/Miku0139oao/aster-core/common/utils"
	mihomoHttp "github.com/Miku0139oao/aster-core/component/http"

	"github.com/metacubex/http"
)

// maxDelayTimeout is the longest accepted delay test timeout in milliseconds.
const maxDelayTimeout = math.MaxInt32

// parseDelayQuery reads the parameters shared by the delay tests of a single
// proxy and of a group. The error has a concrete type, so compare it with nil
// before assigning it to an error interface.
func parseDelayQuery(r *http.Request) (url string, timeout time.Duration, expected utils.IntRanges[uint16], err *HTTPError) {
	query := r.URL.Query()

	milliseconds, parseErr := strconv.ParseInt(query.Get("timeout"), 10, 32)
	if parseErr != nil || milliseconds < 1 {
		detail := fmt.Sprintf(`query parameter "timeout" is required and must be 1-%d (milliseconds)`, maxDelayTimeout)
		return "", 0, nil, newErrorDetail(ErrBadRequest.Message, detail)
	}

	expected, parseErr = utils.NewUnsignedRanges[uint16](query.Get("expected"))
	if parseErr != nil {
		detail := `query parameter "expected" must list at most 28 status codes or ranges, for example 200/204/300-399`
		return "", 0, nil, newErrorDetail(ErrBadRequest.Message, detail)
	}

	return query.Get("url"), time.Duration(milliseconds) * time.Millisecond, expected, nil
}

// delayTestError describes a failed delay test. The message is the same for
// every cause; the detail carries the cause when there is one. The path and the
// query of the tested address are removed because they may contain a token.
func delayTestError(url string, err error) *HTTPError {
	const message = "An error occurred in the delay test"
	if err == nil {
		return newError(message)
	}
	detail := mihomoHttp.RedactURLError(err).Error()
	if strings.Contains(url, "://") {
		// not every error that quotes the address is a *url.Error
		detail = strings.ReplaceAll(detail, url, mihomoHttp.RedactURL(url))
	}
	return newErrorDetail(message, detail)
}
