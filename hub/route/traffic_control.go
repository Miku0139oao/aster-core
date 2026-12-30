package route

import (
	"encoding/csv"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Miku0139oao/aster-core/component/kerneldirect"
	trafficControl "github.com/Miku0139oao/aster-core/component/trafficcontrol"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/tunnel"
	"github.com/Miku0139oao/aster-core/tunnel/statistic"

	"github.com/metacubex/chi"
	"github.com/metacubex/chi/render"
	"github.com/metacubex/http"
)

const trafficControlBodyLimit = 1 << 20

// trafficControlPolicyNote tells API clients that a policy update is not written
// to the configuration file.
const trafficControlPolicyNote = "runtime only; replaced by the configuration file on reload or restart"

var kernelDirectMetricsStartedAt = time.Now()

// kernelDirectNFTablesAvailable is a variable so tests can exercise both
// backend-selection branches without netlink privileges.
var kernelDirectNFTablesAvailable = kerneldirect.NFTablesAvailable

func trafficControlRouter() http.Handler {
	router := chi.NewRouter()
	router.Get("/capabilities", getTrafficControlCapabilities)
	router.Get("/kernel-direct/status", getKernelDirectStatus)
	router.Get("/traffic-control/policies", getTrafficControlPolicies)
	router.Put("/traffic-control/policies", putTrafficControlPolicies)
	router.Get("/traffic-control/status", getTrafficControlStatus)
	router.Get("/traffic-control/rules", getTrafficControlRules)
	router.Post("/traffic-control/policies/{id}/reset", resetTrafficControlPolicy)
	router.Get("/traffic-control/reports", getTrafficControlReports)
	router.Get("/traffic-control/reports/keys", getTrafficControlReportKeys)
	router.Get("/traffic-control/reports/summary", getTrafficControlReportSummary)
	router.Get("/traffic-control/reports/export.csv", exportTrafficControlReport)
	addDiagnosticsRoutes(router)
	return router
}

func getTrafficControlCapabilities(writer http.ResponseWriter, request *http.Request) {
	render.JSON(writer, request, render.M{
		"traffic_control": render.M{
			"version": 1, "enabled": trafficControl.Default.Enabled(), "dimensions": []string{"global", "device", "rule", "target"},
			"reports": []string{"hour", "day", "month"}, "compression": "zstd", "persistence": true,
			// Counters and reports persist, policies changed over the API do not.
			"policy_persistence": false,
		},
		"kernel_direct": render.M{
			"version": 4, "backends": []string{"nftables", "ebpf-tc", "ebpf-tc-lpm-lru", "ebpf-tc-lpm-lru-redirect"},
			"features":          []string{"ipv4-lpm", "ipv6-lpm", "5-tuple-lru", "proxy-steering", "atomic-generation", "tc-tun-redirect", "local-address-bypass", "control-plane-traffic-estimate", "bounded-learned-set"},
			"deprecated_fields": []string{"proxy_traffic"},
		},
		"diagnostics": render.M{"version": 1},
	})
}

func getKernelDirectStatus(writer http.ResponseWriter, request *http.Request) {
	paths := kerneldirect.FastPathStatuses()
	backend := "unavailable"
	if len(paths) > 0 {
		backend = paths[0].Backend
	} else if kernelDirectNFTablesAvailable() {
		backend = "nftables"
	}
	uploadRate, downloadRate := statistic.DefaultManager.Now()
	uploadTotal, downloadTotal := statistic.DefaultManager.Total()
	asterTraffic := render.M{
		"upload_bytes": uploadTotal, "download_bytes": downloadTotal,
		"upload_rate_bytes_per_second": uploadRate, "download_rate_bytes_per_second": downloadRate,
		"active_connections": statistic.DefaultManager.ConnectionCount(),
	}
	render.JSON(writer, request, render.M{
		"backend":      backend,
		"fast_paths":   paths,
		"learned_sets": kerneldirect.Statuses(),
		"process": render.M{
			"pid": os.Getpid(), "started_at": kernelDirectMetricsStartedAt.Unix(),
		},
		"aster_traffic": asterTraffic,
		// Deprecated alias of aster_traffic: all Aster-handled traffic,
		// including TUN DIRECT/default-tun fallback. Not proxy-only.
		// Kernel-bypassed DIRECT is excluded.
		"proxy_traffic": asterTraffic,
	})
}

