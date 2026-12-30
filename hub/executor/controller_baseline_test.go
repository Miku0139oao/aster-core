package executor

import (
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/config"

	"github.com/stretchr/testify/require"
)

func TestPendingControllerChanges(t *testing.T) {
	newApplyTest(t)
	const warning = "Controller settings changed"
	content := func(secret string) string {
		return testGeneral + matchDirect + "secret: " + secret + "\nexternal-controller-cors:\n  allow-origins:\n    - https://dashboard.example.com\n"
	}

	started := parseYAML(t, content("first-secret-value"))
	SetControllerBaseline(started)
	// The command line overrides the parsed configuration in place.
	started.Controller.Secret = "command-line-value"
	started.Controller.ExternalController = "127.0.0.1:9090"
	started.Controller.Cors.AllowOrigins[0] = "https://override.example.com"

	start := time.Now()
	require.NoError(t, ApplyFromBytes([]byte(content("first-secret-value")), false))
	require.Empty(t, PendingControllerChanges(), "command line overrides are not changes")
	require.Empty(t, messagesSince(start, warning))

	start = time.Now()
	require.NoError(t, ApplyFromBytes([]byte(content("second-secret-value")), false))
	require.Equal(t, []string{"secret"}, PendingControllerChanges())
	warnings := messagesSince(start, warning)
	require.Len(t, warnings, 1)
	require.Contains(t, warnings[0], "secret")
	for _, value := range []string{"first-secret-value", "second-secret-value", "command-line-value"} {
		require.NotContains(t, warnings[0], value)
	}

	require.Error(t, ApplyFromBytes([]byte("port: [not-an-int\n"), false))
	require.Equal(t, []string{"secret"}, PendingControllerChanges(), "a rejected configuration changes nothing")

	require.NoError(t, ApplyFromBytes([]byte(content("first-secret-value")), false))
	require.Empty(t, PendingControllerChanges(), "changing the settings back leaves nothing to restart for")

	require.NoError(t, ApplyFromBytes([]byte(content("second-secret-value")), false))
	SetControllerBaseline(parseYAML(t, content("second-secret-value")))
	require.Empty(t, PendingControllerChanges(), "a restarted controller has no pending changes")
}

func TestControllerSettingNames(t *testing.T) {
	newApplyTest(t)
	newConfig := func() *config.Config {
		return &config.Config{
			Controller: &config.Controller{Cors: config.Cors{AllowOrigins: []string{"https://dashboard.example.com"}}},
			TLS:        &config.TLS{},
		}
	}

	tests := []struct {
		name   string
		change func(cfg *config.Config)
		want   []string
	}{
		{"nothing", func(*config.Config) {}, nil},
		{"secret", func(cfg *config.Config) { cfg.Controller.Secret = "x" }, []string{"secret"}},
		{"address", func(cfg *config.Config) { cfg.Controller.ExternalController = "x" }, []string{"external-controller"}},
		{"TLS address", func(cfg *config.Config) { cfg.Controller.ExternalControllerTLS = "x" }, []string{"external-controller-tls"}},
		{"unix socket", func(cfg *config.Config) { cfg.Controller.ExternalControllerUnix = "x" }, []string{"external-controller-unix"}},
		{"named pipe", func(cfg *config.Config) { cfg.Controller.ExternalControllerPipe = "x" }, []string{"external-controller-pipe"}},
		{"routing mark", func(cfg *config.Config) { cfg.Controller.ExternalControllerRoutingMark = 1 }, []string{"external-controller-routing-mark"}},
		{"origins", func(cfg *config.Config) { cfg.Controller.Cors.AllowOrigins[0] = "*" }, []string{"external-controller-cors"}},
		{"private network", func(cfg *config.Config) { cfg.Controller.Cors.AllowPrivateNetwork = true }, []string{"external-controller-cors"}},
		{"DoH server", func(cfg *config.Config) { cfg.Controller.ExternalDohServer = "/dns" }, []string{"external-doh-server"}},
		{"UI directory", func(cfg *config.Config) { cfg.Controller.ExternalUI = "ui" }, []string{"external-ui"}},
		{"certificate", func(cfg *config.Config) { cfg.TLS.Certificate = "x" }, []string{"tls"}},
		{"client certificate", func(cfg *config.Config) { cfg.TLS.ClientAuthCert = "x" }, []string{"tls"}},
		{"custom certificates", func(cfg *config.Config) { cfg.TLS.CustomTrustCert = []string{"x"} }, nil},
		{
			"several", func(cfg *config.Config) {
				cfg.TLS.PrivateKey = "x"
				cfg.Controller.Secret = "x"
			}, []string{"secret", "tls"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			SetControllerBaseline(newConfig())
			cfg := newConfig()
			test.change(cfg)
			require.Equal(t, test.want, noteControllerSettings(cfg))
		})
	}

	t.Run("missing and empty origin lists differ", func(t *testing.T) {
		missing, empty := newConfig(), newConfig()
		missing.Controller.Cors.AllowOrigins = nil
		empty.Controller.Cors.AllowOrigins = []string{}
		SetControllerBaseline(missing)
		require.Equal(t, []string{"external-controller-cors"}, noteControllerSettings(empty))
		require.Empty(t, noteControllerSettings(missing))
	})

	t.Run("no baseline", func(t *testing.T) {
		controllerMu.Lock()
		controllerBaseline = nil
		controllerMu.Unlock()
		require.Empty(t, noteControllerSettings(newConfig()))
	})
}
