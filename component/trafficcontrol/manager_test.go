package trafficcontrol

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func samePolicySlice(left, right []*runtimePolicy) bool {
	return len(left) > 0 && len(right) == len(left) && &left[0] == &right[0]
}

func sameStringSlice(left, right []string) bool {
	return len(left) > 0 && len(right) == len(left) && &left[0] == &right[0]
}

func testManagerConfig(path string) *Config {
	return &Config{
		Enabled: true, StorePath: path, CheckpointInterval: time.Hour, MaxStoreSize: DefaultStoreLimit,
		Reports: ReportsConfig{Enabled: true, HourlyRetention: DefaultHourlyRetention, DailyRetention: DefaultDailyRetention, MonthlyRetention: DefaultMonthlyRetention, OrphanRetention: DefaultOrphanRetention},
		Policies: []Policy{
			{ID: "global", Kind: PolicyGlobal, Enabled: true, Quota: QuotaConfig{TotalBytes: 100, Window: time.Hour, OverageUploadBPS: 64_000, OverageDownloadBPS: 256_000, Portal: true}},
			{ID: "phone", Kind: PolicyDevice, Enabled: true, SourceCIDRs: []netip.Prefix{netip.MustParsePrefix("192.0.2.9/32")}},
			{ID: "rule", Kind: PolicyRule, Enabled: true, Rule: CanonicalRule("DOMAIN-SUFFIX", "example.com", "Proxy")},
			{ID: "target", Kind: PolicyTarget, Enabled: true, Target: TargetSelector{Kind: "group", Name: "Proxy"}},
		},
	}
}

func TestManagerMatchesFourDimensionsAndPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "traffic.db")
	manager := NewManager()
	if err := manager.Configure(testManagerConfig(path)); err != nil {
		t.Fatal(err)
	}
	session := manager.Open(Flow{SourceIP: netip.MustParseAddr("192.0.2.9"), RuleType: "DomainSuffix", RulePayload: "example.com", RuleTarget: "Proxy", Chains: []string{"edge", "Proxy"}})
	if session == nil || len(session.binding.Load().policies) != 4 {
		t.Fatalf("expected four matching policies, got %#v", session)
	}
	session.Record(Upload, 60)
	session.Record(Download, 50)
	session.Close()
	status := manager.Status()
	if len(status.Policies) != 4 {
		t.Fatalf("expected four status rows, got %d", len(status.Policies))
	}
	if !status.Policies[0].OverQuota {
		t.Fatal("global quota should be exceeded")
	}
	if err := manager.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}

	restored := NewManager()
	if err := restored.Configure(testManagerConfig(path)); err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	status = restored.Status()
	for _, policy := range status.Policies {
		if policy.Counters.TotalBytes() != 110 {
			t.Fatalf("policy %s restored %d bytes", policy.Policy.ID, policy.Counters.TotalBytes())
		}
	}
}

func TestResetUnknownPolicyReturnsSentinel(t *testing.T) {
	manager := NewManager()
	require.NoError(t, manager.Configure(testManagerConfig(filepath.Join(t.TempDir(), "traffic.db"))))
	t.Cleanup(func() { _ = manager.Close() })
	require.ErrorIs(t, manager.Reset("missing"), ErrPolicyNotFound)
}

func TestReportRollupDoesNotDoubleCount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "traffic.db")
	manager := NewManager()
	now := time.Date(2026, 8, 6, 10, 30, 0, 0, time.UTC)
	manager.now = func() time.Time { return now }
	if err := manager.Configure(testManagerConfig(path)); err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	session := manager.Open(Flow{})
	session.Record(Upload, 10)
	now = now.Add(2 * time.Hour)
	if err := manager.Flush(); err != nil {
		t.Fatal(err)
	}
	manager.dirty.Store(true)
	if err := manager.Flush(); err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 8, 6, 0, 0, 0, 0, time.UTC)
	report, err := manager.Reports("global:global", "day", day, day.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(report) != 1 || report[0].Counters.UploadBytes != 10 {
		t.Fatalf("unexpected daily rollup: %#v", report)
	}
}

func TestManagerClosePublishesDisabledRuntime(t *testing.T) {
	manager := NewManager()
	require.NoError(t, manager.Configure(testManagerConfig(filepath.Join(t.TempDir(), "traffic.db"))))
	require.True(t, manager.Enabled())
	require.NoError(t, manager.Close())
	require.False(t, manager.Enabled())
	require.Empty(t, manager.Status().Policies)
}

func TestResetIsImmediatelyPersistent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "traffic.db")
	manager := NewManager()
	if err := manager.Configure(testManagerConfig(path)); err != nil {
		t.Fatal(err)
	}
	session := manager.Open(Flow{})
	session.Record(Upload, 120)
	if err := manager.Reset("global"); err != nil {
		t.Fatal(err)
	}
	if manager.Status().Policies[0].Counters.TotalBytes() != 0 {
		t.Fatal("reset did not clear counters")
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestQuotaPortalUsesSignedShortLivedURL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "traffic.db")
	config := testManagerConfig(path)
	config.Portal.Listen = "127.0.0.1:0"
	manager := NewManager()
	if err := manager.Configure(config); err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	session := manager.Open(Flow{})
	session.Record(Upload, 101)
	portalURL := session.PortalURL()
	if portalURL == "" {
		t.Fatal("expected signed portal URL")
	}
	response, err := http.Get(portalURL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("portal returned %d: %s", response.StatusCode, body)
	}
	if len(body) == 0 {
		t.Fatal("portal page is empty")
	}
}

func TestStoreRecoversFromVerifiedBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "traffic.db")
	manager := NewManager()
	if err := manager.Configure(testManagerConfig(path)); err != nil {
		t.Fatal(err)
	}
	session := manager.Open(Flow{})
	session.Record(Upload, 42)
	if err := manager.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".bak"); err != nil {
		t.Fatalf("backup was not created: %v", err)
	}
	if err := os.WriteFile(path, []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	recovered := NewManager()
	if err := recovered.Configure(testManagerConfig(path)); err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	if recovered.Status().Policies[0].Counters.UploadBytes != 42 {
		t.Fatal("backup did not restore counters")
	}
}

func TestReportsIncludeCurrentHourInDayAndMonth(t *testing.T) {
	manager := NewManager()
	now := time.Date(2026, time.August, 6, 12, 34, 0, 0, time.UTC)
	manager.now = func() time.Time { return now }
	require.NoError(t, manager.Configure(testManagerConfig(filepath.Join(t.TempDir(), "traffic.db"))))
	defer manager.Close()

	session := manager.Open(Flow{})
	require.NotNil(t, session)
	session.Record(Upload, 17)
	session.Record(Download, 29)
	session.Close()

	dayStart := time.Date(2026, time.August, 6, 0, 0, 0, 0, time.UTC)
	daily, err := manager.Reports("global:global", "day", dayStart, dayStart.Add(24*time.Hour))
	require.NoError(t, err)
	require.Equal(t, []UsageBucket{{Start: dayStart.Unix(), Counters: Counters{UploadBytes: 17, DownloadBytes: 29, Connections: 1}}}, daily)

	monthStart := time.Date(2026, time.August, 1, 0, 0, 0, 0, time.UTC)
	monthly, err := manager.Reports("global:global", "month", monthStart, monthStart.AddDate(0, 1, 0))
	require.NoError(t, err)
	require.Equal(t, []UsageBucket{{Start: monthStart.Unix(), Counters: Counters{UploadBytes: 17, DownloadBytes: 29, Connections: 1}}}, monthly)
}

