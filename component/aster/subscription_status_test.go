package aster

import (
	"path/filepath"
	"testing"

	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/listener"
	LI "github.com/Miku0139oao/aster-core/listener/inbound"

	"github.com/stretchr/testify/require"
)

const subscriptionTestBaseURL = "https://admin.example.com"

func newVLESSSubscriptionTestListener(option *LI.VlessOption, address string) *subscriptionTestListener {
	managed := newManagedVLESSTestListener()
	option.NameStr = managed.name
	return &subscriptionTestListener{managedTestListener: managed, config: option, address: address}
}

// newSubscriptionTestManager manages a single listener and returns the record of
// its only user.
func newSubscriptionTestManager(t *testing.T, managed *subscriptionTestListener, publicBaseURL string) (*Manager, UserRecord) {
	t.Helper()
	require.NoError(t, listener.PatchInboundListeners(map[string]C.InboundListener{managed.name: managed}, nil, true))
	t.Cleanup(func() {
		_ = listener.PatchInboundListeners(map[string]C.InboundListener{}, nil, true)
	})
	config := managerTestConfig(filepath.Join(t.TempDir(), "state.json"), managed.name)
	config.PublicBaseURL = publicBaseURL
	manager := NewManager()
	require.NoError(t, manager.Configure(config))
	t.Cleanup(func() { require.NoError(t, manager.Configure(nil)) })

	records, err := manager.ListUserRecords(managed.name)
	require.NoError(t, err)
	require.Len(t, records, 1)
	return manager, records[0]
}

func TestBuildSubscriptionLinkReasons(t *testing.T) {
	const address = "127.0.0.1:443"
	reality := LI.RealityConfig{PrivateKey: "unused"}
	tests := []struct {
		name    string
		config  C.InboundConfig
		address string
		user    User
		want    SubscriptionUnavailableReason
	}{
		{
			name: "VLESS with ShadowTLS", address: address, user: User{UUID: "uuid"},
			config: &LI.VlessOption{ShadowTLS: LI.ShadowTLS{Enable: true}},
			want:   SubscriptionUnsupportedSecurity,
		},
		{
			name: "VLESS with ResTLS", address: address, user: User{UUID: "uuid"},
			config: &LI.VlessOption{ResTLS: LI.ResTLS{Enable: true}},
			want:   SubscriptionUnsupportedSecurity,
		},
		{
			name: "VLESS with JLS", address: address, user: User{UUID: "uuid"},
			config: &LI.VlessOption{JLSConfig: LI.JLSConfig{Enable: true}},
			want:   SubscriptionUnsupportedSecurity,
		},
		{
			name: "VLESS without port", user: User{UUID: "uuid"},
			config: &LI.VlessOption{},
			want:   SubscriptionNoPort,
		},
		{
			name: "VLESS without credential", address: address,
			config: &LI.VlessOption{},
			want:   SubscriptionUnsupportedProtocol,
		},
		{
			name: "VLESS with advanced XHTTP", address: address, user: User{UUID: "uuid"},
			config: &LI.VlessOption{XHTTPConfig: LI.XHTTPConfig{Path: "/x", SessionKey: "session"}},
			want:   SubscriptionUnsupportedProtocol,
		},
		{
			name: "AnyTLS with ShadowTLS", address: address, user: User{Password: "password"},
			config: &LI.AnyTLSOption{ShadowTLS: LI.ShadowTLS{Enable: true}, RealityConfig: reality},
			want:   SubscriptionUnsupportedSecurity,
		},
		{
			name: "AnyTLS with ResTLS", address: address, user: User{Password: "password"},
			config: &LI.AnyTLSOption{ResTLS: LI.ResTLS{Enable: true}, RealityConfig: reality},
			want:   SubscriptionUnsupportedSecurity,
		},
		{
			name: "AnyTLS with JLS", address: address, user: User{Password: "password"},
			config: &LI.AnyTLSOption{JLSConfig: LI.JLSConfig{Enable: true}, RealityConfig: reality},
			want:   SubscriptionUnsupportedSecurity,
		},
		{
			name: "AnyTLS without TLS", address: address, user: User{Password: "password"},
			config: &LI.AnyTLSOption{},
			want:   SubscriptionUnsupportedSecurity,
		},
		{
			name: "AnyTLS without port", user: User{Password: "password"},
			config: &LI.AnyTLSOption{RealityConfig: reality},
			want:   SubscriptionNoPort,
		},
		{
			name: "AnyTLS without credential", address: address,
			config: &LI.AnyTLSOption{RealityConfig: reality},
			want:   SubscriptionUnsupportedProtocol,
		},
		{
			name: "other protocol", address: address, user: User{UUID: "uuid", Password: "password"},
			config: managedTestConfig("other"),
			want:   SubscriptionUnsupportedProtocol,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			managed := &subscriptionTestListener{
				managedTestListener: &managedTestListener{name: "in"},
				config:              test.config,
				address:             test.address,
			}
			link, err := buildSubscriptionLink(subscriptionTestBaseURL, managed, &test.user)
			require.Empty(t, link)
			require.ErrorIs(t, err, ErrNotFound)
			var unavailable *subscriptionUnavailableError
			require.ErrorAs(t, err, &unavailable)
			require.Equal(t, test.want, unavailable.reason)
		})
	}
}

