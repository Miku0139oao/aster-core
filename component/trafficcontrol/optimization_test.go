package trafficcontrol

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRuntimeRecordGateDrainsAndRejectsLateRecords(t *testing.T) {
	runtime := &runtimeState{}
	require.True(t, runtime.enterRecord(3))
	done := make(chan struct{})
	go func() {
		runtime.retireRecords()
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("retireRecords returned with an active record")
	case <-time.After(20 * time.Millisecond):
	}
	require.False(t, runtime.enterRecord(5), "retired runtime accepted a new record")
	runtime.leaveRecord(3)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("retireRecords did not drain after leaveRecord")
	}
}

func TestAllowPacketSinglePolicyDoesNotConsumeRejectedTokens(t *testing.T) {
	manager := NewManager()
	now := time.Date(2026, time.August, 6, 12, 0, 0, 0, time.UTC)
	manager.now = func() time.Time { return now }
	policy := newRuntimePolicy(Policy{ID: "single", Kind: PolicyGlobal, Enabled: true, UploadBPS: 8_000}, &policyState{})
	runtime := &runtimeState{config: &Config{Enabled: true}, policies: []*runtimePolicy{policy}}
	manager.runtime.Store(runtime)
	binding := &sessionBinding{runtime: runtime, policies: runtime.policies}
	binding.initFlags()
	session := &Session{manager: manager}
	session.binding.Store(binding)

	require.True(t, session.AllowPacket(Upload, 1500), "one datagram fits the burst")
	if !policy.upload.AllowN(now, policy.upload.Burst()-1500) {
		t.Fatal("failed to prepare exhausted limiter")
	}
	before := policy.upload.TokensAt(now)
	require.False(t, session.AllowPacket(Upload, 1500), "exhausted single limiter must reject")
	require.Equal(t, before, policy.upload.TokensAt(now), "rejected packet consumed tokens")
}

func TestBindingReportCacheResolvesDetachedSeries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "traffic.db")
	manager := NewManager()
	require.NoError(t, manager.Configure(testManagerConfig(path)))
	require.NoError(t, manager.stopFlusher())
	defer manager.Close()

	session := manager.Open(Flow{})
	require.NotNil(t, session)
	defer session.Close()
	session.Record(Upload, 10)

	binding := session.binding.Load()
	require.Len(t, binding.reportSeriesCache, 1)
	cached := binding.reportSeriesCache[0].Load()
	require.NotNil(t, cached)
	manager.reportsMu.RLock()
	require.Same(t, cached, manager.reports["global:global"])
	manager.reportsMu.RUnlock()

	session.Record(Download, 5)
	require.Same(t, cached, binding.reportSeriesCache[0].Load(), "live series pointer should stay cached")

	// Simulate eviction/trim removing the series: the cached entry must notice
	// detach and recreate the live series instead of silently writing nowhere.
	require.True(t, manager.dropOldestReportSeries())
	require.True(t, cached.detached)
	session.Record(Upload, 7)

	hourStart := manager.now().Truncate(time.Hour)
	buckets, err := manager.Reports("global:global", "hour", hourStart, hourStart.Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, buckets, 1)
	require.Equal(t, int64(7), buckets[0].Counters.UploadBytes)
	require.Equal(t, int64(0), buckets[0].Counters.DownloadBytes)
}

func TestStatusDoesNotBlockOnManagerMutex(t *testing.T) {
	manager := NewManager()
	require.NoError(t, manager.Configure(testManagerConfig(filepath.Join(t.TempDir(), "traffic.db"))))
	require.NoError(t, manager.stopFlusher())
	defer manager.Close()

	manager.mu.Lock()
	result := make(chan Status, 1)
	go func() {
		result <- manager.Status()
	}()
	select {
	case status := <-result:
		require.True(t, status.Enabled)
		require.Len(t, status.Policies, 4)
	case <-time.After(time.Second):
		manager.mu.Unlock()
		t.Fatal("Status blocked on manager mutex")
	}
	manager.mu.Unlock()
}