func TestConfigureAtRevisionAllowsOnlyOneConcurrentUpdate(t *testing.T) {
	manager := NewManager()
	config := testManagerConfig(filepath.Join(t.TempDir(), "traffic.db"))
	require.NoError(t, manager.Configure(config))
	defer manager.Close()
	_, revision := manager.Config()

	start := make(chan struct{})
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			<-start
			results <- manager.ConfigureAtRevision(config, revision)
		}()
	}
	close(start)
	first, second := <-results, <-results
	require.True(t, (first == nil && errors.Is(second, ErrRevisionConflict)) || (second == nil && errors.Is(first, ErrRevisionConflict)))
}

func TestFailedConfigurePreservesActiveLifecycle(t *testing.T) {
	directory := t.TempDir()
	manager := NewManager()
	config := testManagerConfig(filepath.Join(directory, "active.db"))
	config.Portal.Listen = "127.0.0.1:0"
	require.NoError(t, manager.Configure(config))
	defer manager.Close()

	session := manager.Open(Flow{})
	require.NotNil(t, session)
	session.Record(Upload, 101)
	oldPortalURL := session.PortalURL()
	require.NotEmpty(t, oldPortalURL)
	oldRuntime := manager.runtime.Load()
	oldStore := manager.store
	oldPortal := manager.portal.Load()
	_, revision := manager.Config()

	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer occupied.Close()
	failed := config.Clone()
	failed.StorePath = filepath.Join(directory, "staged.db")
	failed.Portal.Listen = occupied.Addr().String()
	require.Error(t, manager.ConfigureAtRevision(failed, revision))

	current, currentRevision := manager.Config()
	require.Equal(t, revision, currentRevision)
	require.Equal(t, config.StorePath, current.StorePath)
	require.Same(t, oldRuntime, manager.runtime.Load())
	require.Same(t, oldStore, manager.store)
	require.Same(t, oldPortal, manager.portal.Load())
	manager.flusherMu.Lock()
	flusherRunning := manager.flushStop != nil
	manager.flusherMu.Unlock()
	require.True(t, flusherRunning)

	response, err := http.Get(oldPortalURL)
	require.NoError(t, err)
	response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	session.Record(Download, 1)
	require.Equal(t, int64(102), manager.Status().Policies[0].Counters.TotalBytes())
}

func TestConfigureReusesSameStoreAndPortal(t *testing.T) {
	manager := NewManager()
	config := testManagerConfig(filepath.Join(t.TempDir(), "traffic.db"))
	config.Portal.Listen = "127.0.0.1:0"
	require.NoError(t, manager.Configure(config))
	defer manager.Close()
	oldStore, oldPortal := manager.store, manager.portal.Load()

	updated := config.Clone()
	updated.Policies[0].UploadBPS = 1_000_000
	require.NoError(t, manager.Configure(updated))
	require.Same(t, oldStore, manager.store)
	require.Same(t, oldPortal, manager.portal.Load())
	require.Equal(t, int64(1_000_000), manager.runtime.Load().policies[0].spec.UploadBPS)
}

func TestIdenticalConfigureSkipsStoreRewriteAndKeepsPendingTraffic(t *testing.T) {
	manager := NewManager()
	config := testManagerConfig(filepath.Join(t.TempDir(), "traffic.db"))
	require.NoError(t, manager.Configure(config))
	defer manager.Close()
	require.NoError(t, manager.stopFlusher())

	session := manager.Open(Flow{})
	require.NotNil(t, session)
	session.Record(Upload, 123)
	session.Close()

	manager.mu.Lock()
	beforeSaves := manager.store.saveCount
	manager.mu.Unlock()
	_, beforeRevision := manager.Config()

	require.NoError(t, manager.Configure(config.Clone()))
	_, afterRevision := manager.Config()
	require.Greater(t, afterRevision, beforeRevision)

	manager.mu.Lock()
	afterSaves := manager.store.saveCount
	manager.mu.Unlock()
	require.Equal(t, beforeSaves, afterSaves, "identical config must not rewrite the store")

	// Pending traffic is still flushed on the next checkpoint.
	require.NoError(t, manager.Flush())
	manager.mu.Lock()
	afterSaves = manager.store.saveCount
	manager.mu.Unlock()
	require.Equal(t, beforeSaves+1, afterSaves)
	status := manager.Status()
	require.Equal(t, int64(123), status.Policies[0].Counters.UploadBytes)
}

func TestStoreIncrementalSaveOnlyWritesDirtyAndDeletesRemoved(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "traffic.db"), DefaultStoreLimit)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	policyA := &policyState{ID: "a", Identity: "x", Generation: 1, Buckets: map[int64]Counters{1: {UploadBytes: 5}}, dirtySeq: 1}
	report1 := &reportSeries{Key: "r1", Hourly: map[int64]Counters{1: {UploadBytes: 7}}, Daily: map[int64]Counters{}, Monthly: map[int64]Counters{}, Rolled: map[int64]bool{}, dirtySeq: 1}
	states := map[string]*policyState{"a": policyA}
	reports := map[string]*reportSeries{"r1": report1}
	require.NoError(t, store.Save(states, reports, 1))
	require.Zero(t, policyA.dirtySeq)
	require.Zero(t, report1.dirtySeq)

	loadedStates, loadedReports, checkpoint, err := store.Load()
	require.NoError(t, err)
	require.Equal(t, int64(1), checkpoint)
	require.Equal(t, int64(5), loadedStates["a"].Buckets[1].UploadBytes)
	require.Equal(t, int64(7), loadedReports["r1"].Hourly[1].UploadBytes)

	// Mutations without bumping dirtySeq must not be re-encoded into the store.
	policyA.Counters.UploadBytes = 99
	require.NoError(t, store.Save(states, reports, 2))
	loadedStates, _, checkpoint, err = store.Load()
	require.NoError(t, err)
	require.Equal(t, int64(2), checkpoint)
	require.Zero(t, loadedStates["a"].Counters.UploadBytes)

	// Dirty policy update, a new report series, and removal of r1.
	policyA.mu.Lock()
	policyA.Counters.UploadBytes = 42
	policyA.dirtySeq++
	policyA.mu.Unlock()
	report2 := &reportSeries{Key: "r2", Hourly: map[int64]Counters{2: {DownloadBytes: 8}}, Daily: map[int64]Counters{}, Monthly: map[int64]Counters{}, Rolled: map[int64]bool{}, dirtySeq: 1}
	reports = map[string]*reportSeries{"r2": report2}
	require.NoError(t, store.Save(states, reports, 3))

	loadedStates, loadedReports, _, err = store.Load()
	require.NoError(t, err)
	require.Equal(t, int64(42), loadedStates["a"].Counters.UploadBytes)
	require.NotContains(t, loadedReports, "r1")
	require.Contains(t, loadedReports, "r2")
	require.Equal(t, int64(8), loadedReports["r2"].Hourly[2].DownloadBytes)
}

