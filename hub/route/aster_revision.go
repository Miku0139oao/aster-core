package route

import (
	"errors"
	"strconv"

	asterManager "github.com/Miku0139oao/aster-core/component/aster"

	"github.com/metacubex/chi/render"
	"github.com/metacubex/http"
)

// asterRevisionRetries is how many more times a mutation is attempted when the
// client left the revision to the server and another mutation came in between.
const asterRevisionRetries = 3

var (
	errAsterRevisionRequired = errors.New("revision is required; read it from GET /api/admin/inbounds")
	errAsterRevisionInvalid  = errors.New("revision must be a positive integer")
)

// asterConflictView is the body of a 409 response. CurrentRevision is only set
// when sending that revision can resolve the conflict.
type asterConflictView struct {
	Message         string `json:"message"`
	CurrentRevision int64  `json:"current_revision,omitempty"`
}

// mutateAsterListener calls mutate with the revision the client requested. That
// revision is compared strictly, so a conflict is returned to the client. When
// requested is nil, mutate gets the result of current and is called again with
// the latest revision after a conflict.
func mutateAsterListener(requested *int64, current func() (int64, error), mutate func(revision int64) error) error {
	if requested != nil {
		return mutate(*requested)
	}
	revision, err := current()
	if err != nil {
		return err
	}
	for retries := 0; ; retries++ {
		err = mutate(revision)
		var conflict *asterManager.RevisionConflictError
		if retries == asterRevisionRetries || !errors.As(err, &conflict) {
			return err
		}
		revision = conflict.Current
	}
}

func currentAsterInboundRevision(inbound string) (int64, error) {
	summary, err := asterManager.Default.Summary()
	if err != nil {
		return 0, err
	}
	for _, listener := range summary.Listeners {
		if listener.Name == inbound {
			return listener.Revision, nil
		}
	}
	return 0, asterManager.ErrNotFound
}

func currentAsterUserRevision(userID string) (int64, error) {
	_, revision, err := asterManager.Default.GetUser(userID)
	return revision, err
}

// asterRequestedRevision reads the mandatory revision from the query.
func asterRequestedRevision(request *http.Request) (int64, error) {
	value := request.URL.Query().Get("revision")
	if value == "" {
		return 0, errAsterRevisionRequired
	}
	revision, err := strconv.ParseInt(value, 10, 64)
	if err != nil || revision <= 0 {
		return 0, errAsterRevisionInvalid
	}
	return revision, nil
}

func writeAsterConflict(writer http.ResponseWriter, request *http.Request, err error) {
	view := asterConflictView{Message: err.Error()}
	var conflict *asterManager.RevisionConflictError
	if errors.As(err, &conflict) {
		view.CurrentRevision = conflict.Current
	}
	render.Status(request, http.StatusConflict)
	render.JSON(writer, request, view)
}
