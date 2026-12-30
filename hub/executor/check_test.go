package executor

import (
	"errors"
	"testing"

	"github.com/Miku0139oao/aster-core/config"
	"github.com/Miku0139oao/aster-core/tunnel"

	"github.com/stretchr/testify/require"
)

func TestCheckBytesKeepsRunningState(t *testing.T) {
	previousMode := tunnel.Mode()
	previousApply := lastApply.Load()
	t.Cleanup(func() {
		tunnel.SetMode(previousMode)
		lastApply.Store(previousApply)
	})
	tunnel.SetMode(tunnel.Global)
	RecordApply(errors.New("the previous attempt failed"))

	general := GetGeneral()
	recorded := LastApply()
	proxies := tunnel.Proxies()

	// Every setting differs from the running one.
	settings := "mode: direct\nglobal-ua: check-test\ninterface-name: check-test\nrouting-mark: 4242\n"
	if general.IPv6 {
		settings += "ipv6: false\n"
	}
	if !general.UnifiedDelay {
		settings += "unified-delay: true\n"
	}
	if !general.TCPConcurrent {
		settings += "tcp-concurrent: true\n"
	}

	for _, test := range []struct {
		name     string
		document string
		errors   int
	}{
		{"valid", settings, 0},
		{"invalid rule", settings + "rules: [\"MATCH,missing\"]\n", 1},
		{"invalid value", settings + "log-level: verbose\n", 1},
		{"not YAML", settings + "rules: [\n", 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			issues := CheckBytes([]byte(test.document))
			require.Len(t, issues, test.errors)
			for _, issue := range issues {
				require.Equal(t, config.SeverityError, issue.Severity)
			}
			require.Equal(t, general, GetGeneral())
			require.Equal(t, recorded, LastApply())
			require.Equal(t, len(proxies), len(tunnel.Proxies()))
		})
	}
}

func TestCheckBytesReleasesLock(t *testing.T) {
	CheckBytes([]byte("rules: [\n"))
	require.True(t, mux.TryLock())
	mux.Unlock()
}
