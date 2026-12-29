package route

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	C "github.com/Miku0139oao/aster-core/constant"
	P "github.com/Miku0139oao/aster-core/constant/provider"
	"github.com/Miku0139oao/aster-core/hub/executor"
	"github.com/Miku0139oao/aster-core/log"
	"github.com/Miku0139oao/aster-core/tunnel"

	"github.com/metacubex/http/httptest"
	"github.com/stretchr/testify/require"
)

type diagnosticsTestProxies struct {
	P.ProxyProvider
	name    string
	vehicle P.VehicleType
	count   int
}

func (p *diagnosticsTestProxies) Name() string               { return p.name }
func (p *diagnosticsTestProxies) VehicleType() P.VehicleType { return p.vehicle }
func (p *diagnosticsTestProxies) Count() int                 { return p.count }

// diagnosticsTestReportingProxies additionally reports load failures.
type diagnosticsTestReportingProxies struct {
	*diagnosticsTestProxies
	message string
	at      time.Time
}

func (p *diagnosticsTestReportingProxies) LastError() (string, time.Time) { return p.message, p.at }

type diagnosticsTestRules struct {
	P.RuleProvider
	name    string
	count   int
	message string
	at      time.Time
}

func (p *diagnosticsTestRules) Name() string                   { return p.name }
func (p *diagnosticsTestRules) VehicleType() P.VehicleType     { return P.HTTP }
func (p *diagnosticsTestRules) Count() int                     { return p.count }
func (p *diagnosticsTestRules) LastError() (string, time.Time) { return p.message, p.at }

type diagnosticsResponse struct {
	Status     string            `json:"status"`
	Version    string            `json:"version"`
	LastApply  map[string]any    `json:"last_apply"`
	Providers  []map[string]any  `json:"providers"`
	UDPDrops   map[string]uint64 `json:"udp_drops"`
	RecentLogs []struct {
		Time    string `json:"time"`
		Level   string `json:"level"`
		Message string `json:"message"`
	} `json:"recent_logs"`
}

// setupDiagnosticsTest restores the process state the endpoint reads and starts
// from a successful load without providers.
func setupDiagnosticsTest(t *testing.T) {
	t.Helper()
	proxies, proxyProviders := tunnel.Proxies(), tunnel.Providers()
	rules, ruleProviders := tunnel.Rules(), tunnel.RuleProviders()
	lastApply, level := executor.LastApply(), log.Level()
	t.Cleanup(func() {
		tunnel.UpdateProxies(proxies, proxyProviders)
		tunnel.UpdateRules(rules, nil, ruleProviders)
		if lastApply.At != 0 && !lastApply.OK {
			executor.RecordApply(errors.New(lastApply.Error))
		} else {
			executor.RecordApply(nil)
		}
		log.SetLevel(level)
	})
	setDiagnosticsProviders(nil, nil)
	executor.RecordApply(nil)
	log.SetLevel(log.INFO)
}

func setDiagnosticsProviders(proxyProviders map[string]P.ProxyProvider, ruleProviders map[string]P.RuleProvider) {
	tunnel.UpdateProxies(tunnel.Proxies(), proxyProviders)
	tunnel.UpdateRules(tunnel.Rules(), nil, ruleProviders)
}

func requestDiagnostics(t *testing.T) (diagnosticsResponse, string) {
	t.Helper()
	handler := router(false, "", "", Cors{}, asterRoutePolicy{})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest("GET", "http://controller/api/aster/diagnostics", nil))
	require.Equal(t, 200, response.Code)
	require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
	body := response.Body.String()
	var decoded diagnosticsResponse
	require.NoError(t, json.Unmarshal([]byte(body), &decoded))
	return decoded, body
}

