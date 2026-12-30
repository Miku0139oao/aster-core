package route

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/dialer"
	"github.com/Miku0139oao/aster-core/component/kerneldirect"
	trafficControl "github.com/Miku0139oao/aster-core/component/trafficcontrol"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/listener"
	LC "github.com/Miku0139oao/aster-core/listener/config"

	"github.com/metacubex/http/httptest"
	"github.com/stretchr/testify/require"
)

type trafficControlCapabilitiesResponse struct {
	TrafficControl struct {
		Compression string `json:"compression"`
		Persistence bool   `json:"persistence"`
	} `json:"traffic_control"`
	KernelDirect struct {
		Version          int      `json:"version"`
		Backends         []string `json:"backends"`
		Features         []string `json:"features"`
		DeprecatedFields []string `json:"deprecated_fields"`
	} `json:"kernel_direct"`
}

type kernelDirectStatusResponse struct {
	Backend     string                     `json:"backend"`
	FastPaths   []json.RawMessage          `json:"fast_paths"`
	LearnedSets []kernelDirectLearnedSet   `json:"learned_sets"`
	Process     kernelDirectProcessStatus  `json:"process"`
	Aster       *kernelDirectTrafficStatus `json:"aster_traffic"`
	Proxy       *kernelDirectTrafficStatus `json:"proxy_traffic"`
}

type kernelDirectLearnedSet struct {
	MaxEntries       *uint32 `json:"max_entries"`
	MaxRecords       *uint64 `json:"max_records"`
	LearnedAddresses *int    `json:"learned_addresses"`
	DirectAddresses  *int    `json:"direct_addresses"`
	ProxyAddresses   *int    `json:"proxy_addresses"`
	LearnedDomains   *int    `json:"learned_domains"`
	Evictions        *uint64 `json:"evictions"`
}

type kernelDirectProcessStatus struct {
	PID *int `json:"pid"`
}

type kernelDirectTrafficStatus struct {
	UploadBytes                int64 `json:"upload_bytes"`
	DownloadBytes              int64 `json:"download_bytes"`
	UploadRateBytesPerSecond   int64 `json:"upload_rate_bytes_per_second"`
	DownloadRateBytesPerSecond int64 `json:"download_rate_bytes_per_second"`
	ActiveConnections          int   `json:"active_connections"`
}

func setupTrafficControlRouteTest(t *testing.T) {
	t.Helper()
	require.NoError(t, trafficControl.Default.Configure(&trafficControl.Config{
		Enabled: true, StorePath: filepath.Join(t.TempDir(), "traffic.db"), CheckpointInterval: time.Hour,
		MaxStoreSize: trafficControl.DefaultStoreLimit,
		Reports:      trafficControl.ReportsConfig{Enabled: true, HourlyRetention: trafficControl.DefaultHourlyRetention, DailyRetention: trafficControl.DefaultDailyRetention, MonthlyRetention: trafficControl.DefaultMonthlyRetention, OrphanRetention: trafficControl.DefaultOrphanRetention},
		Policies:     []trafficControl.Policy{{ID: "global", Kind: trafficControl.PolicyGlobal, Enabled: true}},
	}))
	t.Cleanup(func() { _ = trafficControl.Default.Configure(nil) })
}

