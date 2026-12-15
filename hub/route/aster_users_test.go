package route

import (
	"encoding/json"
	"testing"

	asterManager "github.com/Miku0139oao/aster-core/component/aster"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/listener"

	"github.com/metacubex/http"
	"github.com/metacubex/http/httptest"
	"github.com/stretchr/testify/require"
)

type asterInboundSummaryView struct {
	Tag              string `json:"tag"`
	Type             string `json:"type"`
	Managed          bool   `json:"managed"`
	Credential       string `json:"credential"`
	Flow             bool   `json:"flow"`
	Traffic          bool   `json:"traffic"`
	UserCount        int    `json:"user_count"`
	EnabledUserCount int    `json:"enabled_user_count"`
	Revision         int64  `json:"revision"`
	AppliedRevision  int64  `json:"applied_revision"`
	Pending          bool   `json:"pending"`
}

func TestAsterUsersInboundsListsAllManagedListenersWhenFiltered(t *testing.T) {
	first := &asterRouteTestListener{
		name: "vless-in",
		configured: []C.ManagedUser{{
			PrincipalID: "legacy", Name: "legacy", UUID: "6d27a52f-4539-4ac1-9bd4-b8e05e53c197",
		}},
	}
	first.current = append([]C.ManagedUser(nil), first.configured...)
	second := &asterRouteTestListener{
		name: "second-in",
		configured: []C.ManagedUser{{
			PrincipalID: "legacy2", Name: "legacy2", UUID: "9a1e6b0c-2b3a-4d5e-8f10-123456789abc",
		}},
	}
	second.current = append([]C.ManagedUser(nil), second.configured...)
	listener.PatchInboundListeners(map[string]C.InboundListener{first.name: first, second.name: second}, nil, true)
	require.NoError(t, asterManager.Default.Configure(&asterManager.Config{
		Secret:           "0123456789abcdef0123456789abcdef",
		PublicBaseURL:    "https://controller.example",
		StorePath:        asterTestStorePath(t),
		ManagedListeners: []string{first.name, second.name},
	}))
	t.Cleanup(func() {
		_ = asterManager.Default.Configure(nil)
		listener.PatchInboundListeners(map[string]C.InboundListener{}, nil, true)
	})

	records, err := asterManager.Default.ListUserRecords(second.name)
	require.NoError(t, err)
	require.Len(t, records, 1)
	firstRecords, err := asterManager.Default.ListUserRecords(first.name)
	require.NoError(t, err)
	require.Len(t, firstRecords, 1)
	disabled := false
	_, revision, err := asterManager.Default.UpdateUser(records[0].User.ID, asterManager.UpdateUserInput{Enabled: &disabled}, records[0].Revision)
	require.NoError(t, err)
	_, revision, err = asterManager.Default.CreateUser(asterManager.CreateUserInput{Inbound: second.name, Name: "enabled"}, revision)
	require.NoError(t, err)
	require.Positive(t, revision)

	handler := router(false, "", "", Cors{}, asterRoutePolicy{adminAllowed: true})
	get := func(path string) (int, []asterInboundSummaryView, []map[string]any) {
		request := httptest.NewRequest(http.MethodGet, "http://controller.example"+path, nil)
		request.Header.Set("Authorization", "Bearer 0123456789abcdef0123456789abcdef")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		var body struct {
			Users    []map[string]any          `json:"users"`
			Inbounds []asterInboundSummaryView `json:"inbounds"`
		}
		if response.Code == http.StatusOK {
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body), response.Body.String())
		}
		return response.Code, body.Inbounds, body.Users
	}

	code, allInbounds, allUsers := get("/api/admin/users")
	require.Equal(t, http.StatusOK, code)
	require.Len(t, allUsers, 3)
	require.Equal(t, []asterInboundSummaryView{
		{Tag: "second-in", Type: "vless", Managed: true, Credential: "uuid", Flow: true, Traffic: true, UserCount: 2, EnabledUserCount: 1, Revision: revision, AppliedRevision: revision},
		{Tag: "vless-in", Type: "vless", Managed: true, Credential: "uuid", Flow: true, Traffic: true, UserCount: 1, EnabledUserCount: 1, Revision: firstRecords[0].Revision, AppliedRevision: firstRecords[0].AppliedRevision},
	}, allInbounds)

	code, filteredInbounds, filteredUsers := get("/api/admin/users?inbound=vless-in")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, allInbounds, filteredInbounds, "filtering users must keep every managed listener in inbounds")
	require.Len(t, filteredUsers, 1)
	require.Equal(t, "vless-in", filteredUsers[0]["inbound"])
}
