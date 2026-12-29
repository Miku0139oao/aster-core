package route

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	asterManager "github.com/Miku0139oao/aster-core/component/aster"

	"github.com/metacubex/http"
	"github.com/metacubex/http/httptest"
	"github.com/stretchr/testify/require"
)

// asterMutationResponse has the fields that responses about one user and about
// a subscription rotation have in common.
type asterMutationResponse struct {
	ID                         string `json:"id"`
	Revision                   int64  `json:"revision"`
	SubscriptionURL            string `json:"subscription_url"`
	SubscriptionURLUnavailable string `json:"subscription_url_unavailable"`
}

func serveAsterAdmin(handler http.Handler, method, path, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, "http://controller.example"+path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer 0123456789abcdef0123456789abcdef")
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func decodeAsterMutation(t *testing.T, response *httptest.ResponseRecorder) asterMutationResponse {
	t.Helper()
	var decoded asterMutationResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &decoded), response.Body.String())
	return decoded
}

func TestCreateUserWithoutRevision(t *testing.T) {
	managed := setupAsterRouteTest(t)
	handler := router(false, "", "", Cors{}, asterRoutePolicy{adminAllowed: true})

	response := serveAsterAdmin(handler, http.MethodPost, "/api/admin/users", `{"inbound":"vless-in","name":"alice"}`)
	require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
	alice := decodeAsterMutation(t, response)
	require.NotEmpty(t, alice.ID)
	require.Len(t, managed.current, 2)

	revision := alice.Revision
	for _, action := range []string{"reset-traffic", "rotate-subscription"} {
		path := "/api/admin/users/" + alice.ID + "/" + action
		for _, body := range []string{"", "{}"} {
			response = serveAsterAdmin(handler, http.MethodPost, path, body)
			require.Equal(t, http.StatusOK, response.Code, "%s with body %q: %s", action, body, response.Body.String())
			changed := decodeAsterMutation(t, response)
			require.Greater(t, changed.Revision, revision)
			revision = changed.Revision
		}
		response = serveAsterAdmin(handler, http.MethodPost, path, `{"revision":`)
		require.Equal(t, http.StatusBadRequest, response.Code, "%s with a truncated body", action)
		response = serveAsterAdmin(handler, http.MethodPost, "/api/admin/users/unknown/"+action, "")
		require.Equal(t, http.StatusNotFound, response.Code)
	}
	response = serveAsterAdmin(handler, http.MethodPost, "/api/admin/users", `{"inbound":"unknown","name":"bob"}`)
	require.Equal(t, http.StatusNotFound, response.Code)
	response = serveAsterAdmin(handler, http.MethodPost, "/api/admin/users", "")
	require.Equal(t, http.StatusBadRequest, response.Code)

	const workers = 4
	responses := make([]*httptest.ResponseRecorder, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			responses[i] = serveAsterAdmin(handler, http.MethodPost, "/api/admin/users", fmt.Sprintf(`{"inbound":"vless-in","name":"worker-%d"}`, i))
		}()
	}
	close(start)
	wg.Wait()
	for _, response := range responses {
		require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
	}
	require.Len(t, managed.current, 2+workers)
}

func TestMutateAsterListenerRetries(t *testing.T) {
	conflict := func(revision int64) error {
		return &asterManager.RevisionConflictError{Expected: revision, Current: revision + 1}
	}
	current := func() (int64, error) { return 1, nil }

	t.Run("limit", func(t *testing.T) {
		var revisions []int64
		err := mutateAsterListener(nil, current, func(revision int64) error {
			revisions = append(revisions, revision)
			return conflict(revision)
		})
		require.ErrorIs(t, err, asterManager.ErrConflict)
		require.Equal(t, []int64{1, 2, 3, 4}, revisions)
		require.Len(t, revisions, 1+asterRevisionRetries)
	})
	t.Run("success after a conflict", func(t *testing.T) {
		attempts := 0
		require.NoError(t, mutateAsterListener(nil, current, func(revision int64) error {
			attempts++
			if revision == 1 {
				return conflict(revision)
			}
			return nil
		}))
		require.Equal(t, 2, attempts)
	})
	t.Run("requested revision is strict", func(t *testing.T) {
		requested, attempts := int64(7), 0
		err := mutateAsterListener(&requested, func() (int64, error) {
			return 0, fmt.Errorf("the current revision must not be read")
		}, func(revision int64) error {
			attempts++
			require.Equal(t, requested, revision)
			return conflict(revision)
		})
		require.ErrorIs(t, err, asterManager.ErrConflict)
		require.Equal(t, 1, attempts)
	})
	t.Run("other conflicts are final", func(t *testing.T) {
		attempts := 0
		err := mutateAsterListener(nil, current, func(int64) error {
			attempts++
			return fmt.Errorf("%w: state file changed", asterManager.ErrConflict)
		})
		require.ErrorIs(t, err, asterManager.ErrConflict)
		require.Equal(t, 1, attempts)
	})
	t.Run("unknown revision", func(t *testing.T) {
		err := mutateAsterListener(nil, func() (int64, error) {
			return 0, asterManager.ErrNotFound
		}, func(int64) error {
			return fmt.Errorf("the mutation must not run")
		})
		require.ErrorIs(t, err, asterManager.ErrNotFound)
	})
}

func TestRevisionConflictBody(t *testing.T) {
	managed := setupAsterRouteTest(t)
	handler := router(false, "", "", Cors{}, asterRoutePolicy{adminAllowed: true})
	records, err := asterManager.Default.ListUserRecords(managed.name)
	require.NoError(t, err)
	require.Len(t, records, 1)
	stale := records[0].Revision
	_, current, err := asterManager.Default.CreateUser(asterManager.CreateUserInput{Inbound: managed.name, Name: "second"}, stale)
	require.NoError(t, err)

	userPath := "/api/admin/users/" + records[0].User.ID
	staleBody := fmt.Sprintf(`{"inbound":"vless-in","name":"third","revision":%d}`, stale)
	want := fmt.Sprintf(`{"message":"aster revision conflict: expected %d, current %d","current_revision":%d}`, stale, current, current)
	for _, test := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/admin/users", staleBody},
		{http.MethodPut, userPath, staleBody},
		{http.MethodDelete, fmt.Sprintf("%s?revision=%d", userPath, stale), ""},
		{http.MethodPost, userPath + "/reset-traffic", staleBody},
		{http.MethodPost, userPath + "/rotate-subscription", staleBody},
	} {
		response := serveAsterAdmin(handler, test.method, test.path, test.body)
		require.Equal(t, http.StatusConflict, response.Code, "%s %s", test.method, test.path)
		require.JSONEq(t, want, response.Body.String())
	}

	response := serveAsterAdmin(handler, http.MethodPut, userPath, fmt.Sprintf(`{"name":"third","revision":%d}`, current))
	require.Equal(t, http.StatusOK, response.Code, "the reported revision must be usable: %s", response.Body.String())

	// No listener revision resolves a conflict of the state file.
	response = httptest.NewRecorder()
	writeAsterManagerError(response, httptest.NewRequest(http.MethodPost, "/", nil), fmt.Errorf("persist Aster mutation: %w", asterManager.ErrConflict))
	require.Equal(t, http.StatusConflict, response.Code)
	require.JSONEq(t, `{"message":"persist Aster mutation: aster revision conflict"}`, response.Body.String())
}