func TestTrafficControlRoutesUseControllerAuthentication(t *testing.T) {
	setupTrafficControlRouteTest(t)
	handler := router(false, "controller-secret", "", Cors{}, asterRoutePolicy{})
	for _, test := range []struct {
		token  string
		status int
	}{{"", 401}, {"wrong", 401}, {"controller-secret", 200}} {
		request := httptest.NewRequest("GET", "http://controller/api/aster/traffic-control/status", nil)
		if test.token != "" {
			request.Header.Set("Authorization", "Bearer "+test.token)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		require.Equal(t, test.status, response.Code)
	}
}

func TestTrafficControlCapabilitiesAdvertisePersistence(t *testing.T) {
	setupTrafficControlRouteTest(t)
	handler := router(false, "", "", Cors{}, asterRoutePolicy{})
	request := httptest.NewRequest("GET", "http://controller/api/aster/capabilities", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, 200, response.Code)

	var capabilities trafficControlCapabilitiesResponse
	require.NoError(t, json.NewDecoder(response.Body).Decode(&capabilities))
	require.Equal(t, "zstd", capabilities.TrafficControl.Compression)
	require.True(t, capabilities.TrafficControl.Persistence)
	require.Equal(t, 4, capabilities.KernelDirect.Version, "hub/route/traffic_control.go must advertise kernel_direct.version 4")
	require.Contains(t, capabilities.KernelDirect.Backends, "ebpf-tc-lpm-lru-redirect")
	require.Contains(t, capabilities.KernelDirect.Features, "tc-tun-redirect")
	require.Contains(t, capabilities.KernelDirect.Features, "local-address-bypass")
	require.Contains(t, capabilities.KernelDirect.Features, "control-plane-traffic-estimate")
	require.Contains(t, capabilities.KernelDirect.Features, "bounded-learned-set")
	require.Contains(t, capabilities.KernelDirect.DeprecatedFields, "proxy_traffic", "hub/route/traffic_control.go must declare the compatibility alias")
}

func TestKernelDirectStatusUsesNftFallbackWithoutActiveFastPath(t *testing.T) {
	controller := kerneldirect.Register(func(string, netip.Addr) bool { return true }, func(kerneldirect.DecisionSets) {}, kerneldirect.ControllerOptions{MaxEntries: 123})
	t.Cleanup(func() { require.NoError(t, controller.Close()) })

	originalProbe := kernelDirectNFTablesAvailable
	t.Cleanup(func() { kernelDirectNFTablesAvailable = originalProbe })

	for _, tc := range []struct {
		name    string
		probe   bool
		backend string
	}{
		{name: "nftables available", probe: true, backend: "nftables"},
		{name: "nftables unavailable", probe: false, backend: "unavailable"},
	} {
		kernelDirectNFTablesAvailable = func() bool { return tc.probe }
		handler := router(false, "", "", Cors{}, asterRoutePolicy{})
		request := httptest.NewRequest("GET", "http://controller/api/aster/kernel-direct/status", nil)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		require.Equal(t, 200, response.Code, tc.name)

		var status kernelDirectStatusResponse
		require.NoError(t, json.NewDecoder(response.Body).Decode(&status), tc.name)
		require.Equal(t, tc.backend, status.Backend, tc.name)
		require.NotNil(t, status.FastPaths, "fast_paths must be a JSON array")
		require.Empty(t, status.FastPaths)
		require.NotNil(t, status.LearnedSets, "learned_sets must be a JSON array")
		require.Len(t, status.LearnedSets, 1)

		learned := status.LearnedSets[0]
		require.NotNil(t, learned.MaxEntries, "learned_sets item is missing max_entries")
		require.NotNil(t, learned.MaxRecords, "learned_sets item is missing max_records; update component/kerneldirect/controller.go")
		require.NotNil(t, learned.LearnedAddresses, "learned_sets item is missing learned_addresses")
		require.NotNil(t, learned.DirectAddresses, "learned_sets item is missing direct_addresses")
		require.NotNil(t, learned.ProxyAddresses, "learned_sets item is missing proxy_addresses")
		require.NotNil(t, learned.LearnedDomains, "learned_sets item is missing learned_domains")
		require.NotNil(t, learned.Evictions, "learned_sets item is missing evictions")
		require.Equal(t, uint32(123), *learned.MaxEntries)
		require.Equal(t, uint64(492), *learned.MaxRecords)
		require.Zero(t, *learned.LearnedAddresses)
		require.Zero(t, *learned.DirectAddresses)
		require.Zero(t, *learned.ProxyAddresses)
		require.Zero(t, *learned.LearnedDomains)
		require.Zero(t, *learned.Evictions)

		require.NotNil(t, status.Process.PID, "process.pid must be present")
		require.Positive(t, *status.Process.PID)
		require.NotNil(t, status.Aster, "aster_traffic must be an object")
		require.NotNil(t, status.Proxy, "proxy_traffic must be an object")
		require.Equal(t, status.Aster, status.Proxy, "aster_traffic and proxy_traffic must be identical")
	}
}

func TestTrafficControlKernelDirectPatchMaxEntriesContract(t *testing.T) {
	t.Run("zero defaults and persists", func(t *testing.T) {
		zero := uint32(0)
		patched := pointerOrDefaultTun(&tunSchema{KernelDirectMaxEntries: &zero}, LC.Tun{KernelDirectMaxEntries: 17})
		require.Equal(t, uint32(4096), patched.KernelDirectMaxEntries)
	})

	t.Run("omitted enable preserves existing tun", func(t *testing.T) {
		eightK := uint32(8192)
		patched := pointerOrDefaultTun(&tunSchema{KernelDirectMaxEntries: &eightK}, LC.Tun{Enable: true, KernelDirectMaxEntries: 4096})
		require.True(t, patched.Enable, "PATCH {tun.kernel-direct-max-entries} must not flip Enable to false")
		require.Equal(t, uint32(8192), patched.KernelDirectMaxEntries)
	})

	t.Run("explicit enable false still disables", func(t *testing.T) {
		disabled := false
		patched := pointerOrDefaultTun(&tunSchema{Enable: &disabled}, LC.Tun{Enable: true})
		require.False(t, patched.Enable)
	})

	t.Run("explicit enable true keeps tun", func(t *testing.T) {
		enabled := true
		eightK := uint32(8192)
		patched := pointerOrDefaultTun(&tunSchema{Enable: &enabled, KernelDirectMaxEntries: &eightK}, LC.Tun{Enable: false, KernelDirectMaxEntries: 4096})
		require.True(t, patched.Enable)
		require.Equal(t, uint32(8192), patched.KernelDirectMaxEntries)
	})

	t.Run("over maximum errors", func(t *testing.T) {
		request := httptest.NewRequest("PATCH", "http://controller/configs", strings.NewReader(`{"tun":{"kernel-direct-max-entries":65537}}`))
		response := httptest.NewRecorder()
		patchConfigs(response, request)
		require.Equal(t, 400, response.Code, "PATCH must reject kernel-direct-max-entries above 65536")
	})
}

func TestPatchConfigsRejectsKernelDirectWithoutAutoRedirect(t *testing.T) {
	previous := listener.LastTunConf
	t.Cleanup(func() { listener.LastTunConf = previous })
	listener.LastTunConf = LC.Tun{Enable: true, AutoRoute: true, AutoRedirect: false, KernelDirect: false}

	request := httptest.NewRequest("PATCH", "http://controller/configs", strings.NewReader(`{"tun":{"kernel-direct":true}}`))
	response := httptest.NewRecorder()
	patchConfigs(response, request)
	require.Equal(t, 400, response.Code, "PATCH must reject kernel-direct without auto-route and auto-redirect")
	require.Contains(t, response.Body.String(), "tun kernel-direct requires auto-route and auto-redirect")
	require.False(t, listener.LastTunConf.KernelDirect, "failed PATCH must not persist kernel-direct")
	require.True(t, listener.LastTunConf.Enable, "failed PATCH must not disable TUN")
}

func TestPatchConfigsReportsTunStartFailure(t *testing.T) {
	previous := listener.LastTunConf
	previousAllowLan := listener.AllowLan()
	t.Cleanup(func() {
		listener.LastTunConf = previous
		listener.SetAllowLan(previousAllowLan)
	})
	listener.LastTunConf = LC.Tun{Enable: true, AutoRoute: true, DNSHijack: []string{"8.8.8.8:53"}}
	listener.SetAllowLan(false)

	request := httptest.NewRequest("PATCH", "http://controller/configs", strings.NewReader(`{"allow-lan":true,"tun":{"dns-hijack":["not-an-addrport"]}}`))
	response := httptest.NewRecorder()
	patchConfigs(response, request)
	require.NotEqual(t, 204, response.Code, "PATCH must not report success after sing_tun.New fails")
	require.Equal(t, 500, response.Code)
	require.Contains(t, response.Body.String(), "dns-hijack")
	require.True(t, listener.LastTunConf.Enable, "failed recreate must keep the previous Enable")
	require.Equal(t, []string{"8.8.8.8:53"}, listener.LastTunConf.DNSHijack)
	require.True(t, listener.GetTunConf().Enable)
	require.False(t, listener.AllowLan(), "failed TUN activation must not commit unrelated PATCH fields")
}

func TestUpdateConfigsReportsTunStartFailureFromApplyConfig(t *testing.T) {
	previous := listener.LastTunConf
	t.Cleanup(func() { listener.LastTunConf = previous })
	listener.LastTunConf = LC.Tun{}

	body, err := json.Marshal(map[string]string{
		"payload": "tun:\n  enable: true\n  dns-hijack:\n    - not-an-addrport\ndns:\n  enable: false\n",
	})
	require.NoError(t, err)
	request := httptest.NewRequest("PUT", "http://controller/configs", strings.NewReader(string(body)))
	response := httptest.NewRecorder()

	updateConfigs(response, request)

	require.Equal(t, 500, response.Code)
	require.Contains(t, response.Body.String(), "dns-hijack")
	require.False(t, listener.LastTunConf.Enable, "failed ApplyConfig must not persist the requested TUN config")
}

func TestPatchConfigsRejectsKernelDirectEBPFWithoutInterfaces(t *testing.T) {
	previous := listener.LastTunConf
	t.Cleanup(func() { listener.LastTunConf = previous })
	listener.LastTunConf = LC.Tun{Enable: true, AutoRoute: true, AutoRedirect: true, KernelDirect: true}

	request := httptest.NewRequest("PATCH", "http://controller/configs", strings.NewReader(`{"tun":{"kernel-direct-ebpf":true}}`))
	response := httptest.NewRecorder()
	patchConfigs(response, request)
	require.Equal(t, 400, response.Code)
	require.Contains(t, response.Body.String(), "tun kernel-direct-ebpf requires kernel-direct-ebpf-interfaces")
	require.False(t, listener.LastTunConf.KernelDirectEBPF)
}

func TestPatchConfigsRejectsKernelDirectEBPFDirectPrefixesWithoutEBPF(t *testing.T) {
	previous := listener.LastTunConf
	t.Cleanup(func() { listener.LastTunConf = previous })
	listener.LastTunConf = LC.Tun{Enable: true, AutoRoute: true, AutoRedirect: true, KernelDirect: true}

	request := httptest.NewRequest("PATCH", "http://controller/configs", strings.NewReader(`{"tun":{"kernel-direct-ebpf-direct-prefixes":["8.8.8.0/24"]}}`))
	response := httptest.NewRecorder()
	patchConfigs(response, request)
	require.Equal(t, 400, response.Code)
	require.Contains(t, response.Body.String(), "tun kernel-direct-ebpf-direct-prefixes requires kernel-direct-ebpf")
	require.Empty(t, listener.LastTunConf.KernelDirectEBPFDirectPrefixes)
}

func TestPatchTuicEnablePreservesOmittedValue(t *testing.T) {
	listen := "127.0.0.1:8443"
	patched := pointerOrDefaultTuicServer(&tuicServerSchema{Listen: &listen}, LC.TuicServer{Enable: true, Listen: "127.0.0.1:443"})
	require.True(t, patched.Enable, "PATCH {tuic-server.listen} must not flip Enable to false")
	require.Equal(t, listen, patched.Listen)

	disabled := false
	patched = pointerOrDefaultTuicServer(&tuicServerSchema{Enable: &disabled}, LC.TuicServer{Enable: true})
	require.False(t, patched.Enable)
}

func TestTrafficControlPoliciesGetPutRoundTripKeepsEnabled(t *testing.T) {
	setupTrafficControlRouteTest(t)
	handler := router(false, "", "", Cors{}, asterRoutePolicy{})

	getRequest := httptest.NewRequest("GET", "http://controller/api/aster/traffic-control/policies", nil)
	getResponse := httptest.NewRecorder()
	handler.ServeHTTP(getResponse, getRequest)
	require.Equal(t, 200, getResponse.Code)

	var got struct {
		Revision uint64          `json:"revision"`
		Config   json.RawMessage `json:"config"`
	}
	require.NoError(t, json.NewDecoder(getResponse.Body).Decode(&got))
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(got.Config, &raw))
	require.Contains(t, raw, "enabled", "GET must emit kebab-case RawConfig so PUT can round-trip")
	require.NotContains(t, raw, "Enabled")
	require.Equal(t, "true", strings.TrimSpace(string(raw["enabled"])))
	require.Contains(t, raw, "store", "GET must emit store so PUT can keep the same database")

	before, _ := trafficControl.Default.Config()
	putBody, err := json.Marshal(map[string]interface{}{"revision": got.Revision, "config": got.Config})
	require.NoError(t, err)
	putRequest := httptest.NewRequest("PUT", "http://controller/api/aster/traffic-control/policies", strings.NewReader(string(putBody)))
	putRequest.Header.Set("Content-Type", "application/json")
	putResponse := httptest.NewRecorder()
	handler.ServeHTTP(putResponse, putRequest)
	require.Equal(t, 200, putResponse.Code, "PUT of GET body must succeed: %s", putResponse.Body.String())
	require.True(t, trafficControl.Default.Enabled(), "GET→PUT must not disable traffic-control")
	after, _ := trafficControl.Default.Config()
	require.Equal(t, before.StorePath, after.StorePath, "GET→PUT must keep the same store path")
}