func TestStoreCachedMetricsTrackIncrementalSaves(t *testing.T) {
	path := filepath.Join(t.TempDir(), "traffic.db")
	store, err := OpenStore(path, DefaultStoreLimit)
	require.NoError(t, err)

	policyA := &policyState{
		ID: "a", Identity: "x", Generation: 1,
		Counters: Counters{UploadBytes: 5},
		Buckets:  map[int64]Counters{1: {UploadBytes: 5}},
		dirtySeq: 1,
	}
	report1 := &reportSeries{
		Key: "r1", Updated: 1,
		Hourly:   map[int64]Counters{1: {UploadBytes: 7}},
		Daily:    map[int64]Counters{},
		Monthly:  map[int64]Counters{},
		Rolled:   map[int64]bool{},
		dirtySeq: 1,
	}
	states := map[string]*policyState{"a": policyA}
	reports := map[string]*reportSeries{"r1": report1}
	require.NoError(t, store.Save(states, reports, 1))

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, info.Size(), store.Size())
	require.Positive(t, store.UncompressedBytes())

	// Grow, delete and add entries; uncompressed bytes must still match a
	// fresh index built from the committed blobs.
	policyA.mu.Lock()
	policyA.Counters.UploadBytes = 4096
	policyA.Buckets[1] = Counters{UploadBytes: 4096}
	policyA.dirtySeq++
	policyA.mu.Unlock()
	report2 := &reportSeries{
		Key: "r2", Updated: 2,
		Hourly:   map[int64]Counters{2: {DownloadBytes: 8}},
		Daily:    map[int64]Counters{},
		Monthly:  map[int64]Counters{},
		Rolled:   map[int64]bool{},
		dirtySeq: 1,
	}
	reports = map[string]*reportSeries{"r2": report2}
	require.NoError(t, store.Save(states, reports, 2))
	require.Equal(t, store.Size(), mustStatSize(t, path))
	uncompressed := store.UncompressedBytes()
	require.NotEqual(t, 0, uncompressed)

	// Close waits for the periodic first-save backup triggered asynchronously.
	require.NoError(t, store.Close())
	require.FileExists(t, path+".bak")

	reopened, err := OpenStore(path, DefaultStoreLimit)
	require.NoError(t, err)
	defer reopened.Close()
	require.Equal(t, uncompressed, reopened.UncompressedBytes(), "incremental index disagreed with reopened index")
	require.Equal(t, mustStatSize(t, path), reopened.Size())
	loadedStates, loadedReports, checkpoint, err := reopened.Load()
	require.NoError(t, err)
	require.Equal(t, int64(2), checkpoint)
	require.Equal(t, int64(4096), loadedStates["a"].Counters.UploadBytes)
	require.Contains(t, loadedReports, "r2")
	require.NotContains(t, loadedReports, "r1")
}

func mustStatSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info.Size()
}

func TestPolicyBucketCachePersistsOnCheckpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "traffic.db")
	manager := NewManager()
	now := time.Date(2026, time.August, 6, 12, 0, 0, 0, time.UTC)
	manager.now = func() time.Time { return now }
	config := testManagerConfig(path)
	config.Policies[0].Quota.Window = time.Hour
	require.NoError(t, manager.Configure(config))
	require.NoError(t, manager.stopFlusher())
	defer manager.Close()

	session := manager.Open(Flow{})
	require.NotNil(t, session)
	session.Record(Upload, 60)
	session.Record(Download, 25)
	require.NoError(t, manager.Flush())

	states, _, _, err := manager.store.Load()
	require.NoError(t, err)
	state := states["global"]
	require.NotNil(t, state)
	require.Equal(t, int64(85), sumBuckets(state.Buckets).TotalBytes())
}

func TestQuotaOnlyWaitAndAllowAvoidLimiterWork(t *testing.T) {
	manager := NewManager()
	now := time.Date(2026, time.August, 6, 12, 0, 0, 0, time.UTC)
	manager.now = func() time.Time { return now }
	state := &policyState{Buckets: make(map[int64]Counters)}
	policy := newRuntimePolicy(Policy{
		ID: "quota", Kind: PolicyGlobal, Enabled: true,
		Quota: QuotaConfig{TotalBytes: 100, Window: time.Hour},
	}, state)
	runtime := &runtimeState{config: &Config{Enabled: true}, policies: []*runtimePolicy{policy}}
	manager.runtime.Store(runtime)
	binding := &sessionBinding{runtime: runtime, policies: runtime.policies}
	binding.initFlags()
	require.True(t, binding.flagsReady)
	require.Zero(t, binding.limiterMask)
	require.True(t, binding.hasQuota)
	session := &Session{manager: manager}
	session.binding.Store(binding)

	require.NoError(t, session.Wait(context.Background(), Upload, 1500))
	require.True(t, session.AllowPacket(Upload, 1500))
}