func TestActiveSessionRebindsAcrossPolicyGenerations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "traffic.db")
	manager := NewManager()
	config := testManagerConfig(path)
	require.NoError(t, manager.Configure(config))
	defer manager.Close()

	session := manager.Open(Flow{})
	require.NotNil(t, session)
	firstBinding := session.binding.Load()
	firstState := firstBinding.policies[0].state
	session.Record(Upload, 10)

	sameIdentity := config.Clone()
	sameIdentity.Policies[0].UploadBPS = 1_000_000
	require.NoError(t, manager.Configure(sameIdentity))
	session.Record(Upload, 5)
	secondBinding := session.binding.Load()
	require.NotSame(t, firstBinding.runtime, secondBinding.runtime)
	require.Same(t, firstState, secondBinding.policies[0].state)
	require.Equal(t, int64(1), firstState.Active.Load())
	require.Equal(t, int64(15), secondBinding.policies[0].state.Counters.UploadBytes)

	changedIdentity := sameIdentity.Clone()
	changedIdentity.Policies[0].Quota.Window = 2 * time.Hour
	require.NoError(t, manager.Configure(changedIdentity))
	session.Record(Upload, 7)
	thirdBinding := session.binding.Load()
	thirdState := thirdBinding.policies[0].state
	require.NotSame(t, firstState, thirdState)
	require.Equal(t, int64(0), firstState.Active.Load())
	require.Equal(t, int64(1), thirdState.Active.Load())
	require.Equal(t, int64(7), thirdState.Counters.UploadBytes)

	removed := changedIdentity.Clone()
	removed.Policies = nil
	require.NoError(t, manager.Configure(removed))
	session.Record(Upload, 9)
	require.Empty(t, session.binding.Load().policies)
	require.Equal(t, int64(0), thirdState.Active.Load())
	session.Close()
}

func TestAllowPacketSupportsLowRateDatagramAndRollsBackReservations(t *testing.T) {
	manager := NewManager()
	now := time.Date(2026, time.August, 6, 12, 0, 0, 0, time.UTC)
	manager.now = func() time.Time { return now }
	first := newRuntimePolicy(Policy{ID: "first", Kind: PolicyGlobal, Enabled: true, UploadBPS: 8_000}, &policyState{})
	second := newRuntimePolicy(Policy{ID: "second", Kind: PolicyGlobal, Enabled: true, UploadBPS: 8_000}, &policyState{})
	runtime := &runtimeState{config: &Config{Enabled: true}, policies: []*runtimePolicy{first, second}}
	manager.runtime.Store(runtime)
	session := &Session{manager: manager}
	session.binding.Store(&sessionBinding{runtime: runtime, policies: runtime.policies})

	if !session.AllowPacket(Upload, 1500) {
		t.Fatal("one normal datagram was permanently rejected below 12 kbit/s")
	}
	// Exhaust the second limiter, then verify its rejection does not consume the
	// first policy's tokens.
	if !second.upload.AllowN(now, second.upload.Burst()-1500) {
		t.Fatal("failed to prepare exhausted limiter")
	}
	before := first.upload.TokensAt(now)
	if session.AllowPacket(Upload, 1500) {
		t.Fatal("expected stacked exhausted limiter to reject packet")
	}
	if after := first.upload.TokensAt(now); after != before {
		t.Fatalf("failed stacked admission consumed first limiter tokens: before=%v after=%v", before, after)
	}
}

func TestReportKeysAndSeriesAreBounded(t *testing.T) {
	dimensions := make([]string, maxReportKeysPerSession+50)
	for i := range dimensions {
		dimensions[i] = fmt.Sprintf("device:%d", i)
	}
	if keys := reportKeys(dimensions); len(keys) != maxReportKeysPerSession {
		t.Fatalf("report keys = %d, want %d", len(keys), maxReportKeysPerSession)
	}

	manager := NewManager()
	manager.reports = make(map[string]*reportSeries, maxReportSeries)
	for i := 0; i < maxReportSeries; i++ {
		key := fmt.Sprintf("existing:%d", i)
		manager.reports[key] = &reportSeries{Key: key}
	}
	if series := manager.reportSeries("overflow"); series == nil {
		t.Fatal("overflow must evict the least recently updated series instead of refusing new keys")
	}
	if len(manager.reports) != maxReportSeries {
		t.Fatalf("series count = %d, want %d", len(manager.reports), maxReportSeries)
	}
	if _, exists := manager.reports["existing:0"]; exists {
		t.Fatal("oldest series was not evicted")
	}
	if manager.reports["overflow"] == nil {
		t.Fatal("new series was not stored")
	}
}

func TestOrphanReportSeriesArePrunedAfterRetention(t *testing.T) {
	t0 := time.Date(2026, time.August, 6, 12, 0, 0, 0, time.UTC)
	now := t0
	manager := NewManager()
	manager.now = func() time.Time { return now }
	config := testManagerConfig(filepath.Join(t.TempDir(), "traffic.db"))
	config.Reports.OrphanRetention = 24 * time.Hour
	require.NoError(t, manager.Configure(config))
	require.NoError(t, manager.stopFlusher())
	defer manager.Close()

	phone := manager.Open(Flow{SourceIP: netip.MustParseAddr("192.0.2.9")})
	require.NotNil(t, phone)
	phone.Record(Upload, 1024)
	phone.Close()

	globalSession := manager.Open(Flow{})
	require.NotNil(t, globalSession)
	globalSession.Record(Upload, 1)
	globalSession.Close()

	manager.reportsMu.RLock()
	_, hadDeviceSeries := manager.reports["device:phone"]
	manager.reportsMu.RUnlock()
	require.True(t, hadDeviceSeries)

	// Drop the device policy while its report series is still recent: the
	// series must survive until the orphan retention window passes.
	withoutDevice := config.Clone()
	withoutDevice.Policies = withoutDevice.Policies[:1]
	for i := range withoutDevice.Policies {
		if withoutDevice.Policies[i].ID == "phone" {
			withoutDevice.Policies = append(withoutDevice.Policies[:i], withoutDevice.Policies[i+1:]...)
			break
		}
	}
	now = now.Add(time.Hour)
	require.NoError(t, manager.Configure(withoutDevice))
	manager.reportsMu.RLock()
	_, keptWhileFresh := manager.reports["device:phone"]
	manager.reportsMu.RUnlock()
	require.True(t, keptWhileFresh, "recent orphan series must not be dropped before retention")

	now = now.Add(25 * time.Hour)
	require.NoError(t, manager.Flush())
	manager.reportsMu.RLock()
	_, stillPresent := manager.reports["device:phone"]
	_, globalPresent := manager.reports["global:global"]
	manager.reportsMu.RUnlock()
	require.False(t, stillPresent, "stale orphan report series must be pruned")
	require.True(t, globalPresent, "configured policy series must be kept")
}