func TestTrafficControlReportsUnknownKeyUsesEmptyArray(t *testing.T) {
	setupTrafficControlRouteTest(t)
	handler := router(false, "", "", Cors{}, asterRoutePolicy{})
	request := httptest.NewRequest("GET", "http://controller/api/aster/traffic-control/reports?key=missing:key", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, 200, response.Code)

	var payload struct {
		Buckets json.RawMessage `json:"buckets"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&payload))
	require.Equal(t, "[]", string(payload.Buckets), "missing report series must encode buckets as [] not null")
}

func TestTrafficControlPolicyUpdateRejectsStaleRevision(t *testing.T) {
	setupTrafficControlRouteTest(t)
	handler := router(false, "", "", Cors{}, asterRoutePolicy{})
	_, revision := trafficControl.Default.Config()
	body := fmt.Sprintf(`{"revision":%d,"config":{"enabled":false}}`, revision+1)
	request := httptest.NewRequest("PUT", "http://controller/api/aster/traffic-control/policies", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, 409, response.Code)
	require.Contains(t, response.Body.String(), "revision conflict")
}

func TestTrafficControlCSVExport(t *testing.T) {
	setupTrafficControlRouteTest(t)
	session := trafficControl.Default.Open(trafficControl.Flow{})
	require.NotNil(t, session)
	session.Record(trafficControl.Upload, 12)
	session.Record(trafficControl.Download, 34)
	session.Close()

	now := time.Now().UTC()
	query := url.Values{
		"key":         []string{"global:global"},
		"granularity": []string{"hour"},
		"from":        []string{fmt.Sprint(now.Add(-time.Hour).Unix())},
		"to":          []string{fmt.Sprint(now.Add(time.Hour).Unix())},
	}
	request := httptest.NewRequest("GET", "http://controller/api/aster/traffic-control/reports/export.csv?"+query.Encode(), nil)
	response := httptest.NewRecorder()
	router(false, "", "", Cors{}, asterRoutePolicy{}).ServeHTTP(response, request)
	require.Equal(t, 200, response.Code)
	require.Equal(t, "text/csv; charset=utf-8", response.Header().Get("Content-Type"))
	require.Contains(t, response.Body.String(), "global:global,hour")
	require.Contains(t, response.Body.String(), ",12,34,1,0")
}

type trafficControlPoliciesResponse struct {
	Revision  uint64 `json:"revision"`
	Persisted *bool  `json:"persisted"`
	Note      string `json:"note"`
	// Raw messages tell an integer from a string that holds digits.
	Config struct {
		MaxStoreSize json.RawMessage `json:"max-store-size"`
		Global       struct {
			UploadBPS   json.RawMessage `json:"upload-bps"`
			DownloadBPS json.RawMessage `json:"download-bps"`
			Quota       struct {
				TotalBytes json.RawMessage `json:"total-bytes"`
			} `json:"quota"`
		} `json:"global"`
	} `json:"config"`
}

func trafficControlRequest(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, "http://controller/api/aster"+path, strings.NewReader(body))
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	response := httptest.NewRecorder()
	router(false, "", "", Cors{}, asterRoutePolicy{}).ServeHTTP(response, request)
	return response
}

func decodeTrafficControlPolicies(t *testing.T, response *httptest.ResponseRecorder) trafficControlPoliciesResponse {
	t.Helper()
	require.Equal(t, 200, response.Code, response.Body.String())
	var policies trafficControlPoliciesResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &policies))
	return policies
}

// requireTrafficControlError checks the status and that both error fields carry
// the same text, which it returns.
func requireTrafficControlError(t *testing.T, status int, response *httptest.ResponseRecorder) string {
	t.Helper()
	require.Equal(t, status, response.Code, response.Body.String())
	var body map[string]string
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	require.NotEmpty(t, body["message"])
	require.Equal(t, body["message"], body["error"])
	return body["message"]
}

func TestTrafficControlCapabilitiesAdvertisePolicyPersistenceAndDiagnostics(t *testing.T) {
	setupTrafficControlRouteTest(t)
	response := trafficControlRequest(t, "GET", "/capabilities", "")
	require.Equal(t, 200, response.Code)

	var capabilities struct {
		TrafficControl struct {
			Persistence       *bool `json:"persistence"`
			PolicyPersistence *bool `json:"policy_persistence"`
		} `json:"traffic_control"`
		Diagnostics struct {
			Version int `json:"version"`
		} `json:"diagnostics"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &capabilities))
	require.NotNil(t, capabilities.TrafficControl.Persistence)
	require.True(t, *capabilities.TrafficControl.Persistence)
	require.NotNil(t, capabilities.TrafficControl.PolicyPersistence)
	require.False(t, *capabilities.TrafficControl.PolicyPersistence)
	require.Equal(t, 1, capabilities.Diagnostics.Version)
}