func TestDiagnostics(t *testing.T) {
	t.Run("nothing loaded", func(t *testing.T) {
		setupDiagnosticsTest(t)
		view, body := requestDiagnostics(t)
		require.Equal(t, "ok", view.Status)
		require.Equal(t, C.Version, view.Version)
		require.Equal(t, true, view.LastApply["ok"])
		require.NotZero(t, view.LastApply["at"])
		require.NotContains(t, view.LastApply, "error")
		require.Contains(t, body, `"providers":[]`)
		require.NotContains(t, body, `"recent_logs":null`)
		require.Len(t, view.UDPDrops, 4)
		for _, key := range []string{"worker_queue_full", "flow_queue_full", "nat_admission", "local_conn_rejected"} {
			require.Contains(t, view.UDPDrops, key)
		}
	})

	t.Run("providers", func(t *testing.T) {
		setupDiagnosticsTest(t)
		failedAt := time.Unix(1798300790, 0)
		airport := &diagnosticsTestReportingProxies{
			diagnosticsTestProxies: &diagnosticsTestProxies{name: "airport", vehicle: P.HTTP},
			message:                "unexpected status: 403 Forbidden",
			at:                     failedAt,
		}
		group := &diagnosticsTestReportingProxies{
			diagnosticsTestProxies: &diagnosticsTestProxies{name: "group", vehicle: P.Compatible, count: 9},
			message:                "not a loaded provider",
			at:                     failedAt,
		}
		ruleSet := &diagnosticsTestRules{name: "ads", count: 7}
		setDiagnosticsProviders(map[string]P.ProxyProvider{
			"zeta":    &diagnosticsTestProxies{name: "zeta", vehicle: P.File, count: 3},
			"group":   group,
			"airport": airport,
		}, map[string]P.RuleProvider{
			"local": &diagnosticsTestRules{name: "local", count: 1},
			"ads":   ruleSet,
		})

		view, _ := requestDiagnostics(t)
		require.Equal(t, "degraded", view.Status)
		require.Equal(t, []map[string]any{
			{
				"kind": "proxy", "name": "airport", "count": float64(0),
				"last_error": "unexpected status: 403 Forbidden", "last_error_at": float64(1798300790),
			},
			{"kind": "proxy", "name": "zeta", "count": float64(3)},
			{"kind": "rule", "name": "ads", "count": float64(7)},
			{"kind": "rule", "name": "local", "count": float64(1)},
		}, view.Providers)

		airport.message, airport.count = "", 5
		view, _ = requestDiagnostics(t)
		require.Equal(t, "ok", view.Status)
		// The time is still set, but means nothing without a message.
		require.Equal(t, map[string]any{"kind": "proxy", "name": "airport", "count": float64(5)}, view.Providers[0])

		ruleSet.message, ruleSet.at = "file must have a payload field", failedAt
		view, _ = requestDiagnostics(t)
		require.Equal(t, "degraded", view.Status)
		require.Equal(t, "file must have a payload field", view.Providers[2]["last_error"])
	})

	t.Run("last apply", func(t *testing.T) {
		setupDiagnosticsTest(t)
		executor.RecordApply(errors.New("address already in use"))
		view, _ := requestDiagnostics(t)
		require.Equal(t, "degraded", view.Status)
		require.Equal(t, false, view.LastApply["ok"])
		require.Equal(t, "address already in use", view.LastApply["error"])

		executor.RecordApply(nil)
		view, _ = requestDiagnostics(t)
		require.Equal(t, "ok", view.Status)
		require.NotContains(t, view.LastApply, "error")
	})

	t.Run("recent logs", func(t *testing.T) {
		setupDiagnosticsTest(t)
		const first, second = "diagnostics test: first entry", "diagnostics test: second entry"
		log.Warnln("%s", first)
		log.Errorln("%s", second)

		view, _ := requestDiagnostics(t)
		// With -count the buffer holds entries of earlier runs, so look for the
		// latest one of each.
		firstIndex, secondIndex := -1, -1
		for index, entry := range view.RecentLogs {
			switch entry.Message {
			case first:
				firstIndex = index
			case second:
				secondIndex = index
			}
		}
		require.GreaterOrEqual(t, firstIndex, 0)
		require.Greater(t, secondIndex, firstIndex)
		require.Equal(t, "warning", view.RecentLogs[firstIndex].Level)
		require.Equal(t, "error", view.RecentLogs[secondIndex].Level)

		stamp := view.RecentLogs[secondIndex].Time
		require.Len(t, stamp, len("2026-12-27T04:40:00Z"))
		require.True(t, strings.HasSuffix(stamp, "Z"))
		logged, err := time.Parse(time.RFC3339, stamp)
		require.NoError(t, err)
		require.WithinDuration(t, time.Now(), logged, time.Minute)
	})
}