func TestConfiguredReportDimensionMatching(t *testing.T) {
	dimensions := map[string]struct{}{
		"device:phone":  {},
		"global:global": {},
	}
	require.True(t, reportKeyConfigured("device:phone", dimensions))
	require.True(t, reportKeyConfigured("device:phone|global:global", dimensions))
	require.False(t, reportKeyConfigured("device:unknown", dimensions))
	require.False(t, reportKeyConfigured("device:unknown|global:global", dimensions))
	require.False(t, reportKeyConfigured("device:phone|global:global|target:x", dimensions))
}

func TestReportsValidateGranularityBeforeMissingKey(t *testing.T) {
	manager := NewManager()
	if _, err := manager.Reports("missing", "bogus", time.Unix(0, 0), time.Unix(1, 0)); err == nil {
		t.Fatal("missing report key bypassed granularity validation")
	}
}

func TestStatusPolicyCIDRsAreDetached(t *testing.T) {
	manager := NewManager()
	config := testManagerConfig(filepath.Join(t.TempDir(), "traffic.db"))
	require.NoError(t, manager.Configure(config))
	defer manager.Close()
	status := manager.Status()
	var device *PolicyStatus
	for i := range status.Policies {
		if status.Policies[i].Policy.ID == "phone" {
			device = &status.Policies[i]
			break
		}
	}
	require.NotNil(t, device)
	device.Policy.SourceCIDRs[0] = netip.MustParsePrefix("203.0.113.0/24")
	status = manager.Status()
	for _, policy := range status.Policies {
		if policy.Policy.ID == "phone" {
			require.Equal(t, "192.0.2.9/32", policy.Policy.SourceCIDRs[0].String())
			return
		}
	}
	t.Fatal("phone policy disappeared")
}

func TestOverQuotaSessionRecoversWhenRollingWindowExpires(t *testing.T) {
	manager := NewManager()
	now := time.Date(2026, time.August, 6, 12, 0, 0, 0, time.UTC)
	manager.now = func() time.Time { return now }
	config := testManagerConfig(filepath.Join(t.TempDir(), "traffic.db"))
	config.Policies[0].Quota.Window = time.Hour
	require.NoError(t, manager.Configure(config))
	require.NoError(t, manager.stopFlusher())
	defer manager.Close()

	session := manager.Open(Flow{})
	require.NotNil(t, session)
	session.Record(Upload, 100)
	require.True(t, session.binding.Load().policies[0].state.OverQuota.Load())

	now = now.Add(2 * time.Hour)
	require.True(t, session.AllowPacket(Upload, 1))
	require.False(t, session.binding.Load().policies[0].state.OverQuota.Load())
	session.Close()
}

func TestRecordDoesNotFalseExceedFromStaleRollingWindow(t *testing.T) {
	manager := NewManager()
	now := time.Date(2026, time.August, 6, 12, 0, 0, 0, time.UTC)
	manager.now = func() time.Time { return now }
	config := testManagerConfig(filepath.Join(t.TempDir(), "traffic.db"))
	config.Policies[0].Quota.TotalBytes = 100
	config.Policies[0].Quota.Window = time.Hour
	require.NoError(t, manager.Configure(config))
	require.NoError(t, manager.stopFlusher())
	defer manager.Close()

	session := manager.Open(Flow{})
	require.NotNil(t, session)
	session.Record(Upload, 90)
	require.False(t, session.binding.Load().policies[0].state.OverQuota.Load())

	now = now.Add(2 * time.Hour)
	session.Record(Upload, 20)
	state := session.binding.Load().policies[0].state
	require.False(t, state.OverQuota.Load())
	require.Zero(t, state.Counters.ExceededEvents)
	require.Equal(t, int64(20), state.rolling.UploadBytes)
	session.Close()
}

func TestSingletonBindingSharesInternedSlices(t *testing.T) {
	manager := NewManager()
	now := time.Date(2026, time.August, 6, 12, 0, 0, 0, time.UTC)
	manager.now = func() time.Time { return now }
	config := testManagerConfig(filepath.Join(t.TempDir(), "traffic.db"))
	config.Policies = config.Policies[:1]
	require.NoError(t, manager.Configure(config))
	defer manager.Close()

	first := manager.Open(Flow{})
	second := manager.Open(Flow{})
	require.NotNil(t, first)
	require.NotNil(t, second)
	defer first.Close()
	defer second.Close()

	policy := manager.runtime.Load().policies[0]
	firstBinding, secondBinding := first.binding.Load(), second.binding.Load()
	require.True(t, samePolicySlice(policy.self, firstBinding.policies))
	require.True(t, samePolicySlice(firstBinding.policies, secondBinding.policies))
	require.True(t, sameStringSlice(policy.singletonKeys, firstBinding.dimensions))
	require.True(t, sameStringSlice(firstBinding.dimensions, secondBinding.dimensions))
	require.True(t, sameStringSlice(policy.singletonKeys, firstBinding.reportKeys))
	require.True(t, sameStringSlice(firstBinding.reportKeys, secondBinding.reportKeys))
	require.Equal(t, []string{"global:global"}, policy.singletonKeys)
	require.Equal(t, int64(2), policy.state.Active.Load())

	first.Record(Upload, 4)
	second.Record(Download, 6)
	hourly, err := manager.Reports("global:global", "hour", manager.now().Add(-time.Hour), manager.now().Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, []UsageBucket{{
		Start:    manager.now().Unix() / 3600 * 3600,
		Counters: Counters{UploadBytes: 4, DownloadBytes: 6, Connections: 2},
	}}, hourly)
}