func TestTrafficControlErrorsUseBothFields(t *testing.T) {
	setupTrafficControlRouteTest(t)
	_, revision := trafficControl.Default.Config()

	message := requireTrafficControlError(t, 400, trafficControlRequest(t, "GET", "/traffic-control/reports?granularity=week", ""))
	require.Equal(t, "invalid report granularity", message)

	message = requireTrafficControlError(t, 409, trafficControlRequest(t, "PUT", "/traffic-control/policies",
		fmt.Sprintf(`{"revision":%d,"config":{"enabled":false}}`, revision+1)))
	require.Contains(t, message, "revision conflict")

	message = requireTrafficControlError(t, 404, trafficControlRequest(t, "POST", "/traffic-control/policies/missing/reset", ""))
	require.Equal(t, trafficControl.ErrPolicyNotFound.Error(), message)
}

func TestTrafficControlPolicyUpdateAcceptsUnits(t *testing.T) {
	setupTrafficControlRouteTest(t)
	fileConfig, revision := trafficControl.Default.Config()

	body, err := json.Marshal(map[string]any{
		"revision": revision,
		"config": map[string]any{
			"enabled": true, "store": fileConfig.StorePath, "max-store-size": "64MiB",
			"global": map[string]any{
				"upload-bps": 20_000_000, "download-bps": "100mbps",
				"quota": map[string]any{"total-bytes": "100GiB", "window": "30d"},
			},
		},
	})
	require.NoError(t, err)
	updated := decodeTrafficControlPolicies(t, trafficControlRequest(t, "PUT", "/traffic-control/policies", string(body)))
	read := decodeTrafficControlPolicies(t, trafficControlRequest(t, "GET", "/traffic-control/policies", ""))
	for _, policies := range []trafficControlPoliciesResponse{updated, read} {
		require.Equal(t, "67108864", string(policies.Config.MaxStoreSize))
		require.Equal(t, "20000000", string(policies.Config.Global.UploadBPS))
		require.Equal(t, "100000000", string(policies.Config.Global.DownloadBPS))
		require.Equal(t, "107374182400", string(policies.Config.Global.Quota.TotalBytes))
		require.NotNil(t, policies.Persisted)
		require.False(t, *policies.Persisted)
		require.Equal(t, "runtime only; replaced by the configuration file on reload or restart", policies.Note)
	}

	// Applying the configuration file again, as a reload does, drops the update.
	require.NoError(t, trafficControl.Default.Configure(fileConfig))
	reloaded := decodeTrafficControlPolicies(t, trafficControlRequest(t, "GET", "/traffic-control/policies", ""))
	require.Greater(t, reloaded.Revision, read.Revision)
	require.Empty(t, reloaded.Config.Global.DownloadBPS)
	require.Empty(t, reloaded.Config.Global.Quota.TotalBytes)
	current, _ := trafficControl.Default.Config()
	require.Equal(t, fileConfig.Policies, current.Policies)
}

