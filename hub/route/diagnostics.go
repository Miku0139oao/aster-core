package route

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"time"

	mihomoHttp "github.com/Miku0139oao/aster-core/component/http"
	"github.com/Miku0139oao/aster-core/component/resource"
	C "github.com/Miku0139oao/aster-core/constant"
	P "github.com/Miku0139oao/aster-core/constant/provider"
	"github.com/Miku0139oao/aster-core/hub/executor"
	"github.com/Miku0139oao/aster-core/log"
	"github.com/Miku0139oao/aster-core/tunnel"

	"github.com/metacubex/chi"
	"github.com/metacubex/chi/render"
	"github.com/metacubex/http"
)

const (
	diagnosticsStatusOK       = "ok"
	diagnosticsStatusDegraded = "degraded"

	diagnosticsKindProxy = "proxy"
	diagnosticsKindRule  = "rule"
)

type diagnosticsView struct {
	Status     string                `json:"status"`
	Version    string                `json:"version"`
	LastApply  executor.ApplyResult  `json:"last_apply"`
	Providers  []diagnosticsProvider `json:"providers"`
	UDPDrops   tunnel.UDPDrops       `json:"udp_drops"`
	RecentLogs []log.RecentEntry     `json:"recent_logs"`
}

type diagnosticsProvider struct {
	Kind        string `json:"kind"`
	Name        string `json:"name"`
	Count       int    `json:"count"`
	LastError   string `json:"last_error,omitempty"`
	LastErrorAt int64  `json:"last_error_at,omitempty"`
}

// addDiagnosticsRoutes registers GET /diagnostics on the /api/aster router. The
// controller authentication is already applied by the parent router.
func addDiagnosticsRoutes(router chi.Router) {
	router.Get("/diagnostics", getDiagnostics)
}

func getDiagnostics(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Cache-Control", "no-store")
	render.JSON(writer, request, collectDiagnostics())
}

// collectDiagnostics takes a snapshot of the process state. Providers and
// RecentLogs are never nil, and no address in it carries a path, a query or
// user information.
func collectDiagnostics() diagnosticsView {
	lastApply := executor.LastApply()
	lastApply.Error = redactMessage(lastApply.Error)

	providers := diagnosticsProviders(diagnosticsKindProxy, tunnel.Providers())
	providers = append(providers, diagnosticsProviders(diagnosticsKindRule, tunnel.RuleProviders())...)

	status := diagnosticsStatusOK
	// A zero time means that no configuration was applied yet, which is no failure.
	if (lastApply.At != 0 && !lastApply.OK) ||
		slices.ContainsFunc(providers, func(p diagnosticsProvider) bool { return p.LastError != "" }) {
		status = diagnosticsStatusDegraded
	}

	entries := log.Recent()
	recentLogs := make([]log.RecentEntry, 0, len(entries))
	for _, entry := range entries {
		recentLogs = append(recentLogs, log.RecentEntry{
			Time:    entry.Time.UTC().Truncate(time.Second),
			Level:   entry.Level,
			Message: redactMessage(entry.Message),
		})
	}

	return diagnosticsView{
		Status:     status,
		Version:    C.Version,
		LastApply:  lastApply,
		Providers:  providers,
		UDPDrops:   tunnel.UDPDropStats(),
		RecentLogs: recentLogs,
	}
}

type countedProvider interface {
	P.Provider
	Count() int
}

// diagnosticsProviders describes the providers of one kind, sorted by name.
// Providers generated for groups load nothing and are left out.
func diagnosticsProviders[T countedProvider](kind string, providers map[string]T) []diagnosticsProvider {
	views := make([]diagnosticsProvider, 0, len(providers))
	for _, provider := range providers {
		if provider.VehicleType() == P.Compatible {
			continue
		}
		view := diagnosticsProvider{Kind: kind, Name: provider.Name(), Count: provider.Count()}
		if reporter, ok := any(provider).(resource.LastErrorReporter); ok {
			if message, at := reporter.LastError(); message != "" {
				view.LastError = redactMessage(message)
				view.LastErrorAt = at.Unix()
			}
		}
		views = append(views, view)
	}
	slices.SortFunc(views, func(a, b diagnosticsProvider) int { return cmp.Compare(a.Name, b.Name) })
	return views
}

// messageAddress matches an address up to the next space or double quote. Other
// punctuation can be part of a credential, so it does not end the match.
var messageAddress = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*)://[^\s"]+`)

// messagePunctuation is what a message may put directly behind an address.
const messagePunctuation = ".,;:!'`)}>\\"

// redactMessage hides the private parts of every address in message. HTTP
// addresses keep their host. Of any other address only the scheme is left, because
// share links may carry the credential in place of the host. Redacting a message
// again does not change it.
func redactMessage(message string) string {
	return messageAddress.ReplaceAllStringFunc(message, func(match string) string {
		address := strings.TrimRight(match, messagePunctuation)
		punctuation := match[len(address):]
		scheme, _, _ := strings.Cut(address, "://")
		if strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https") {
			return mihomoHttp.RedactURL(address) + punctuation
		}
		return scheme + "://***" + punctuation
	})
}