func getTrafficControlPolicies(writer http.ResponseWriter, request *http.Request) {
	config, revision := trafficControl.Default.Config()
	render.JSON(writer, request, render.M{
		"revision": revision, "config": config.Raw(),
		"persisted": false, "note": trafficControlPolicyNote,
	})
}

type trafficControlUpdate struct {
	Revision uint64                    `json:"revision"`
	Config   *trafficControl.RawConfig `json:"config"`
}

func putTrafficControlPolicies(writer http.ResponseWriter, request *http.Request) {
	request.Body = http.MaxBytesReader(writer, request.Body, trafficControlBodyLimit)
	var update trafficControlUpdate
	if err := render.DecodeJSON(request.Body, &update); err != nil {
		writeTrafficControlError(writer, request, http.StatusBadRequest, err)
		return
	}
	current, revision := trafficControl.Default.Config()
	if revision != update.Revision {
		writeTrafficControlError(writer, request, http.StatusConflict, trafficControl.ErrRevisionConflict)
		return
	}
	config, err := trafficControl.ParseConfig(update.Config, func(path string) (string, error) {
		// GET emits the live StorePath. Accept it so GET → PUT can keep the same file
		// even when that path would not pass IsSafePath as a newly chosen store.
		if current != nil && path == current.StorePath {
			return current.StorePath, nil
		}
		resolved := C.Path.Resolve(path)
		if !C.Path.IsSafePath(resolved) {
			return "", C.Path.ErrNotSafePath(resolved)
		}
		return resolved, nil
	})
	if err != nil {
		writeTrafficControlError(writer, request, http.StatusBadRequest, err)
		return
	}
	if err := trafficControl.Default.ConfigureAtRevision(config, update.Revision); errors.Is(err, trafficControl.ErrRevisionConflict) {
		writeTrafficControlError(writer, request, http.StatusConflict, err)
		return
	} else if err != nil {
		writeTrafficControlError(writer, request, http.StatusInternalServerError, err)
		return
	}
	getTrafficControlPolicies(writer, request)
}

func getTrafficControlStatus(writer http.ResponseWriter, request *http.Request) {
	render.JSON(writer, request, trafficControl.Default.Status())
}

type trafficControlRuleView struct {
	Index       int    `json:"index"`
	Type        string `json:"type"`
	Payload     string `json:"payload"`
	Target      string `json:"target"`
	Fingerprint string `json:"fingerprint"`
}

func getTrafficControlRules(writer http.ResponseWriter, request *http.Request) {
	rules := tunnel.Rules()
	views := make([]trafficControlRuleView, 0, len(rules))
	for index, rule := range rules {
		canonical := trafficControl.CanonicalRule(rule.RuleType().String(), rule.Payload(), rule.Adapter())
		views = append(views, trafficControlRuleView{Index: index, Type: rule.RuleType().String(), Payload: rule.Payload(), Target: rule.Adapter(), Fingerprint: canonical.Fingerprint})
	}
	render.JSON(writer, request, render.M{"rules": views})
}

func resetTrafficControlPolicy(writer http.ResponseWriter, request *http.Request) {
	if err := trafficControl.Default.Reset(getEscapeParam(request, "id")); err != nil {
		// Reset mutates in-memory state before persisting, so persistence errors
		// (store I/O, limits) are server failures, not a missing policy.
		status := http.StatusInternalServerError
		if errors.Is(err, trafficControl.ErrPolicyNotFound) {
			status = http.StatusNotFound
		}
		writeTrafficControlError(writer, request, status, err)
		return
	}
	render.JSON(writer, request, trafficControl.Default.Status())
}

func trafficControlReportQuery(request *http.Request) (string, string, time.Time, time.Time, error) {
	query := request.URL.Query()
	key := query.Get("key")
	if key == "" {
		key = "global:global"
	}
	granularity := query.Get("granularity")
	if granularity == "" {
		granularity = "hour"
	}
	to := time.Now().UTC()
	from := to.Add(-24 * time.Hour)
	if value := query.Get("from"); value != "" {
		parsed, err := parseReportTime("from", value)
		if err != nil {
			return "", "", time.Time{}, time.Time{}, err
		}
		from = parsed
	}
	if value := query.Get("to"); value != "" {
		parsed, err := parseReportTime("to", value)
		if err != nil {
			return "", "", time.Time{}, time.Time{}, err
		}
		to = parsed
	}
	if !from.Before(to) || to.Sub(from) > 400*24*time.Hour {
		return "", "", time.Time{}, time.Time{}, errors.New("report range must be positive and at most 400 days")
	}
	return key, granularity, from, to, nil
}