func TestTrafficControlPolicyUpdateRejectsBytesPerSecond(t *testing.T) {
	setupTrafficControlRouteTest(t)
	before, revision := trafficControl.Default.Config()
	message := requireTrafficControlError(t, 400, trafficControlRequest(t, "PUT", "/traffic-control/policies",
		fmt.Sprintf(`{"revision":%d,"config":{"enabled":true,"global":{"download-bps":"100MBps"}}}`, revision)))
	require.Contains(t, message, "bytes per second")
	require.Contains(t, message, "mbps")

	after, unchanged := trafficControl.Default.Config()
	require.Equal(t, revision, unchanged)
	require.Equal(t, before, after)
}

func TestTrafficControlReportKeysRoute(t *testing.T) {
	setupTrafficControlRouteTest(t)
	response := trafficControlRequest(t, "GET", "/traffic-control/reports/keys", "")
	require.Equal(t, 200, response.Code)
	require.JSONEq(t, `{"keys":[]}`, response.Body.String(), "no data must encode as [] not null")

	started := time.Now().Unix()
	session := trafficControl.Default.Open(trafficControl.Flow{})
	require.NotNil(t, session)
	session.Record(trafficControl.Upload, 12)
	session.Close()

	for _, query := range []string{"", "?prefix=", "?prefix=global:"} {
		response = trafficControlRequest(t, "GET", "/traffic-control/reports/keys"+query, "")
		require.Equal(t, 200, response.Code)
		var payload struct {
			Keys []trafficControl.ReportKey `json:"keys"`
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &payload))
		require.Len(t, payload.Keys, 1, query)
		require.Equal(t, "global:global", payload.Keys[0].Key)
		require.GreaterOrEqual(t, payload.Keys[0].LastSeen, started)
	}

	response = trafficControlRequest(t, "GET", "/traffic-control/reports/keys?prefix=device:", "")
	require.Equal(t, 200, response.Code)
	require.JSONEq(t, `{"keys":[]}`, response.Body.String())
}