func TestMultiMatchBindingsAreIndependentAndDedup(t *testing.T) {
	manager := NewManager()
	require.NoError(t, manager.Configure(testManagerConfig(filepath.Join(t.TempDir(), "traffic.db"))))
	defer manager.Close()

	flow := Flow{SourceIP: netip.MustParseAddr("192.0.2.9"), RuleType: "DomainSuffix", RulePayload: "example.com", RuleTarget: "Proxy", Chains: []string{"edge", "Proxy"}}
	first := manager.Open(flow)
	second := manager.Open(flow)
	require.NotNil(t, first)
	require.NotNil(t, second)
	defer first.Close()
	defer second.Close()

	firstBinding, secondBinding := first.binding.Load(), second.binding.Load()
	require.Len(t, firstBinding.policies, 4)
	require.Equal(t, firstBinding.policies, secondBinding.policies)
	require.False(t, samePolicySlice(firstBinding.policies, secondBinding.policies))
	require.False(t, samePolicySlice(firstBinding.policies, firstBinding.policies[0].self))

	wantDimensions := []string{"global:global", "device:phone", "rule:rule", "target:target"}
	require.Equal(t, wantDimensions, firstBinding.dimensions)
	require.Equal(t, wantDimensions, secondBinding.dimensions)
	require.False(t, sameStringSlice(firstBinding.dimensions, secondBinding.dimensions))
	require.Equal(t, reportKeys(wantDimensions), firstBinding.reportKeys)
	require.Equal(t, firstBinding.reportKeys, secondBinding.reportKeys)
	require.False(t, sameStringSlice(firstBinding.reportKeys, secondBinding.reportKeys))

	duplicate := NewManager()
	leftState := &policyState{ID: "global", Buckets: make(map[int64]Counters)}
	rightState := &policyState{ID: "global", Buckets: make(map[int64]Counters)}
	left := newRuntimePolicy(Policy{ID: "global", Kind: PolicyGlobal, Enabled: true}, leftState)
	right := newRuntimePolicy(Policy{ID: "global", Kind: PolicyGlobal, Enabled: true}, rightState)
	duplicate.runtime.Store(&runtimeState{
		config:   &Config{Enabled: true, Reports: ReportsConfig{Enabled: true}},
		policies: []*runtimePolicy{left, right},
	})
	session := duplicate.Open(Flow{})
	require.NotNil(t, session)
	defer session.Close()
	binding := session.binding.Load()
	require.Len(t, binding.policies, 2)
	require.Equal(t, []string{"global:global"}, binding.dimensions)
	require.Equal(t, []string{"global:global"}, binding.reportKeys)
	require.False(t, sameStringSlice(left.singletonKeys, binding.dimensions))
}

func TestOpenMissesAllPolicyKinds(t *testing.T) {
	manager := NewManager()
	config := testManagerConfig(filepath.Join(t.TempDir(), "traffic.db"))
	config.Policies[0].Enabled = false
	require.NoError(t, manager.Configure(config))
	defer manager.Close()

	require.Nil(t, manager.Open(Flow{}))
	require.Nil(t, manager.Open(Flow{SourceIP: netip.MustParseAddr("198.51.100.9"), RuleType: "DOMAIN", RulePayload: "other.test", RuleTarget: "Direct", Chains: []string{"direct"}}))

	matched := manager.Open(Flow{SourceIP: netip.MustParseAddr("192.0.2.9"), RuleType: "DomainSuffix", RulePayload: "example.com", RuleTarget: "Proxy", Chains: []string{"Proxy"}})
	require.NotNil(t, matched)
	require.Len(t, matched.binding.Load().policies, 3)
	matched.Close()
}

func TestSessionRebindsFromNoMatchBackToPolicies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "traffic.db")
	manager := NewManager()
	config := testManagerConfig(path)
	require.NoError(t, manager.Configure(config))
	defer manager.Close()

	session := manager.Open(Flow{})
	require.NotNil(t, session)
	session.Record(Upload, 10)
	state := session.binding.Load().policies[0].state
	require.Equal(t, int64(1), state.Active.Load())

	removed := config.Clone()
	removed.Policies = nil
	require.NoError(t, manager.Configure(removed))
	session.Record(Upload, 1)
	empty := session.binding.Load()
	require.NotNil(t, empty)
	require.Same(t, manager.runtime.Load(), empty.runtime)
	require.Empty(t, empty.policies)
	require.Equal(t, int64(0), state.Active.Load())
	require.Equal(t, int64(10), state.Counters.UploadBytes)

	session.Record(Upload, 1)
	require.Same(t, empty, session.binding.Load())

	require.NoError(t, manager.Configure(config))
	session.Record(Upload, 7)
	rebound := session.binding.Load()
	require.NotSame(t, empty, rebound)
	require.Same(t, manager.runtime.Load(), rebound.runtime)
	require.Len(t, rebound.policies, 1)
	require.True(t, samePolicySlice(rebound.policies[0].self, rebound.policies))
	require.Equal(t, int64(1), rebound.policies[0].state.Active.Load())
	require.Equal(t, int64(17), rebound.policies[0].state.Counters.UploadBytes)
	session.Close()
	require.Equal(t, int64(0), rebound.policies[0].state.Active.Load())
}

func TestConcurrentRecordAndConfigure(t *testing.T) {
	manager := NewManager()
	config := testManagerConfig(filepath.Join(t.TempDir(), "traffic.db"))
	require.NoError(t, manager.Configure(config))
	defer manager.Close()

	flow := Flow{SourceIP: netip.MustParseAddr("192.0.2.9"), RuleType: "DomainSuffix", RulePayload: "example.com", RuleTarget: "Proxy", Chains: []string{"Proxy"}}
	session := manager.Open(flow)
	require.NotNil(t, session)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 400; i++ {
			// Crossing 100-byte quota requestFlush; identity-changing Configure
			// below reseeds counters so the edge fires repeatedly against flusher restart.
			session.Record(Upload, 60)
			session.Record(Download, 50)
		}
	}()
	for i := 0; i < 40; i++ {
		updated := config.Clone()
		updated.Policies[0].UploadBPS = int64(8_000 + i)
		updated.Policies[0].Quota.Window = time.Hour + time.Duration(i)*time.Minute
		require.NoError(t, manager.Configure(updated))
	}
	<-done
	session.Record(Upload, 101)
	session.Close()
	status := manager.Status()
	require.NotEmpty(t, status.Policies)
	var global *PolicyStatus
	for i := range status.Policies {
		if status.Policies[i].Policy.ID == "global" {
			global = &status.Policies[i]
			break
		}
	}
	require.NotNil(t, global)
	require.True(t, global.OverQuota)
	require.Positive(t, global.Counters.ExceededEvents)
	for _, policy := range status.Policies {
		require.Zero(t, policy.Active)
	}
}

func TestRecordRecoversAfterQuotaWindowWithoutRescanningEveryPacket(t *testing.T) {
	manager := NewManager()
	now := time.Date(2026, time.August, 6, 12, 0, 0, 0, time.UTC)
	manager.now = func() time.Time { return now }
	config := testManagerConfig(filepath.Join(t.TempDir(), "traffic.db"))
	config.Policies[0].Quota.Window = time.Hour
	require.NoError(t, manager.Configure(config))
	require.NoError(t, manager.stopFlusher())
	defer manager.Close()

	session := manager.Open(Flow{})
	require.NotNil(t, session)
	session.Record(Upload, 100)
	require.True(t, session.binding.Load().policies[0].state.OverQuota.Load())

	now = now.Add(2 * time.Hour)
	session.Record(Upload, 1)
	state := session.binding.Load().policies[0].state
	require.False(t, state.OverQuota.Load())
	require.Equal(t, int64(1), state.rolling.UploadBytes)
	require.Equal(t, int64(101), state.Counters.UploadBytes)
	session.Close()
}