func TestQuotaPruneInvalidatesCachedBucketBeforeNextRecord(t *testing.T) {
	manager := NewManager()
	now := time.Date(2026, time.August, 6, 12, 0, 0, 0, time.UTC)
	manager.now = func() time.Time { return now }
	policy := newRuntimePolicy(Policy{
		ID: "q", Kind: PolicyGlobal, Enabled: true,
		Quota: QuotaConfig{TotalBytes: 100, Window: time.Hour},
	}, &policyState{})
	policy.record(Upload, 90, time.Date(2026, time.August, 6, 12, 0, 0, 0, time.UTC))

	// Move past the rolling window so refreshQuota prunes the 12:00 bucket
	// that is still held in the cached-bucket fields.
	now = time.Date(2026, time.August, 6, 13, 1, 30, 0, time.UTC)
	policy.refreshQuota(now)
	policy.state.mu.Lock()
	require.Zero(t, policy.state.rolling.UploadBytes, "pruned bucket must leave rolling at zero")
	policy.state.mu.Unlock()
	require.False(t, policy.state.OverQuota.Load())

	// A record in a later bucket must not flush/subtract the deleted bucket a
	// second time (which previously yielded rolling=-70 for 20 new bytes).
	now = time.Date(2026, time.August, 6, 13, 5, 0, 0, time.UTC)
	policy.record(Upload, 20, now)
	policy.state.mu.Lock()
	require.Equal(t, int64(20), policy.state.rolling.UploadBytes)
	_, oldBucket := policy.state.Buckets[time.Date(2026, time.August, 6, 12, 0, 0, 0, time.UTC).Unix()]
	require.False(t, oldBucket, "pruned bucket was resurrected by the cache flush")
	policy.state.mu.Unlock()
	require.False(t, policy.state.OverQuota.Load())

	policy.record(Upload, 150, now)
	policy.state.mu.Lock()
	require.Equal(t, int64(170), policy.state.rolling.UploadBytes)
	policy.state.mu.Unlock()
	require.True(t, policy.state.OverQuota.Load(), "quota must trigger after the pruned window roll-forward")
}

func TestReportEvictionSkipsSeriesUpdatedAfterScan(t *testing.T) {
	manager := NewManager()
	oldSeries := &reportSeries{Key: "old", Updated: 10, Hourly: map[int64]Counters{}, Daily: map[int64]Counters{}, Monthly: map[int64]Counters{}, Rolled: map[int64]bool{}}
	newerSeries := &reportSeries{Key: "newer", Updated: 15, Hourly: map[int64]Counters{}, Daily: map[int64]Counters{}, Monthly: map[int64]Counters{}, Rolled: map[int64]bool{}}
	manager.reports = map[string]*reportSeries{"old": oldSeries, "newer": newerSeries}

	candidates := manager.reportSeriesCandidatesLocked()
	require.Len(t, candidates, 2)
	require.Equal(t, "old", candidates[0].key)

	// Simulate a cached report writer updating the scanned oldest candidate
	// after the scan but before the evictor detaches it.
	oldSeries.mu.Lock()
	oldSeries.Hourly[1] = Counters{UploadBytes: 7}
	oldSeries.Updated = 20
	oldSeries.dirtySeq++
	oldSeries.mu.Unlock()

	require.False(t, manager.detachScannedReportSeriesLocked(candidates[0]), "stale candidate must not be detached")
	require.Contains(t, manager.reports, "old")

	require.True(t, manager.evictOldestReportSeriesLocked())
	require.Contains(t, manager.reports, "old", "freshly updated series must survive eviction")
	require.NotContains(t, manager.reports, "newer")
}