// parseReportTime parses the query parameter called name, which is a Unix time
// in seconds or an RFC 3339 time.
func parseReportTime(name, value string) (time.Time, error) {
	if unix, err := strconv.ParseInt(value, 10, 64); err == nil {
		return time.Unix(unix, 0), nil
	}
	// A + that is not percent-encoded arrives as a space. RFC 3339 has no spaces
	// of its own, so it can only be the sign of the zone offset.
	if parsed, err := time.Parse(time.RFC3339, strings.ReplaceAll(value, " ", "+")); err == nil {
		return parsed, nil
	}
	return time.Time{}, fmt.Errorf("invalid report %s: use Unix seconds or an RFC 3339 time such as 2026-12-01T00:00:00Z", name)
}

func getTrafficControlReportKeys(writer http.ResponseWriter, request *http.Request) {
	keys := trafficControl.Default.ReportKeys(request.URL.Query().Get("prefix"), 0)
	render.JSON(writer, request, render.M{"keys": keys})
}

func getTrafficControlReports(writer http.ResponseWriter, request *http.Request) {
	key, granularity, from, to, err := trafficControlReportQuery(request)
	if err != nil {
		writeTrafficControlError(writer, request, http.StatusBadRequest, err)
		return
	}
	buckets, err := trafficControl.Default.Reports(key, granularity, from, to)
	if err != nil {
		writeTrafficControlError(writer, request, http.StatusBadRequest, err)
		return
	}
	if buckets == nil {
		buckets = []trafficControl.UsageBucket{}
	}
	render.JSON(writer, request, render.M{"key": key, "granularity": granularity, "from": from.Unix(), "to": to.Unix(), "buckets": buckets})
}

func getTrafficControlReportSummary(writer http.ResponseWriter, request *http.Request) {
	key, granularity, from, to, err := trafficControlReportQuery(request)
	if err != nil {
		writeTrafficControlError(writer, request, http.StatusBadRequest, err)
		return
	}
	buckets, err := trafficControl.Default.Reports(key, granularity, from, to)
	if err != nil {
		writeTrafficControlError(writer, request, http.StatusBadRequest, err)
		return
	}
	var total trafficControl.Counters
	for _, bucket := range buckets {
		total.UploadBytes += bucket.Counters.UploadBytes
		total.DownloadBytes += bucket.Counters.DownloadBytes
		total.Connections += bucket.Counters.Connections
		total.ExceededEvents += bucket.Counters.ExceededEvents
	}
	render.JSON(writer, request, render.M{"key": key, "from": from.Unix(), "to": to.Unix(), "summary": total})
}

func exportTrafficControlReport(writer http.ResponseWriter, request *http.Request) {
	key, granularity, from, to, err := trafficControlReportQuery(request)
	if err != nil {
		writeTrafficControlError(writer, request, http.StatusBadRequest, err)
		return
	}
	buckets, err := trafficControl.Default.Reports(key, granularity, from, to)
	if err != nil {
		writeTrafficControlError(writer, request, http.StatusBadRequest, err)
		return
	}
	writer.Header().Set("Content-Type", "text/csv; charset=utf-8")
	writer.Header().Set("Content-Disposition", `attachment; filename="aster-traffic-report.csv"`)
	writer.Header().Set("Cache-Control", "no-store")
	csvWriter := csv.NewWriter(writer)
	_ = csvWriter.Write([]string{"key", "granularity", "start", "upload_bytes", "download_bytes", "connections", "exceeded_events"})
	for _, bucket := range buckets {
		_ = csvWriter.Write([]string{key, granularity, strconv.FormatInt(bucket.Start, 10), strconv.FormatInt(bucket.Counters.UploadBytes, 10), strconv.FormatInt(bucket.Counters.DownloadBytes, 10), strconv.FormatInt(bucket.Counters.Connections, 10), strconv.FormatInt(bucket.Counters.ExceededEvents, 10)})
	}
	csvWriter.Flush()
}

func writeTrafficControlError(writer http.ResponseWriter, request *http.Request, status int, err error) {
	// error is the established field of this API, message the one every other
	// controller route uses.
	message := fmt.Sprint(err)
	render.Status(request, status)
	render.JSON(writer, request, render.M{"error": message, "message": message})
}