func TestOrphanCleanupKeepsConfiguredPolicies(t *testing.T) {
	t0 := time.Date(2026, time.August, 6, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "traffic.db")
	config := &Config{
		Enabled: true, StorePath: path, CheckpointInterval: time.Hour, MaxStoreSize: DefaultStoreLimit,
		Reports: ReportsConfig{
			Enabled: true, HourlyRetention: DefaultHourlyRetention, DailyRetention: DefaultDailyRetention,
			MonthlyRetention: DefaultMonthlyRetention, OrphanRetention: 24 * time.Hour,
		},
		Policies: []Policy{
			{ID: "global", Kind: PolicyGlobal, Enabled: true},
			{ID: "phone", Kind: PolicyDevice, Enabled: true, SourceCIDRs: []netip.Prefix{netip.MustParsePrefix("192.0.2.9/32")}},
		},
	}
	manager := NewManager()
	now := t0
	manager.now = func() time.Time { return now }
	require.NoError(t, manager.Configure(config))
	require.NoError(t, manager.stopFlusher())

	deviceSession := manager.Open(Flow{SourceIP: netip.MustParseAddr("192.0.2.9")})
	require.NotNil(t, deviceSession)
	deviceSession.Record(Upload, 4096)
	deviceSession.Close()
	deviceState := manager.states["phone"]
	require.NotNil(t, deviceState)
	require.Equal(t, uint64(1), deviceState.Generation)

	// Flush path (rollupAndPruneLocked): the configured device policy is idle
	// and its LastSeen is older than OrphanRetention.
	now = t0.Add(48 * time.Hour)
	globalSession := manager.Open(Flow{})
	require.NotNil(t, globalSession)
	globalSession.Record(Upload, 1)
	globalSession.Close()
	require.NoError(t, manager.Flush())
	require.Same(t, deviceState, manager.states["phone"])
	require.Equal(t, int64(4096), deviceState.Counters.UploadBytes)

	// The flushed state must still be persisted for a cold start.
	require.NoError(t, manager.Close())
	restoredNow := now
	restored := NewManager()
	restored.now = func() time.Time { return restoredNow }
	require.NoError(t, restored.Configure(config))
	defer restored.Close()
	restoredState := restored.states["phone"]
	require.NotNil(t, restoredState)
	require.Equal(t, uint64(1), restoredState.Generation)
	require.Equal(t, int64(4096), restoredState.Counters.UploadBytes)

	// Configure path (cleanupStagedOrphans): a configured state whose persisted
	// LastSeen predates the retention is reused, not dropped mid-reload.
	staleNow := restoredNow.Add(48 * time.Hour)
	restoredNow = staleNow
	restoredState.mu.Lock()
	restoredState.LastSeen = staleNow.Add(-48 * time.Hour).Unix()
	restoredState.mu.Unlock()
	require.NoError(t, restored.Configure(config))
	require.NoError(t, restored.Flush())
	require.Same(t, restoredState, restored.states["phone"])
	require.Equal(t, int64(4096), restored.states["phone"].Counters.UploadBytes)

	// A policy removed from the configuration still expires when idle.
	restoredState.mu.Lock()
	restoredState.LastSeen = staleNow.Add(-48 * time.Hour).Unix()
	restoredState.mu.Unlock()
	withoutDevice := config.Clone()
	withoutDevice.Policies = withoutDevice.Policies[:1]
	require.NoError(t, restored.Configure(withoutDevice))
	_, exists := restored.states["phone"]
	require.False(t, exists)
}

func TestPortalURLTruncatesMatchedPolicyIDs(t *testing.T) {
	config := &Config{
		Enabled: true, StorePath: filepath.Join(t.TempDir(), "traffic.db"), CheckpointInterval: time.Hour, MaxStoreSize: DefaultStoreLimit,
		Portal: PortalConfig{Listen: "127.0.0.1:0"},
		Reports: ReportsConfig{
			Enabled: true, HourlyRetention: DefaultHourlyRetention, DailyRetention: DefaultDailyRetention,
			MonthlyRetention: DefaultMonthlyRetention, OrphanRetention: DefaultOrphanRetention,
		},
	}
	quota := QuotaConfig{TotalBytes: 1, Window: time.Hour, OverageUploadBPS: 64_000, OverageDownloadBPS: 256_000, Portal: true}
	config.Policies = append(config.Policies, Policy{ID: "global", Kind: PolicyGlobal, Enabled: true, Quota: quota})
	for i := 0; i < maxPortalPolicyIDs; i++ {
		config.Policies = append(config.Policies, Policy{
			ID: fmt.Sprintf("device-%d", i), Kind: PolicyDevice, Enabled: true,
			SourceCIDRs: []netip.Prefix{netip.MustParsePrefix("192.0.2.9/32")}, Quota: quota,
		})
	}
	manager := NewManager()
	require.NoError(t, manager.Configure(config))
	defer manager.Close()

	session := manager.Open(Flow{SourceIP: netip.MustParseAddr("192.0.2.9")})
	require.NotNil(t, session)
	defer session.Close()
	require.Len(t, session.binding.Load().policies, maxPortalPolicyIDs+1)
	session.Record(Upload, 1)

	portalURL := session.PortalURL()
	require.NotEmpty(t, portalURL)
	parsed, err := url.Parse(portalURL)
	require.NoError(t, err)
	ids, ok := manager.validatePortalToken(parsed.Query())
	require.True(t, ok, "emitted portal URL must validate")
	require.Len(t, ids, maxPortalPolicyIDs)

	response, err := http.Get(portalURL)
	require.NoError(t, err)
	response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)

	// The validator bound is unchanged: an externally signed 9-ID token is
	// still rejected, so URL length stays bounded by the shared constant.
	oversized := make([]string, 0, maxPortalPolicyIDs+1)
	for i := 0; i <= maxPortalPolicyIDs; i++ {
		oversized = append(oversized, fmt.Sprintf("device-%d", i))
	}
	rejectedURL, err := url.Parse(manager.signedPortalURL(oversized, manager.now().Add(5*time.Minute)))
	require.NoError(t, err)
	_, ok = manager.validatePortalToken(rejectedURL.Query())
	require.False(t, ok)
}

func TestReloadDoesNotRecountReportConnections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "traffic.db")
	manager := NewManager()
	now := time.Date(2026, time.August, 6, 12, 0, 0, 0, time.UTC)
	manager.now = func() time.Time { return now }
	config := testManagerConfig(path)
	require.NoError(t, manager.Configure(config))
	defer manager.Close()

	session := manager.Open(Flow{})
	require.NotNil(t, session)
	defer session.Close()
	session.Record(Upload, 1)

	require.NoError(t, manager.Configure(config.Clone()))
	session.Record(Upload, 1)

	hourStart := now.Truncate(time.Hour)
	buckets, err := manager.Reports("global:global", "hour", hourStart, hourStart.Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, []UsageBucket{{Start: hourStart.Unix(), Counters: Counters{UploadBytes: 2, Connections: 1}}}, buckets)

	updated := config.Clone()
	updated.Policies[0].UploadBPS = 1_000_000
	require.NoError(t, manager.Configure(updated))
	session.Record(Upload, 1)

	buckets, err = manager.Reports("global:global", "hour", hourStart, hourStart.Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, []UsageBucket{{Start: hourStart.Unix(), Counters: Counters{UploadBytes: 3, Connections: 1}}}, buckets)
}