func TestReportTimeFormats(t *testing.T) {
	setupTrafficControlRouteTest(t)
	from := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC).Unix()
	to := time.Date(2026, time.December, 2, 0, 0, 0, 0, time.UTC).Unix()
	for _, test := range []struct{ name, query string }{
		{"unix seconds", fmt.Sprintf("from=%d&to=%d", from, to)},
		{"utc", "from=2026-12-01T00:00:00Z&to=2026-12-02T00:00:00Z"},
		{"encoded offset", "from=2026-12-01T08%3A00%3A00%2B08%3A00&to=2026-12-02T08%3A00%3A00%2B08%3A00"},
		{"plain offset", "from=2026-12-01T08:00:00+08:00&to=2026-12-02T08:00:00+08:00"},
		{"negative offset", "from=2026-11-30T19:00:00-05:00&to=2026-12-01T19:00:00-05:00"},
		{"mixed", fmt.Sprintf("from=%d&to=2026-12-02T08:00:00+08:00", from)},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, path := range []string{"/traffic-control/reports", "/traffic-control/reports/summary"} {
				response := trafficControlRequest(t, "GET", path+"?"+test.query, "")
				require.Equal(t, 200, response.Code, response.Body.String())
				var payload struct {
					From int64 `json:"from"`
					To   int64 `json:"to"`
				}
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &payload))
				require.Equal(t, from, payload.From)
				require.Equal(t, to, payload.To)
			}
		})
	}

	for _, name := range []string{"from", "to"} {
		for _, value := range []string{"yesterday", "2026-12-01", "2026-12-01T00:00:00", "1.5"} {
			t.Run("invalid "+name+" "+value, func(t *testing.T) {
				message := requireTrafficControlError(t, 400, trafficControlRequest(t, "GET", "/traffic-control/reports?"+name+"="+value, ""))
				require.True(t, strings.HasPrefix(message, "invalid report "+name), message)
				require.Contains(t, message, "Unix seconds")
				require.Contains(t, message, "RFC 3339")
			})
		}
	}

	t.Run("inverted range", func(t *testing.T) {
		message := requireTrafficControlError(t, 400, trafficControlRequest(t, "GET", "/traffic-control/reports?from=2026-12-02T00:00:00Z&to=2026-12-01T00:00:00Z", ""))
		require.Contains(t, message, "report range must be positive")
	})
}