func TestDiagnosticsRequiresSecret(t *testing.T) {
	handler := router(false, "controller-secret", "", Cors{}, asterRoutePolicy{})
	for _, test := range []struct {
		token  string
		status int
	}{{"", 401}, {"wrong", 401}, {"controller-secret", 200}} {
		request := httptest.NewRequest("GET", "http://controller/api/aster/diagnostics", nil)
		if test.token != "" {
			request.Header.Set("Authorization", "Bearer "+test.token)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		require.Equal(t, test.status, response.Code)
		if test.status != 200 {
			require.NotContains(t, response.Body.String(), "last_apply")
		}
	}
}

func TestDiagnosticsRedactsAddresses(t *testing.T) {
	setupDiagnosticsTest(t)
	const (
		subscription = "https://user:password-value@airport.example/path-value?token=token-value"
		shareLink    = "vless://uuid-value@node.example:443?security=reality#name-value"
	)
	provider := &diagnosticsTestReportingProxies{
		diagnosticsTestProxies: &diagnosticsTestProxies{name: "airport", vehicle: P.HTTP},
		message:                `Get "` + subscription + `": EOF`,
		at:                     time.Now(),
	}
	setDiagnosticsProviders(map[string]P.ProxyProvider{"airport": provider}, nil)
	executor.RecordApply(errors.New("load " + subscription + ": " + shareLink))
	log.Warnln("diagnostics redaction test: %s and %s", subscription, shareLink)

	view, body := requestDiagnostics(t)
	for _, private := range []string{"password-value", "path-value", "token-value", "uuid-value", "node.example", "name-value"} {
		require.NotContains(t, body, private)
	}
	require.Equal(t, `Get "https://airport.example/***?***": EOF`, view.Providers[0]["last_error"])
	require.Equal(t, "load https://airport.example/***?***: vless://***", view.LastApply["error"])
	require.Contains(t, body, "diagnostics redaction test: https://airport.example/***?*** and vless://***")

	// Only the response is redacted.
	require.Contains(t, provider.message, subscription)
	require.Contains(t, executor.LastApply().Error, subscription)
}

func TestRedactMessage(t *testing.T) {
	for _, test := range []struct{ name, message, want string }{
		{"empty", "", ""},
		{"no address", "listen tcp 127.0.0.1:7890: address already in use", "listen tcp 127.0.0.1:7890: address already in use"},
		{"host only", "dial https://a.example: timeout", "dial https://a.example: timeout"},
		{"port", "(http://a.example:8080/sub).", "(http://a.example:8080/***)."},
		{"IPv6", "https://[2001:db8::1]:8443/sub", "https://[2001:db8::1]:8443/***"},
		{"upper case", "HTTPS://a.example/sub", "https://a.example/***"},
		{"key and value", "url=https://a.example?token=x", "url=https://a.example?***"},
		{"quote inside a query", "https://a.example/?token=x'y failed", "https://a.example/***?*** failed"},
		{"list", "https://a.example/x,https://b.example/y", "https://a.example/***"},
		{"invalid", "https://user:secret failed", "<invalid URL> failed"},
		{"other schemes", "ss://c2VjcmV0, hysteria2://secret@a.example/", "ss://***, hysteria2://***"},
		{"nested", "sub://https://a.example/secret", "sub://***"},
	} {
		t.Run(test.name, func(t *testing.T) {
			redacted := redactMessage(test.message)
			require.Equal(t, test.want, redacted)
			require.Equal(t, redacted, redactMessage(redacted), "redacting twice must not change the message")
		})
	}
}