func TestSessionCountsConnectionsWhenReportsEnabledAfterOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "traffic.db")
	manager := NewManager()
	now := time.Date(2026, time.August, 6, 12, 0, 0, 0, time.UTC)
	manager.now = func() time.Time { return now }
	config := testManagerConfig(path)
	config.Reports.Enabled = false
	require.NoError(t, manager.Configure(config))
	defer manager.Close()

	session := manager.Open(Flow{})
	require.NotNil(t, session)
	defer session.Close()
	session.Record(Upload, 1)

	enabled := config.Clone()
	enabled.Reports.Enabled = true
	require.NoError(t, manager.Configure(enabled))
	session.Record(Upload, 1)

	hourStart := now.Truncate(time.Hour)
	buckets, err := manager.Reports("global:global", "hour", hourStart, hourStart.Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, []UsageBucket{{Start: hourStart.Unix(), Counters: Counters{UploadBytes: 1, Connections: 1}}}, buckets)
}

func TestPortalRejectsRequestBodyAndShutdownCompletes(t *testing.T) {
	config := testManagerConfig(filepath.Join(t.TempDir(), "traffic.db"))
	config.Portal.Listen = "127.0.0.1:0"
	manager := NewManager()
	require.NoError(t, manager.Configure(config))
	t.Cleanup(func() { _ = manager.Close() })
	service := manager.portal.Load()
	require.NotNil(t, service)

	conn, err := net.DialTimeout("tcp", service.listen.Addr().String(), 2*time.Second)
	require.NoError(t, err)
	defer conn.Close()
	_, err = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\nContent-Length: 100000\r\n\r\n")
	require.NoError(t, err)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))
	statusLine, err := bufio.NewReader(conn).ReadString('\n')
	require.NoError(t, err)
	require.Contains(t, statusLine, "400")

	// The stalled body connections must not make Close skip the final
	// checkpoint: the portal force-closes them and Close still succeeds.
	start := time.Now()
	require.NoError(t, manager.Close())
	require.Less(t, time.Since(start), 5*time.Second)
}

func TestManagerCloseDisablesManagerWhenCheckpointFails(t *testing.T) {
	manager := NewManager()
	require.NoError(t, manager.Configure(testManagerConfig(filepath.Join(t.TempDir(), "traffic.db"))))
	require.NoError(t, manager.stopFlusher())

	store := manager.store
	store.mu.Lock()
	db := store.db
	store.db = nil
	store.mu.Unlock()
	require.NoError(t, db.Close())

	err := manager.Close()
	require.ErrorIs(t, err, ErrStoreClosed)
	require.False(t, manager.Enabled())
	require.Nil(t, manager.store)
	require.Empty(t, manager.Status().Policies)
}

func TestQuotaReloadTransitionFromRefreshIsCountedOnce(t *testing.T) {
	setup := func(t *testing.T) (*Manager, time.Time, *Config, *Session) {
		t.Helper()
		manager := NewManager()
		now := time.Date(2026, time.August, 6, 12, 0, 0, 0, time.UTC)
		manager.now = func() time.Time { return now }
		config := testManagerConfig(filepath.Join(t.TempDir(), "traffic.db"))
		config.Policies[0].Quota.TotalBytes = 100
		config.Policies[0].Quota.Window = time.Hour
		require.NoError(t, manager.Configure(config))
		require.NoError(t, manager.stopFlusher())
		t.Cleanup(func() { _ = manager.Close() })
		session := manager.Open(Flow{})
		require.NotNil(t, session)
		session.Record(Upload, 50)
		require.Zero(t, manager.Status().Policies[0].Counters.ExceededEvents)
		return manager, now, config, session
	}

	t.Run("status", func(t *testing.T) {
		manager, now, config, session := setup(t)
		defer session.Close()
		lowered := config.Clone()
		lowered.Policies[0].Quota.TotalBytes = 40
		require.NoError(t, manager.Configure(lowered))

		status := manager.Status()
		require.True(t, status.Policies[0].OverQuota)
		require.Equal(t, int64(1), status.Policies[0].Counters.ExceededEvents)

		session.Record(Upload, 1)
		require.Equal(t, int64(1), manager.Status().Policies[0].Counters.ExceededEvents)

		hourStart := now.Truncate(time.Hour)
		buckets, err := manager.Reports("global:global", "hour", hourStart, hourStart.Add(time.Hour))
		require.NoError(t, err)
		require.Len(t, buckets, 1)
		require.Equal(t, int64(1), buckets[0].Counters.ExceededEvents)
	})

	t.Run("bind", func(t *testing.T) {
		manager, now, config, session := setup(t)
		defer session.Close()
		lowered := config.Clone()
		lowered.Policies[0].Quota.TotalBytes = 40
		require.NoError(t, manager.Configure(lowered))

		// Binding a new session to the lowered policy is the first refresh
		// after the reload and must count the transition and record it on the
		// session's report series.
		second := manager.Open(Flow{})
		require.NotNil(t, second)
		defer second.Close()
		state := manager.runtime.Load().policies[0].state
		require.Equal(t, int64(1), state.Counters.ExceededEvents)

		hourStart := now.Truncate(time.Hour)
		buckets, err := manager.Reports("global:global", "hour", hourStart, hourStart.Add(time.Hour))
		require.NoError(t, err)
		require.Len(t, buckets, 1)
		require.Equal(t, int64(1), buckets[0].Counters.ExceededEvents)
	})
}