func TestSubscriptionStatus(t *testing.T) {
	disableUser := func(t *testing.T, manager *Manager, record UserRecord) {
		enabled := false
		_, _, err := manager.UpdateUser(record.User.ID, UpdateUserInput{Enabled: &enabled}, record.Revision)
		require.NoError(t, err)
	}
	removeListener := func(t *testing.T, _ *Manager, _ UserRecord) {
		require.NoError(t, listener.PatchInboundListeners(map[string]C.InboundListener{}, nil, true))
	}
	tests := []struct {
		name          string
		option        LI.VlessOption
		address       string
		publicBaseURL string
		prepare       func(*testing.T, *Manager, UserRecord)
		want          SubscriptionUnavailableReason
		// urlError and linkError are the results of SubscriptionURL and
		// SubscriptionLink, which do not know the reason.
		urlError  error
		linkError error
	}{
		{
			name: "no public base URL", address: "127.0.0.1:443",
			want: SubscriptionNoPublicBaseURL, linkError: ErrNotFound,
		},
		{
			name: "no public base URL comes before the disabled user", address: "127.0.0.1:443", prepare: disableUser,
			want: SubscriptionNoPublicBaseURL, linkError: ErrNotFound,
		},
		{
			name: "disabled user", address: "127.0.0.1:443", publicBaseURL: subscriptionTestBaseURL, prepare: disableUser,
			want: SubscriptionUserDisabled, urlError: ErrNotFound, linkError: ErrNotFound,
		},
		{
			name: "listener is gone", address: "127.0.0.1:443", publicBaseURL: subscriptionTestBaseURL, prepare: removeListener,
			want: SubscriptionNotManaged, urlError: listener.ErrInboundListenerNotFound, linkError: listener.ErrInboundListenerNotFound,
		},
		{
			name: "unsupported security", address: "127.0.0.1:443", publicBaseURL: subscriptionTestBaseURL,
			option: LI.VlessOption{ShadowTLS: LI.ShadowTLS{Enable: true}},
			want:   SubscriptionUnsupportedSecurity, linkError: ErrNotFound,
		},
		{
			name: "no port", publicBaseURL: subscriptionTestBaseURL,
			want: SubscriptionNoPort, linkError: ErrNotFound,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			managed := newVLESSSubscriptionTestListener(&test.option, test.address)
			manager, record := newSubscriptionTestManager(t, managed, test.publicBaseURL)
			token, err := manager.SubscriptionToken(record.User.ID)
			require.NoError(t, err)
			if test.prepare != nil {
				test.prepare(t, manager, record)
			}

			status, err := manager.SubscriptionStatus(record.User.ID)
			require.NoError(t, err)
			require.Equal(t, SubscriptionStatus{Unavailable: test.want}, status)

			subscription, err := manager.Subscription(token)
			require.ErrorIs(t, err, ErrNotFound)
			require.Zero(t, subscription)

			address, err := manager.SubscriptionURL(record.User.ID)
			require.ErrorIs(t, err, test.urlError)
			require.Empty(t, address)

			link, err := manager.SubscriptionLink(token)
			require.ErrorIs(t, err, test.linkError)
			require.Empty(t, link)
		})
	}
}

func TestSubscriptionStatusReturnsURL(t *testing.T) {
	managed := newVLESSSubscriptionTestListener(&LI.VlessOption{}, "127.0.0.1:443")
	manager, record := newSubscriptionTestManager(t, managed, subscriptionTestBaseURL+"/base/")
	token, err := manager.SubscriptionToken(record.User.ID)
	require.NoError(t, err)

	status, err := manager.SubscriptionStatus(record.User.ID)
	require.NoError(t, err)
	require.Equal(t, SubscriptionStatus{URL: subscriptionTestBaseURL + "/base/sub/aster/" + token}, status)
	address, err := manager.SubscriptionURL(record.User.ID)
	require.NoError(t, err)
	require.Equal(t, status.URL, address)

	_, err = manager.SubscriptionStatus("unknown")
	require.ErrorIs(t, err, ErrNotFound)

	require.NoError(t, manager.Configure(nil))
	_, err = manager.SubscriptionStatus(record.User.ID)
	require.ErrorIs(t, err, ErrDisabled)
	_, err = manager.Subscription(token)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestSubscriptionReportsLiveUsage(t *testing.T) {
	managed := newVLESSSubscriptionTestListener(&LI.VlessOption{}, "127.0.0.1:443")
	manager, record := newSubscriptionTestManager(t, managed, subscriptionTestBaseURL)
	token, err := manager.SubscriptionToken(record.User.ID)
	require.NoError(t, err)
	link, err := manager.SubscriptionLink(token)
	require.NoError(t, err)

	manager.RecordTraffic(managed.name, record.User.ID, 1024, 4096)
	subscription, err := manager.Subscription(token)
	require.NoError(t, err)
	require.Equal(t, Subscription{Link: link, Name: "legacy", UploadBytes: 1024, DownloadBytes: 4096}, subscription)

	manager.mu.Lock()
	stored := *manager.store.Listeners[managed.name].Users[0]
	manager.mu.Unlock()
	require.Zero(t, stored.UploadBytes, "serving a subscription must not change the stored counters")

	_, _, err = manager.ResetTraffic(record.User.ID, record.Revision)
	require.NoError(t, err)
	subscription, err = manager.Subscription(token)
	require.NoError(t, err)
	require.Equal(t, Subscription{Link: link, Name: "legacy"}, subscription)
}

func TestSubscriptionRejectsReplacedToken(t *testing.T) {
	managed := newVLESSSubscriptionTestListener(&LI.VlessOption{}, "127.0.0.1:443")
	manager, record := newSubscriptionTestManager(t, managed, subscriptionTestBaseURL)
	oldToken, err := manager.SubscriptionToken(record.User.ID)
	require.NoError(t, err)
	newToken, _, err := manager.RotateSubscription(record.User.ID, record.Revision)
	require.NoError(t, err)

	for _, token := range []string{"", oldToken, "unknown"} {
		_, err = manager.Subscription(token)
		require.ErrorIs(t, err, ErrNotFound)
	}
	_, err = manager.Subscription(newToken)
	require.NoError(t, err)
}