func TestTunSchemaPatchRoundTripsDNSMode(t *testing.T) {
	base := LC.Tun{Enable: true, AutoRoute: true, DNSMode: "", ProcessorsPerChannel: 1}

	// Omitted dns-mode must preserve the current value rather than clearing it.
	patched := pointerOrDefaultTun(&tunSchema{}, base)
	require.Equal(t, "", patched.DNSMode)

	// Each accepted value must survive the pointer schema round-trip.
	for _, dnsMode := range []string{"disabled", "native", "hijack"} {
		patched := pointerOrDefaultTun(&tunSchema{DNSMode: &dnsMode}, LC.Tun{Enable: true, DNSMode: "native"})
		require.Equal(t, dnsMode, patched.DNSMode, "PATCH must apply dns-mode %q", dnsMode)
	}

	// An explicit empty string must be distinguishable from an omitted field.
	empty := ""
	patched = pointerOrDefaultTun(&tunSchema{DNSMode: &empty}, LC.Tun{Enable: true, DNSMode: "hijack"})
	require.Equal(t, "", patched.DNSMode, "PATCH with an explicit empty dns-mode must reset to the legacy default")
}

func TestTunSchemaPatchRoundTripsCongestionController(t *testing.T) {
	base := LC.Tun{Stack: C.TunMips, CongestionController: "cubic"}
	patched := pointerOrDefaultTun(&tunSchema{}, base)
	require.Equal(t, "cubic", patched.CongestionController, "omitted congestion-controller must not clear the current value")

	for _, control := range []string{"bbr", "BbR3", ""} {
		patched = pointerOrDefaultTun(&tunSchema{CongestionController: &control}, base)
		require.Equal(t, control, patched.CongestionController)
		require.NoError(t, LC.ValidateTunCongestionController(patched.Stack, patched.CongestionController))
	}
}

func TestTunSchemaPatchRoundTripsProcessorsPerChannel(t *testing.T) {
	base := LC.Tun{Enable: true, ProcessorsPerChannel: 1}

	patched := pointerOrDefaultTun(&tunSchema{}, base)
	require.Equal(t, 1, patched.ProcessorsPerChannel, "omitted processors-per-channel must keep the default of 1")

	four := 4
	patched = pointerOrDefaultTun(&tunSchema{ProcessorsPerChannel: &four}, base)
	require.Equal(t, 4, patched.ProcessorsPerChannel)
}

func TestTunSchemaDecodesNewFieldsFromJSON(t *testing.T) {
	var schema configSchema
	body := `{"tun":{"dns-mode":"hijack","congestion-controller":"bbr3","processors-per-channel":2,"stack":"mips"}}`
	require.NoError(t, json.Unmarshal([]byte(body), &schema))
	require.NotNil(t, schema.Tun)
	require.NotNil(t, schema.Tun.DNSMode)
	require.Equal(t, "hijack", *schema.Tun.DNSMode)
	require.NotNil(t, schema.Tun.CongestionController)
	require.Equal(t, "bbr3", *schema.Tun.CongestionController)
	require.NotNil(t, schema.Tun.ProcessorsPerChannel)
	require.Equal(t, 2, *schema.Tun.ProcessorsPerChannel)
	require.NotNil(t, schema.Tun.Stack)
	require.Equal(t, C.TunMips, *schema.Tun.Stack)
}