func TestStoreLimitCompactsWhenNoReportSeriesCanBeDropped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "traffic.db")
	manager := NewManager()
	config := testManagerConfig(path)
	config.Reports.Enabled = false
	config.MaxStoreSize = 0
	require.NoError(t, manager.Configure(config))
	require.NoError(t, manager.stopFlusher())
	defer manager.Close()

	// Grow the bbolt file with a large incompressible policy state, then clear
	// it. Deleting the data leaves free pages behind: the live blobs fit while
	// the file stays above the limit applied below.
	state := manager.states["global"]
	require.NotNil(t, state)
	state.mu.Lock()
	state.cachedBucketValid = false
	x := uint64(1)
	next := func() int64 {
		x = x*6364136223846793005 + 1442695040888963407
		return int64(x >> 2)
	}
	for i := 0; i < 2000; i++ {
		state.Buckets[next()] = Counters{UploadBytes: next(), DownloadBytes: next()}
	}
	state.dirtySeq++
	state.mu.Unlock()
	require.NoError(t, manager.Flush())

	state.mu.Lock()
	state.Buckets = make(map[int64]Counters)
	state.Counters = Counters{}
	state.rolling = Counters{}
	state.nextCutoff = 0
	state.dirtySeq++
	state.mu.Unlock()
	require.NoError(t, manager.Flush())

	grown := manager.store.Size()
	require.Greater(t, grown, int64(0))

	limit := grown - 1
	manager.mu.Lock()
	manager.store.maxSize = limit
	manager.mu.Unlock()
	manager.runtime.Load().config.MaxStoreSize = limit

	session := manager.Open(Flow{})
	require.NotNil(t, session)
	session.Record(Upload, 1)
	session.Close()

	require.NoError(t, manager.Flush(), "compaction must bring the fragmented store under the limit")
	require.LessOrEqual(t, manager.store.Size(), limit)
	require.Less(t, manager.store.Size(), grown)

	// If the compacted file still exceeds the limit and no report series can
	// be dropped, the limit error must surface instead of looping forever.
	manager.mu.Lock()
	manager.store.maxSize = 1024
	manager.mu.Unlock()
	manager.runtime.Load().config.MaxStoreSize = 1024
	session = manager.Open(Flow{})
	require.NotNil(t, session)
	session.Record(Upload, 1)
	session.Close()
	require.ErrorIs(t, manager.Flush(), ErrStoreLimit)
}

func TestOpenStoreRecoversMissingPrimaryFromNewestSideCopy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "traffic.db")
	writeStore := func(target string, upload int64) {
		t.Helper()
		store, err := OpenStore(target, DefaultStoreLimit)
		require.NoError(t, err)
		state := &policyState{ID: "global", Identity: "x", Generation: 1, Counters: Counters{UploadBytes: upload}, Buckets: map[int64]Counters{}, dirtySeq: 1}
		require.NoError(t, store.Save(map[string]*policyState{"global": state}, map[string]*reportSeries{}, upload))
		require.NoError(t, store.Close())
	}
	writeStore(path, 7)

	// A crash between Compact's two renames leaves the primary missing with
	// .precompact and .compact present; the newest valid copy must win.
	require.NoError(t, os.Rename(path, path+".precompact"))
	other := filepath.Join(dir, "other.db")
	writeStore(other, 9)
	require.NoError(t, copyStoreFile(other, path+".compact"))
	oldTime := time.Now().Add(-time.Hour)
	newTime := time.Now()
	require.NoError(t, os.Chtimes(path+".precompact", oldTime, oldTime))
	require.NoError(t, os.Chtimes(path+".compact", newTime, newTime))

	store, err := OpenStore(path, DefaultStoreLimit)
	require.NoError(t, err)
	states, _, _, err := store.Load()
	require.NoError(t, err)
	require.Equal(t, int64(9), states["global"].Counters.UploadBytes)
	require.NoError(t, store.Close())

	// Only the previous primary survives: restore it as well.
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Remove(path+".compact"))
	store, err = OpenStore(path, DefaultStoreLimit)
	require.NoError(t, err)
	states, _, _, err = store.Load()
	require.NoError(t, err)
	require.Equal(t, int64(7), states["global"].Counters.UploadBytes)
	require.NoError(t, store.Close())

	// A missing primary with only invalid side copies must fail closed instead
	// of silently opening a brand-new empty database.
	require.NoError(t, os.Remove(path))
	for _, suffix := range []string{".precompact", ".compact", ".bak", ".bak.old"} {
		require.NoError(t, os.RemoveAll(path+suffix))
	}
	require.NoError(t, os.WriteFile(path+".precompact", []byte("not a database"), 0o600))
	_, err = OpenStore(path, DefaultStoreLimit)
	require.Error(t, err)
	_, statErr := os.Lstat(path)
	require.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestStoreCompactAndClosedStoreGuards(t *testing.T) {
	path := filepath.Join(t.TempDir(), "traffic.db")
	store, err := OpenStore(path, DefaultStoreLimit)
	require.NoError(t, err)
	state := &policyState{ID: "global", Identity: "x", Generation: 1, Buckets: map[int64]Counters{}, dirtySeq: 1}
	require.NoError(t, store.Save(map[string]*policyState{"global": state}, map[string]*reportSeries{}, 5))
	require.NoError(t, store.Compact())
	loaded, _, checkpoint, err := store.Load()
	require.NoError(t, err)
	require.Equal(t, int64(5), checkpoint)
	require.Equal(t, "global", loaded["global"].ID)

	store.backupWG.Wait()
	store.mu.Lock()
	db := store.db
	store.db = nil
	store.mu.Unlock()
	require.NoError(t, db.Close())

	require.ErrorIs(t, store.Save(map[string]*policyState{}, map[string]*reportSeries{}, 6), ErrStoreClosed)
	_, _, _, err = store.Load()
	require.ErrorIs(t, err, ErrStoreClosed)
	require.ErrorIs(t, store.Backup(path+".explicit"), ErrStoreClosed)
	require.ErrorIs(t, store.Compact(), ErrStoreClosed)
	require.NoError(t, store.Close())
}

func TestConcurrentOpenDuringConfigureCountsConnectionsOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "traffic.db")
	manager := NewManager()
	now := time.Date(2026, time.August, 6, 12, 0, 0, 0, time.UTC)
	manager.now = func() time.Time { return now }
	config := testManagerConfig(path)
	config.Policies = []Policy{{ID: "global", Kind: PolicyGlobal, Enabled: true}}
	require.NoError(t, manager.Configure(config))
	defer manager.Close()

	const openings = 200
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < openings; i++ {
			session := manager.Open(Flow{})
			if session == nil {
				t.Errorf("open %d returned nil session", i)
				return
			}
			session.Record(Upload, 1)
			session.Close()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 60; i++ {
			updated := config.Clone()
			updated.Policies[0].UploadBPS = int64(8_000 + i)
			if err := manager.Configure(updated); err != nil {
				t.Errorf("configure %d: %v", i, err)
				return
			}
		}
	}()
	wg.Wait()

	hourStart := now.Truncate(time.Hour)
	buckets, err := manager.Reports("global:global", "hour", hourStart, hourStart.Add(time.Hour))
	require.NoError(t, err)
	var connections int64
	for _, bucket := range buckets {
		connections += bucket.Counters.Connections
	}
	require.Equal(t, int64(openings), connections)

	// A stale runtime must not write connection counts into the new map.
	stale := manager.runtime.Load()
	updated := config.Clone()
	updated.Policies[0].UploadBPS = 1_000_000
	require.NoError(t, manager.Configure(updated))
	require.False(t, manager.recordReportConnections(stale, []string{"stale:orphan"}, 1))
	manager.reportsMu.RLock()
	_, orphaned := manager.reports["stale:orphan"]
	manager.reportsMu.RUnlock()
	require.False(t, orphaned)
}