func TestPatchConfigsRejectsUnknownTunDNSMode(t *testing.T) {
	previous := listener.LastTunConf
	t.Cleanup(func() { listener.LastTunConf = previous })
	listener.LastTunConf = LC.Tun{Enable: true, AutoRoute: true, DNSMode: "native"}

	request := httptest.NewRequest("PATCH", "http://controller/configs", strings.NewReader(`{"tun":{"dns-mode":"bogus"}}`))
	response := httptest.NewRecorder()
	patchConfigs(response, request)
	require.Equal(t, 400, response.Code, "PATCH must reject an unknown dns-mode")
	require.Contains(t, response.Body.String(), "invalid tun dns-mode")
	require.Equal(t, "native", listener.LastTunConf.DNSMode, "failed PATCH must not persist dns-mode")
}

func TestPatchConfigsRejectsInvalidTunCongestionController(t *testing.T) {
	for _, tc := range []struct {
		name    string
		current LC.Tun
		patch   string
	}{
		{
			name:    "invalid name",
			current: LC.Tun{Enable: true, Stack: C.TunMips, CongestionController: "cubic"},
			patch:   `{"congestion-controller":"not-a-controller"}`,
		},
		{
			name:    "switch to mips with inherited invalid name",
			current: LC.Tun{Enable: true, Stack: C.TunGvisor, CongestionController: "not-a-controller"},
			patch:   `{"stack":"mips"}`,
		},
		{
			name:    "invalid name while disabled",
			current: LC.Tun{Stack: C.TunMips, CongestionController: "cubic"},
			patch:   `{"congestion-controller":"not-a-controller"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previousConfig := listener.LastTunConf
			previousAllowLan := listener.AllowLan()
			previousInterface := dialer.DefaultInterface.Load()
			t.Cleanup(func() {
				listener.LastTunConf = previousConfig
				listener.SetAllowLan(previousAllowLan)
				dialer.DefaultInterface.Store(previousInterface)
			})
			listener.LastTunConf = tc.current
			listener.SetAllowLan(false)
			dialer.DefaultInterface.Store("original-interface")

			body := `{"allow-lan":true,"interface-name":"requested-interface","tun":` + tc.patch + `}`
			request := httptest.NewRequest("PATCH", "http://controller/configs", strings.NewReader(body))
			response := httptest.NewRecorder()
			patchConfigs(response, request)

			require.Equal(t, 400, response.Code)
			require.Contains(t, response.Body.String(), "invalid tun congestion-controller")
			require.True(t, listener.LastTunConf.Equal(tc.current), "failed PATCH must preserve the entire TUN config")
			require.False(t, listener.AllowLan(), "failed PATCH must not commit unrelated settings")
			require.Equal(t, "original-interface", dialer.DefaultInterface.Load())
		})
	}
}

func TestUpdateConfigsRejectsInvalidTunCongestionController(t *testing.T) {
	for _, payload := range []string{
		"tun:\n  enable: true\n  stack: mips\n  congestion-controller: not-a-controller\n",
		"tun:\n  enable: false\n  stack: mips\n  congestion-controller: not-a-controller\n",
		"listeners:\n  - name: test-tun\n    type: tun\n    stack: mips\n    congestion-controller: not-a-controller\n",
	} {
		t.Run(payload, func(t *testing.T) {
			previousConfig := listener.LastTunConf
			previousAllowLan := listener.AllowLan()
			previousInterface := dialer.DefaultInterface.Load()
			t.Cleanup(func() {
				listener.LastTunConf = previousConfig
				listener.SetAllowLan(previousAllowLan)
				dialer.DefaultInterface.Store(previousInterface)
			})
			current := LC.Tun{Enable: true, Stack: C.TunGvisor, CongestionController: "cubic"}
			listener.LastTunConf = current
			listener.SetAllowLan(false)
			dialer.DefaultInterface.Store("original-interface")
			body, err := json.Marshal(map[string]string{
				"payload": "allow-lan: true\ninterface-name: requested-interface\n" + payload,
			})
			require.NoError(t, err)
			request := httptest.NewRequest("PUT", "http://controller/configs", strings.NewReader(string(body)))
			response := httptest.NewRecorder()
			updateConfigs(response, request)

			require.Equal(t, 400, response.Code)
			require.Contains(t, response.Body.String(), "invalid tun congestion-controller")
			require.True(t, listener.LastTunConf.Equal(current), "failed PUT must not apply the parsed config")
			require.False(t, listener.AllowLan())
			require.Equal(t, "original-interface", dialer.DefaultInterface.Load())
		})
	}
}
