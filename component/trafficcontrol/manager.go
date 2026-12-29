package trafficcontrol

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/aster-core/log"

	"golang.org/x/time/rate"
)

var Default = NewManager()

var (
	ErrRevisionConflict = errors.New("traffic-control revision conflict")
	ErrPolicyNotFound   = errors.New("traffic-control policy not found")
)

type Direction string

const (
	Upload   Direction = "upload"
	Download Direction = "download"
)

type Counters struct {
	UploadBytes    int64 `json:"upload_bytes"`
	DownloadBytes  int64 `json:"download_bytes"`
	Connections    int64 `json:"connections"`
	ExceededEvents int64 `json:"exceeded_events"`
}

func (c *Counters) add(direction Direction, bytes int64) {
	if direction == Upload {
		c.UploadBytes += bytes
	} else {
		c.DownloadBytes += bytes
	}
}

func (c Counters) TotalBytes() int64 { return c.UploadBytes + c.DownloadBytes }

type UsageBucket struct {
	Start    int64    `json:"start"`
	Counters Counters `json:"counters"`
}

type PolicyStatus struct {
	Policy      Policy   `json:"policy"`
	Counters    Counters `json:"counters"`
	Rolling     Counters `json:"rolling"`
	Active      int64    `json:"active_connections"`
	OverQuota   bool     `json:"over_quota"`
	LastUpdated int64    `json:"last_updated"`
	LastReset   int64    `json:"last_reset"`
	Generation  uint64   `json:"generation"`
}

type Status struct {
	Enabled           bool           `json:"enabled"`
	Revision          uint64         `json:"revision"`
	LastCheckpoint    int64          `json:"last_checkpoint"`
	StoreBytes        int64          `json:"store_bytes"`
	UncompressedBytes int64          `json:"uncompressed_bytes"`
	Policies          []PolicyStatus `json:"policies"`
}

type policyState struct {
	mu          sync.Mutex
	ID          string
	Identity    string
	Generation  uint64
	Counters    Counters
	Buckets     map[int64]Counters
	rolling     Counters
	bucketStart int64
	nextCutoff  int64
	OverQuota   atomic.Bool
	Active      atomic.Int64
	LastUpdated int64
	LastReset   int64
	LastSeen    int64
	// dirtySeq is bumped on every persisted-field mutation; Store.Save only
	// encodes/saves entries whose dirtySeq is non-zero. Guarded by mu.
	dirtySeq uint64
	// The current quota bucket is cached outside the persisted map while the
	// policy mutex is held; flushPolicyBucketCache writes it back before prune,
	// reconfiguration, or persistence.
	cachedBucketValid bool
	cachedBucketStart int64
	cachedBucket      Counters
}

type runtimePolicy struct {
	spec            Policy
	state           *policyState
	upload          *rate.Limiter
	download        *rate.Limiter
	overageUpload   *rate.Limiter
	overageDownload *rate.Limiter
	bucketWidthSecs int64
	// dimension, self, and singletonKeys are immutable after construction.
	// bindSession may share them with a singleton match; never append.
	dimension     string
	self          []*runtimePolicy
	singletonKeys []string
}

type runtimeState struct {
	config     *Config
	policies   []*runtimePolicy
	generation uint64
	// Records are tracked in cache-line padded shards instead of one shared
	// RWMutex reader counter, so concurrent sessions on different cores do not
	// bounce the same cache line on every packet. retireRecords closes
	// admission and waits for in-flight records before a configure/close swap.
	recordSlots [recordGateShards]recordGateSlot
	retired     atomic.Bool
}

const recordGateShards = 16

type recordGateSlot struct {
	active atomic.Int64
	_      [56]byte
}

func (r *runtimeState) recordSlot(shard uint32) *recordGateSlot {
	return &r.recordSlots[shard&(recordGateShards-1)]
}

func (r *runtimeState) enterRecord(shard uint32) bool {
	slot := r.recordSlot(shard)
	slot.active.Add(1)
	if r.retired.Load() {
		slot.active.Add(-1)
		return false
	}
	return true
}

func (r *runtimeState) leaveRecord(shard uint32) {
	r.recordSlot(shard).active.Add(-1)
}

// retireRecords stops new records from entering and waits until in-flight
// records finish. Callers that abort after retiring must call resumeRecords.
func (r *runtimeState) retireRecords() {
	r.retired.Store(true)
	for i := range r.recordSlots {
		for r.recordSlots[i].active.Load() != 0 {
			goruntime.Gosched()
		}
	}
}

func (r *runtimeState) resumeRecords() {
	r.retired.Store(false)
}

type reportSeries struct {
	mu      sync.Mutex
	Key     string
	Updated int64
	Hourly  map[int64]Counters
	Daily   map[int64]Counters
	Monthly map[int64]Counters
	Rolled  map[int64]bool
	// dirtySeq is bumped on every persisted-field mutation; guarded by mu.
	dirtySeq uint64
	// detached is set under mu when the series is removed from Manager.reports.
	// Bindings cache series pointers; a detached series is never written again
	// and the record path resolves (or recreates) the live series instead.
	detached bool
}

type Manager struct {
	configureMu    sync.Mutex
	mu             sync.Mutex
	flusherMu      sync.Mutex
	runtime        atomic.Pointer[runtimeState]
	states         map[string]*policyState
	reportsMu      sync.RWMutex
	reports        map[string]*reportSeries
	store          *Store
	revision       atomic.Uint64
	lastCheckpoint atomic.Int64
	dirty          atomic.Bool
	flushWake      atomic.Pointer[chan struct{}]
	flushStop      chan struct{}
	flushDone      chan struct{}
	now            func() time.Time
	portal         atomic.Pointer[portalService]
	// Cached store metrics let Status/portal stay lock-free while a checkpoint
	// or compaction owns m.mu/store.mu.
	storeBytes        atomic.Int64
	storeUncompressed atomic.Int64
	nextSessionShard  atomic.Uint32
}

func NewManager() *Manager {
	m := &Manager{states: make(map[string]*policyState), reports: make(map[string]*reportSeries), now: time.Now}
	m.runtime.Store(&runtimeState{})
	return m
}

func (m *Manager) Configure(config *Config) error {
	m.configureMu.Lock()
	defer m.configureMu.Unlock()
	return m.configure(config)
}

// ConfigureAtRevision applies config only when expected is still the active
// revision. It keeps the optimistic-lock check and the lifecycle transition
// in one critical section so concurrent controller updates cannot both win.
func (m *Manager) ConfigureAtRevision(config *Config, expected uint64) error {
	m.configureMu.Lock()
	defer m.configureMu.Unlock()
	if m.revision.Load() != expected {
		return ErrRevisionConflict
	}
	return m.configure(config)
}

type stagedConfiguration struct {
	config      *Config
	runtime     *runtimeState
	states      map[string]*policyState
	reports     map[string]*reportSeries
	store       *Store
	checkpoint  int64
	reuseStore  bool
	portal      *portalService
	reusePortal bool
	touched     []*policyState
}

func clonePolicyStateMap(source map[string]*policyState) map[string]*policyState {
	result := make(map[string]*policyState, len(source))
	for key, state := range source {
		result[key] = state
	}
	return result
}

func cloneReportMap(source map[string]*reportSeries) map[string]*reportSeries {
	result := make(map[string]*reportSeries, len(source))
	for key, series := range source {
		result[key] = series
	}
	return result
}

func limitStagedReports(reports map[string]*reportSeries) {
	if len(reports) <= maxReportSeries {
		return
	}
	type candidate struct {
		key     string
		updated int64
	}
	candidates := make([]candidate, 0, len(reports))
	for key, series := range reports {
		series.mu.Lock()
		updated := series.Updated
		series.mu.Unlock()
		candidates = append(candidates, candidate{key: key, updated: updated})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].updated == candidates[j].updated {
			return candidates[i].key < candidates[j].key
		}
		return candidates[i].updated < candidates[j].updated
	})
	for _, candidate := range candidates[:len(candidates)-maxReportSeries] {
		delete(reports, candidate.key)
	}
}

// configuredPolicyIDs returns the policy IDs the active configuration owns.
// Orphan cleanup must skip them: a configured-but-idle policy keeps its
// counters, generation and rolling quota buckets regardless of LastSeen.
func configuredPolicyIDs(policies []*runtimePolicy) map[string]struct{} {
	ids := make(map[string]struct{}, len(policies))
	for _, policy := range policies {
		ids[policy.spec.ID] = struct{}{}
	}
	return ids
}

func cleanupStagedOrphans(states map[string]*policyState, retention time.Duration, now int64, keep map[string]struct{}) {
	cutoff := now - int64(retention.Seconds())
	for id, state := range states {
		if _, configured := keep[id]; configured {
			continue
		}
		state.mu.Lock()
		lastSeen := state.LastSeen
		active := state.Active.Load()
		state.mu.Unlock()
		if active == 0 && lastSeen > 0 && lastSeen < cutoff {
			delete(states, id)
		}
	}
}

func (m *Manager) prepareConfiguration(config *Config) (*stagedConfiguration, error) {
	stage := &stagedConfiguration{
		runtime: &runtimeState{},
		states:  make(map[string]*policyState),
		reports: make(map[string]*reportSeries),
	}
	if config == nil || !config.Enabled {
		return stage, nil
	}
	config = config.Clone()
	stage.config = config
	stage.runtime.config = config

	m.mu.Lock()
	currentStore := m.store
	if currentStore != nil && filepath.Clean(currentStore.path) == filepath.Clean(config.StorePath) {
		if config.MaxStoreSize > 0 && currentStore.Size() > config.MaxStoreSize {
			m.mu.Unlock()
			return nil, fmt.Errorf("open traffic-control store: %w", ErrStoreLimit)
		}
		stage.store = currentStore
		stage.reuseStore = true
		stage.states = clonePolicyStateMap(m.states)
		m.reportsMu.RLock()
		stage.reports = cloneReportMap(m.reports)
		m.reportsMu.RUnlock()
		stage.checkpoint = m.lastCheckpoint.Load()
	}
	m.mu.Unlock()

	if !stage.reuseStore {
		store, err := OpenStore(config.StorePath, config.MaxStoreSize)
		if err != nil {
			return nil, fmt.Errorf("open traffic-control store: %w", err)
		}
		states, reports, checkpoint, err := store.Load()
		if err != nil {
			_ = store.Close()
			return nil, fmt.Errorf("load traffic-control store: %w", err)
		}
		stage.store, stage.states, stage.reports, stage.checkpoint = store, states, reports, checkpoint
	}

	limitStagedReports(stage.reports)
	now := m.now().Unix()
	stage.runtime.policies = make([]*runtimePolicy, 0, len(config.Policies))
	for _, spec := range config.Policies {
		identity := policyIdentity(spec)
		state := stage.states[spec.ID]
		if state == nil {
			state = &policyState{ID: spec.ID, Identity: identity, Generation: 1, Buckets: make(map[int64]Counters), LastReset: now, dirtySeq: 1}
			stage.states[spec.ID] = state
		} else if state.Identity != identity {
			state.mu.Lock()
			generation := state.Generation + 1
			state.mu.Unlock()
			state = &policyState{ID: spec.ID, Identity: identity, Generation: generation, Buckets: make(map[int64]Counters), LastReset: now, dirtySeq: 1}
			stage.states[spec.ID] = state
		}
		stage.touched = append(stage.touched, state)
		stage.runtime.policies = append(stage.runtime.policies, newRuntimePolicy(spec, state))
	}
	cleanupStagedOrphans(stage.states, config.Reports.OrphanRetention, now, configuredPolicyIDs(stage.runtime.policies))
	pruneStagedOrphanReportSeries(stage.reports, config.Reports.OrphanRetention, now, stage.runtime.policies)

	currentPortal := m.portal.Load()
	if currentPortal != nil && strings.TrimSpace(currentPortal.requestedListen()) == strings.TrimSpace(config.Portal.Listen) {
		stage.portal = currentPortal
		stage.reusePortal = true
	} else if currentPortal == nil && strings.TrimSpace(config.Portal.Listen) == "" {
		stage.reusePortal = true
	} else {
		portal, err := m.preparePortal(config.Portal)
		if err != nil {
			if !stage.reuseStore {
				_ = stage.store.Close()
			}
			return nil, fmt.Errorf("start traffic-control portal: %w", err)
		}
		stage.portal = portal
	}
	return stage, nil
}

func (stage *stagedConfiguration) dispose() {
	if stage == nil {
		return
	}
	if !stage.reusePortal {
		_ = closePortalService(stage.portal)
	}
	if !stage.reuseStore && stage.store != nil {
		_ = stage.store.Close()
	}
}

func (m *Manager) configure(config *Config) error {
	// A semantically identical reconfigure (the executor calls Configure on
	// every ApplyConfig) would otherwise rewrite the whole store for nothing.
	// Still bump the revision so optimistic ConfigureAtRevision callers observe
	// a completed update.
	if oldRuntime := m.runtime.Load(); configsEquivalent(oldRuntime.config, config) {
		m.revision.Add(1)
		return nil
	}
	stage, err := m.prepareConfiguration(config)
	if err != nil {
		return err
	}
	oldRuntime := m.runtime.Load()
	oldInterval := time.Duration(0)
	if oldRuntime.config != nil {
		oldInterval = oldRuntime.config.CheckpointInterval
	}
	if err := m.stopFlusher(); err != nil {
		stage.dispose()
		return err
	}

	// Persist pending traffic before swapping. This does the disk I/O without
	// retiring the record gate, so active sessions are not stalled behind
	// the full store save; the gate is only closed for the pointer swap below.
	m.mu.Lock()
	flushErr := m.flushLocked()
	m.mu.Unlock()
	if flushErr != nil {
		if oldInterval > 0 {
			m.startFlusher(oldInterval)
		}
		stage.dispose()
		return flushErr
	}

	oldRuntime.retireRecords()
	m.mu.Lock()
	// Hold reportsMu for writing from the fresh snapshot below through the
	// runtime swap below. Open records connection counts into m.reports based
	// on the runtime it loaded; with this lock any concurrent Open either lands
	// in the old map before the snapshot (and is carried into the new map) or
	// observes the swapped runtime and skips its stale write.
	m.reportsMu.Lock()
	if stage.reuseStore && stage.config != nil {
		// Series created by Record after prepareConfiguration cloned the map
		// must survive the swap; re-snapshot the live map and apply the same
		// orphan/limit policy used during preparation.
		freshReports := cloneReportMap(m.reports)
		pruneStagedOrphanReportSeries(freshReports, stage.config.Reports.OrphanRetention, m.now().Unix(), stage.runtime.policies)
		limitStagedReports(freshReports)
		stage.reports = freshReports
	}
	oldStore := m.store
	oldPortal := m.portal.Load()
	m.store = stage.store
	m.syncStoreMetricsLocked()
	m.states = stage.states
	m.reports = stage.reports
	m.lastCheckpoint.Store(stage.checkpoint)
	if stage.reuseStore && stage.store != nil {
		stage.store.mu.Lock()
		stage.store.maxSize = stage.config.MaxStoreSize
		stage.store.mu.Unlock()
	}
	now := m.now().Unix()
	for _, state := range stage.touched {
		state.mu.Lock()
		if state.LastSeen != now {
			state.LastSeen = now
			state.dirtySeq++
		}
		state.mu.Unlock()
	}
	generation := m.revision.Add(1)
	stage.runtime.generation = generation
	m.runtime.Store(stage.runtime)
	m.reportsMu.Unlock()
	if stage.reusePortal {
		if stage.portal != nil && stage.config != nil {
			stage.portal.setConfig(stage.config.Portal)
		}
	} else {
		m.portal.Store(stage.portal)
	}
	m.dirty.Store(stage.config != nil)
	m.mu.Unlock()

	if !stage.reusePortal {
		m.activatePortal(stage.portal)
		_ = closePortalService(oldPortal)
	}
	if stage.config != nil {
		m.startFlusher(stage.config.CheckpointInterval)
	}
	if oldStore != nil && oldStore != stage.store {
		_ = oldStore.Close()
	}
	return nil
}

func configsEquivalent(a, b *Config) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return reflect.DeepEqual(a, b)
}

func newRuntimePolicy(spec Policy, state *policyState) *runtimePolicy {
	policy := &runtimePolicy{
		spec: spec, state: state,
		upload: newLimiter(spec.UploadBPS), download: newLimiter(spec.DownloadBPS),
		overageUpload: newLimiter(spec.Quota.OverageUploadBPS), overageDownload: newLimiter(spec.Quota.OverageDownloadBPS),
	}
	policy.dimension = string(spec.Kind) + ":" + spec.ID
	policy.self = []*runtimePolicy{policy}
	policy.singletonKeys = []string{policy.dimension}
	if spec.Quota.Window > 0 {
		policy.bucketWidthSecs = quotaBucketWidthSecs(spec.Quota.Window)
		state.mu.Lock()
		if state.Buckets == nil {
			state.Buckets = make(map[int64]Counters)
		}
		flushPolicyBucketCache(state)
		state.rolling = sumBuckets(state.Buckets)
		state.mu.Unlock()
	}
	return policy
}

func quotaBucketWidthSecs(window time.Duration) int64 {
	secs := int64(quotaBucketWidth(window) / time.Second)
	if secs < 1 {
		secs = 1
	}
	return secs
}

func newLimiter(bitsPerSecond int64) *rate.Limiter {
	if bitsPerSecond <= 0 {
		return nil
	}
	bytesPerSecond := bitsPerSecond / 8
	if bytesPerSecond < 1 {
		bytesPerSecond = 1
	}
	// UDP admission must be able to reserve one maximum-size datagram even at
	// low configured rates. The limiter still repays that burst at bytesPerSecond.
	burst := int64(64 << 10)
	return rate.NewLimiter(rate.Limit(bytesPerSecond), int(burst))
}

func (m *Manager) Enabled() bool { return m.runtime.Load().config != nil }

func (m *Manager) Config() (*Config, uint64) {
	m.configureMu.Lock()
	defer m.configureMu.Unlock()
	return m.runtime.Load().config.Clone(), m.revision.Load()
}

const (
	limiterUploadBit = uint8(1 << iota)
	limiterDownloadBit
)

type sessionBinding struct {
	runtime    *runtimeState
	policies   []*runtimePolicy
	dimensions []string
	reportKeys []string
	// reportSeriesCache caches the live *reportSeries for each report key so
	// Session.Record avoids the global reportsMu map lookup. Entries are
	// atomically resolved/replaced and validated against series.detached.
	reportSeriesCache []atomic.Pointer[reportSeries]
	// limiterMask records which directions can ever have a non-nil limiter
	// (normal or over-quota) for these policies; hasQuota records whether any
	// policy can enter the over-quota state.
	limiterMask uint8
	hasQuota    bool
	flagsReady  bool
}

func (binding *sessionBinding) initFlags() {
	binding.flagsReady = true
	for _, policy := range binding.policies {
		if policy.upload != nil || policy.overageUpload != nil {
			binding.limiterMask |= limiterUploadBit
		}
		if policy.download != nil || policy.overageDownload != nil {
			binding.limiterMask |= limiterDownloadBit
		}
		if policy.bucketWidthSecs > 0 {
			binding.hasQuota = true
		}
	}
	if len(binding.reportKeys) > 0 {
		binding.reportSeriesCache = make([]atomic.Pointer[reportSeries], len(binding.reportKeys))
	}
}

type Session struct {
	manager *Manager
	flow    Flow
	binding atomic.Pointer[sessionBinding]
	bindMu  sync.Mutex
	closed  atomic.Bool
	// gateShard spreads per-record admission counting across cache lines.
	gateShard uint32
	// countedReportKeys holds the report keys already recounted as a connection
	// for this session, guarded by bindMu. A config reload rebinds every live
	// session to a fresh runtime; only keys not seen before are new connections.
	countedReportKeys map[string]struct{}
}

func cloneFlow(flow Flow) Flow {
	flow.Chains = append([]string(nil), flow.Chains...)
	return flow
}

func (m *Manager) bindSession(runtime *runtimeState, flow Flow) *sessionBinding {
	// Always return a runtime-tagged binding, including the empty miss. Open
	// discards misses; currentBinding caches them so a live session that rebinds
	// to no-match (or disabled) does not rescan every packet.
	binding := &sessionBinding{runtime: runtime}
	if runtime == nil || runtime.config == nil {
		return binding
	}
	var (
		canonicalRule RuleSelector
		haveRule      bool
		first         *runtimePolicy
		matched       []*runtimePolicy
		crossed       bool
	)
	now := m.now()
	for _, policy := range runtime.policies {
		if !policy.spec.Enabled {
			continue
		}
		if policy.spec.Kind == PolicyRule && !haveRule {
			canonicalRule = CanonicalRule(flow.RuleType, flow.RulePayload, flow.RuleTarget)
			haveRule = true
		}
		if !policyMatches(policy.spec, flow, canonicalRule) {
			continue
		}
		if policy.refreshQuota(now) {
			crossed = true
		}
		policy.state.Active.Add(1)
		if first == nil {
			first = policy
			continue
		}
		if matched == nil {
			matched = make([]*runtimePolicy, 0, 5)
			matched = append(matched, first, policy)
			continue
		}
		matched = append(matched, policy)
	}
	if first == nil {
		return binding
	}
	if matched == nil {
		binding.policies = first.self
		binding.dimensions = first.singletonKeys
		if runtime.config.Reports.Enabled {
			binding.reportKeys = first.singletonKeys
		}
		binding.initFlags()
		if crossed {
			m.reportQuotaCross(binding, now)
		}
		return binding
	}
	binding.policies = matched
	dimensions := make([]string, 0, len(matched))
	for _, policy := range matched {
		dimensions = append(dimensions, policy.dimension)
	}
	binding.dimensions = uniqueStrings(dimensions)
	if runtime.config.Reports.Enabled {
		binding.reportKeys = reportKeys(binding.dimensions)
	}
	binding.initFlags()
	if crossed {
		m.reportQuotaCross(binding, now)
	}
	return binding
}

// reportQuotaCross accounts for a false-to-true over-quota transition observed
// while binding a session, for example after a policy reload lowered the
// quota. runtimePolicy.refreshQuota already incremented the policy counter;
// this records the event on the binding's report series and requests a flush.
func (m *Manager) reportQuotaCross(binding *sessionBinding, now time.Time) {
	m.dirty.Store(true)
	if len(binding.reportKeys) > 0 {
		m.recordReportExceededBinding(binding, now)
	}
	m.requestFlush()
}

func releaseSessionBinding(binding *sessionBinding) {
	if binding == nil {
		return
	}
	for _, policy := range binding.policies {
		policy.state.Active.Add(-1)
	}
}

func (m *Manager) Open(flow Flow) *Session {
	runtime := m.runtime.Load()
	binding := m.bindSession(runtime, flow)
	if len(binding.policies) == 0 {
		return nil
	}
	session := &Session{
		manager:   m,
		flow:      cloneFlow(flow),
		gateShard: m.nextSessionShard.Add(1),
	}
	session.binding.Store(binding)
	if m.recordReportConnections(runtime, binding.reportKeys, 1) {
		session.noteCountedReportKeys(binding.reportKeys)
	}
	return session
}

// noteCountedReportKeys marks keys as counted for this session and returns the
// ones that were not counted before, in order. Callers serialize access: Open
// runs before the session is shared and currentBinding holds bindMu.
func (s *Session) noteCountedReportKeys(keys []string) []string {
	if len(keys) == 0 {
		return nil
	}
	var added []string
	for _, key := range keys {
		if _, ok := s.countedReportKeys[key]; ok {
			continue
		}
		if s.countedReportKeys == nil {
			s.countedReportKeys = make(map[string]struct{}, len(keys))
		}
		s.countedReportKeys[key] = struct{}{}
		added = append(added, key)
	}
	return added
}

func (s *Session) currentBinding() *sessionBinding {
	if s == nil || s.closed.Load() {
		return nil
	}
	runtime := s.manager.runtime.Load()
	if binding := s.binding.Load(); binding != nil && binding.runtime == runtime {
		return binding
	}
	s.bindMu.Lock()
	defer s.bindMu.Unlock()
	if s.closed.Load() {
		return nil
	}
	runtime = s.manager.runtime.Load()
	if binding := s.binding.Load(); binding != nil && binding.runtime == runtime {
		return binding
	}
	previous := s.binding.Load()
	next := s.manager.bindSession(runtime, s.flow)
	s.binding.Store(next)
	releaseSessionBinding(previous)
	if added := s.noteCountedReportKeys(next.reportKeys); len(added) > 0 {
		if !s.manager.recordReportConnections(next.runtime, added, 1) {
			// A configure swap replaced the reports map and runtime after next
			// was bound; leave these keys uncounted so the next rebind retries
			// them against the new runtime.
			for _, key := range added {
				delete(s.countedReportKeys, key)
			}
		}
	}
	return next
}

func policyMatches(policy Policy, flow Flow, rule RuleSelector) bool {
	switch policy.Kind {
	case PolicyGlobal:
		return true
	case PolicyDevice:
		if !flow.SourceIP.IsValid() {
			return false
		}
		for _, prefix := range policy.SourceCIDRs {
			if prefix.Contains(flow.SourceIP.Unmap()) || prefix.Contains(flow.SourceIP) {
				return true
			}
		}
	case PolicyRule:
		return policy.Rule.Fingerprint == rule.Fingerprint
	case PolicyTarget:
		for _, chain := range flow.Chains {
			if chain == policy.Target.Name {
				return true
			}
		}
	}
	return false
}

func (s *Session) Close() {
	if s == nil {
		return
	}
	s.bindMu.Lock()
	if !s.closed.CompareAndSwap(false, true) {
		s.bindMu.Unlock()
		return
	}
	binding := s.binding.Swap(nil)
	releaseSessionBinding(binding)
	s.bindMu.Unlock()
}

func (s *Session) Wait(ctx context.Context, direction Direction, bytes int) error {
	if s == nil || bytes <= 0 {
		return nil
	}
	binding := s.currentBinding()
	if binding == nil {
		return nil
	}
	if binding.flagsReady && (direction == Upload && binding.limiterMask&limiterUploadBit == 0 ||
		direction != Upload && binding.limiterMask&limiterDownloadBit == 0) {
		return nil
	}
	now := s.manager.now()
	for _, policy := range binding.policies {
		if policy.state.OverQuota.Load() {
			s.manager.refreshQuota(policy, now)
		}
		limiter := policy.limiter(direction)
		if limiter == nil {
			continue
		}
		if err := waitLimiter(ctx, limiter, bytes); err != nil {
			return err
		}
	}
	return nil
}

func (p *runtimePolicy) limiter(direction Direction) *rate.Limiter {
	if p.state.OverQuota.Load() {
		if direction == Upload {
			return p.overageUpload
		}
		return p.overageDownload
	}
	if direction == Upload {
		return p.upload
	}
	return p.download
}

func waitLimiter(ctx context.Context, limiter *rate.Limiter, bytes int) error {
	for bytes > 0 {
		chunk := bytes
		if chunk > limiter.Burst() {
			chunk = limiter.Burst()
		}
		if err := limiter.WaitN(ctx, chunk); err != nil {
			return err
		}
		bytes -= chunk
	}
	return nil
}

func (s *Session) AllowPacket(direction Direction, bytes int) bool {
	if s == nil || bytes <= 0 {
		return true
	}
	binding := s.currentBinding()
	if binding == nil {
		return true
	}
	if binding.flagsReady && binding.limiterMask == 0 && !binding.hasQuota {
		return true
	}
	now := s.manager.now()
	// A single-policy binding has no rollback to perform, so AllowN matches
	// the ReserveN+DelayFrom check without allocating a *rate.Reservation per
	// datagram. Stacked policies keep the reservation rollback path below.
	if len(binding.policies) == 1 {
		policy := binding.policies[0]
		if policy.state.OverQuota.Load() {
			s.manager.refreshQuota(policy, now)
		}
		limiter := policy.limiter(direction)
		if limiter == nil {
			return true
		}
		return limiter.AllowN(now, bytes)
	}
	var reservationStorage [8]*rate.Reservation
	reservations := reservationStorage[:0]
	cancel := func() {
		for _, reservation := range reservations {
			reservation.CancelAt(now)
		}
	}
	for _, policy := range binding.policies {
		if policy.state.OverQuota.Load() {
			s.manager.refreshQuota(policy, now)
		}
		limiter := policy.limiter(direction)
		if limiter == nil {
			continue
		}
		reservation := limiter.ReserveN(now, bytes)
		if !reservation.OK() || reservation.DelayFrom(now) > 0 {
			reservation.CancelAt(now)
			cancel()
			return false
		}
		reservations = append(reservations, reservation)
	}
	return true
}

func (s *Session) Record(direction Direction, bytes int64) {
	if s == nil || bytes <= 0 {
		return
	}
	for {
		binding := s.currentBinding()
		if binding == nil || binding.runtime == nil {
			return
		}
		rt := binding.runtime
		if !rt.enterRecord(s.gateShard) {
			goruntime.Gosched()
			continue
		}
		if s.closed.Load() || s.manager.runtime.Load() != rt {
			rt.leaveRecord(s.gateShard)
			continue
		}
		now := s.manager.now()
		crossed := false
		for _, policy := range binding.policies {
			if policy.record(direction, bytes, now) {
				crossed = true
			}
		}
		if len(binding.reportKeys) > 0 {
			s.manager.recordReportsBinding(binding, direction, bytes, now)
		}
		if !s.manager.dirty.Load() {
			s.manager.dirty.Store(true)
		}
		if crossed {
			if len(binding.reportKeys) > 0 {
				s.manager.recordReportExceededBinding(binding, now)
			}
			s.manager.requestFlush()
		}
		rt.leaveRecord(s.gateShard)
		return
	}
}

// refreshQuota recomputes the over-quota flag after pruning expired buckets
// when due. It returns true when the policy crossed from under quota to over
// quota and accounts that transition the same way runtimePolicy.record does by
// incrementing the policy's ExceededEvents counter under state.mu.
func (p *runtimePolicy) refreshQuota(now time.Time) bool {
	if p.bucketWidthSecs <= 0 {
		p.state.OverQuota.Store(false)
		return false
	}
	state := p.state
	state.mu.Lock()
	defer state.mu.Unlock()
	cutoff := now.Add(-p.spec.Quota.Window).Unix()
	// state.nextCutoff is the earliest bucket expiry; when the cutoff has not
	// reached it no bucket can expire, so the rolling counters are still
	// exact and the ~1000-bucket map scan can be skipped. AllowPacket and
	// Status call this on every packet/poll while over quota.
	changed := false
	if cutoff >= state.nextCutoff {
		changed = p.pruneBucketsLocked(state, cutoff)
	}
	over := quotaExceeded(p.spec.Quota, state.rolling)
	previous := state.OverQuota.Swap(over)
	if over && !previous {
		state.Counters.ExceededEvents++
	}
	if previous != over || changed {
		state.dirtySeq++
	}
	return over && !previous
}

// refreshQuota refreshes p's over-quota state outside the record path (Status,
// session binding, limiter checks) and accounts for a false-to-true transition,
// for example when a reload lowered the quota while counters were retained. The
// policy counter and dirty sequence are updated by runtimePolicy.refreshQuota;
// this records the event on the policy's existing report series, marks the
// manager dirty and requests a flush so the episode is counted like a crossing
// observed by runtimePolicy.record.
func (m *Manager) refreshQuota(p *runtimePolicy, now time.Time) bool {
	if !p.refreshQuota(now) {
		return false
	}
	m.dirty.Store(true)
	m.recordReportExceededForPolicy(p, now)
	m.requestFlush()
	return true
}

// recordReportExceededForPolicy adds an exceeded event to every existing report
// series that includes p's dimension, including pair series (a|b). It is used
// when the quota transition happens outside a session binding, where the
// exact binding keys are not available.
func (m *Manager) recordReportExceededForPolicy(p *runtimePolicy, now time.Time) {
	runtime := m.runtime.Load()
	if runtime == nil || runtime.config == nil || !runtime.config.Reports.Enabled {
		return
	}
	hour := now.Unix() / 3600 * 3600
	updated := now.Unix()
	dimension := p.dimension
	m.reportsMu.RLock()
	defer m.reportsMu.RUnlock()
	for key, series := range m.reports {
		if key != dimension {
			left, right, paired := strings.Cut(key, "|")
			if !paired || (left != dimension && right != dimension) {
				continue
			}
		}
		series.mu.Lock()
		counters := series.Hourly[hour]
		counters.ExceededEvents++
		series.Hourly[hour] = counters
		series.Updated = updated
		series.dirtySeq++
		series.mu.Unlock()
	}
}

func (p *runtimePolicy) record(direction Direction, bytes int64, now time.Time) bool {
	state := p.state
	state.mu.Lock()
	defer state.mu.Unlock()
	state.dirtySeq++
	state.Counters.add(direction, bytes)
	unix := now.Unix()
	state.LastUpdated = unix
	state.LastSeen = unix
	rolling := state.Counters
	if p.bucketWidthSecs > 0 {
		start := unix / p.bucketWidthSecs * p.bucketWidthSecs
		cutoff := now.Add(-p.spec.Quota.Window).Unix()
		if start != state.bucketStart || cutoff >= state.nextCutoff {
			p.pruneBucketsLocked(state, cutoff)
			state.bucketStart = start
		}
		bucket := Counters{}
		if state.cachedBucketValid && state.cachedBucketStart == start {
			bucket = state.cachedBucket
		} else {
			bucket = state.Buckets[start]
			if _, exists := state.Buckets[start]; !exists {
				if expireAt := start + p.bucketWidthSecs; expireAt < state.nextCutoff {
					state.nextCutoff = expireAt
				}
			}
		}
		bucket.add(direction, bytes)
		state.cachedBucket = bucket
		state.cachedBucketStart = start
		state.cachedBucketValid = true
		state.rolling.add(direction, bytes)
		rolling = state.rolling
	}
	over := quotaExceeded(p.spec.Quota, rolling)
	previous := state.OverQuota.Swap(over)
	if over && !previous {
		state.Counters.ExceededEvents++
	}
	return over && !previous
}

func (p *runtimePolicy) pruneBucketsLocked(state *policyState, cutoff int64) bool {
	flushPolicyBucketCache(state)
	width := p.bucketWidthSecs
	next := int64(math.MaxInt64)
	changed := false
	for key, counters := range state.Buckets {
		expireAt := key + width
		if expireAt <= cutoff {
			state.rolling.UploadBytes -= counters.UploadBytes
			state.rolling.DownloadBytes -= counters.DownloadBytes
			delete(state.Buckets, key)
			changed = true
			continue
		}
		if expireAt < next {
			next = expireAt
		}
	}
	if state.nextCutoff != next {
		changed = true
	}
	state.nextCutoff = next
	return changed
}

func quotaBucketWidth(window time.Duration) time.Duration {
	width := (window + 1023) / 1024
	if width < time.Minute {
		width = time.Minute
	}
	return width.Round(time.Second)
}

func quotaExceeded(quota QuotaConfig, counters Counters) bool {
	return quota.TotalBytes > 0 && counters.TotalBytes() >= quota.TotalBytes ||
		quota.UploadBytes > 0 && counters.UploadBytes >= quota.UploadBytes ||
		quota.DownloadBytes > 0 && counters.DownloadBytes >= quota.DownloadBytes
}

func flushPolicyBucketCache(state *policyState) {
	if !state.cachedBucketValid {
		return
	}
	if state.Buckets == nil {
		state.Buckets = make(map[int64]Counters)
	}
	state.Buckets[state.cachedBucketStart] = state.cachedBucket
	// The cached bucket has been committed to the map. Keeping the cache
	// valid would let a later pruneFlush write the same bucket back after it
	// was deleted and subtract its bytes from rolling a second time.
	state.cachedBucketValid = false
	state.cachedBucketStart = 0
	state.cachedBucket = Counters{}
}

func sumBuckets(buckets map[int64]Counters) Counters {
	var result Counters
	for _, counter := range buckets {
		result.UploadBytes += counter.UploadBytes
		result.DownloadBytes += counter.DownloadBytes
	}
	return result
}

func (m *Manager) syncStoreMetricsLocked() {
	if m.store == nil {
		m.storeBytes.Store(0)
		m.storeUncompressed.Store(0)
		return
	}
	m.storeBytes.Store(m.store.Size())
	m.storeUncompressed.Store(m.store.UncompressedBytes())
}

func (m *Manager) Status() Status {
	runtime := m.runtime.Load()
	status := Status{
		Enabled:           runtime.config != nil,
		Revision:          m.revision.Load(),
		LastCheckpoint:    m.lastCheckpoint.Load(),
		StoreBytes:        m.storeBytes.Load(),
		UncompressedBytes: m.storeUncompressed.Load(),
		Policies:          []PolicyStatus{},
	}
	for _, runtimePolicy := range runtime.policies {
		m.refreshQuota(runtimePolicy, m.now())
		state := runtimePolicy.state
		state.mu.Lock()
		item := PolicyStatus{Policy: runtimePolicy.spec, Counters: state.Counters, Rolling: state.rolling, Active: state.Active.Load(), OverQuota: state.OverQuota.Load(), LastUpdated: state.LastUpdated, LastReset: state.LastReset, Generation: state.Generation}
		item.Policy.SourceCIDRs = append([]netip.Prefix(nil), item.Policy.SourceCIDRs...)
		state.mu.Unlock()
		status.Policies = append(status.Policies, item)
	}
	sort.Slice(status.Policies, func(i, j int) bool { return status.Policies[i].Policy.ID < status.Policies[j].Policy.ID })
	return status
}

func (m *Manager) Reset(policyID string) error {
	m.configureMu.Lock()
	defer m.configureMu.Unlock()
	runtime := m.runtime.Load()
	for _, policy := range runtime.policies {
		if policy.spec.ID != policyID {
			continue
		}
		state := policy.state
		state.mu.Lock()
		state.Generation++
		state.Counters = Counters{}
		state.Buckets = make(map[int64]Counters)
		state.cachedBucketValid = false
		state.cachedBucketStart = 0
		state.cachedBucket = Counters{}
		state.rolling = Counters{}
		state.bucketStart = 0
		state.nextCutoff = 0
		state.LastReset = m.now().Unix()
		state.OverQuota.Store(false)
		state.dirtySeq++
		state.mu.Unlock()
		m.dirty.Store(true)
		return m.Flush()
	}
	return ErrPolicyNotFound
}

func policyIdentity(policy Policy) string {
	parts := []string{string(policy.Kind), policy.MAC, policy.Rule.Fingerprint, policy.Target.Kind, policy.Target.Name, policy.Quota.Window.String()}
	for _, prefix := range policy.SourceCIDRs {
		parts = append(parts, prefix.String())
	}
	return stableID(parts...)
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := values[:0]
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

func (m *Manager) requestFlush() {
	handle := m.flushWake.Load()
	if handle == nil {
		return
	}
	wake := *handle
	if wake == nil {
		return
	}
	select {
	case wake <- struct{}{}:
	default:
	}
}

// flusherErrorLogInterval rate-limits checkpoint failure logging so a persistent
// error (store limit, read-only flash) is visible without flooding the log.
const flusherErrorLogInterval = time.Minute

func (m *Manager) startFlusher(interval time.Duration) {
	m.flusherMu.Lock()
	defer m.flusherMu.Unlock()
	wake := make(chan struct{}, 1)
	stop := make(chan struct{})
	done := make(chan struct{})
	m.flushStop = stop
	m.flushDone = done
	m.flushWake.Store(&wake)
	go func(wake, stop, done chan struct{}) {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		defer close(done)
		var lastErrorLog time.Time
		flush := func() {
			err := m.Flush()
			if err == nil {
				lastErrorLog = time.Time{}
				return
			}
			if now := time.Now(); lastErrorLog.IsZero() || now.Sub(lastErrorLog) >= flusherErrorLogInterval {
				log.Warnln("traffic-control checkpoint failed: %s", err)
				lastErrorLog = now
			}
		}
		for {
			select {
			case <-ticker.C:
				flush()
			case <-wake:
				flush()
			case <-stop:
				return
			}
		}
	}(wake, stop, done)
}

func (m *Manager) stopFlusher() error {
	m.flusherMu.Lock()
	defer m.flusherMu.Unlock()
	if m.flushStop == nil {
		return nil
	}
	m.flushWake.Store(nil)
	close(m.flushStop)
	<-m.flushDone
	m.flushStop, m.flushDone = nil, nil
	return nil
}

func (m *Manager) Flush() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.flushLocked()
}

func (m *Manager) flushLocked() error {
	if m.store == nil || !m.dirty.Swap(false) {
		return nil
	}
	now := m.now()
	if err := m.rollupAndPruneLocked(now); err != nil {
		m.dirty.Store(true)
		return err
	}
	m.reportsMu.RLock()
	err := m.store.Save(m.states, m.reports, now.Unix())
	m.reportsMu.RUnlock()
	if errors.Is(err, ErrStoreLimit) {
		err = m.trimReportsToStoreLimitLocked(now.Unix())
	}
	if err != nil {
		m.dirty.Store(true)
		return err
	}
	m.syncStoreMetricsLocked()
	m.lastCheckpoint.Store(now.Unix())
	return nil
}

func (m *Manager) trimReportsToStoreLimitLocked(checkpoint int64) error {
	defer m.syncStoreMetricsLocked()
	runtime := m.runtime.Load()
	if runtime == nil || runtime.config == nil {
		return ErrStoreLimit
	}
	maxSize := runtime.config.MaxStoreSize
	if maxSize <= 0 {
		return nil
	}
	for {
		dropped := m.dropOldestReportSeries()
		if dropped {
			m.reportsMu.RLock()
			err := m.store.Save(m.states, m.reports, checkpoint)
			m.reportsMu.RUnlock()
			if err != nil && !errors.Is(err, ErrStoreLimit) {
				return err
			}
		}
		// bbolt keeps freed pages after deletes and overwrites, so live data
		// below the limit can still exceed it. Compact even when no report series
		// could be dropped; otherwise a store with no report series would fail
		// every checkpoint forever despite fitting after compaction.
		if compactErr := m.store.Compact(); compactErr != nil {
			return compactErr
		}
		if m.store.Size() <= maxSize {
			return nil
		}
		if !dropped {
			return ErrStoreLimit
		}
	}
}

type reportSeriesCandidate struct {
	key     string
	updated int64
	seq     uint64
}

// reportSeriesCandidatesLocked snapshots every series' Updated/dirtySeq under
// its own mutex. Callers hold reportsMu for writing while they scan and evict.
func (m *Manager) reportSeriesCandidatesLocked() []reportSeriesCandidate {
	candidates := make([]reportSeriesCandidate, 0, len(m.reports))
	for key, series := range m.reports {
		series.mu.Lock()
		updated, seq := series.Updated, series.dirtySeq
		series.mu.Unlock()
		candidates = append(candidates, reportSeriesCandidate{key: key, updated: updated, seq: seq})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].updated != candidates[j].updated {
			return candidates[i].updated < candidates[j].updated
		}
		return candidates[i].key < candidates[j].key
	})
	return candidates
}

// detachScannedReportSeriesLocked removes candidate only if no cached write
// changed its dirtySeq since the scan. Cached report writes take only
// series.mu, so without this recheck a write racing an eviction/drop scan could
// be applied to a series that is then detached and deleted as "oldest".
// The caller must hold reportsMu for writing.
func (m *Manager) detachScannedReportSeriesLocked(candidate reportSeriesCandidate) bool {
	series := m.reports[candidate.key]
	if series == nil {
		return false
	}
	series.mu.Lock()
	if series.dirtySeq != candidate.seq {
		series.mu.Unlock()
		return false
	}
	series.detached = true
	series.mu.Unlock()
	delete(m.reports, candidate.key)
	return true
}

func (m *Manager) dropOldestReportSeries() bool {
	m.reportsMu.Lock()
	defer m.reportsMu.Unlock()
	if len(m.reports) == 0 {
		return false
	}
	count := (len(m.reports) + 9) / 10
	if count < 1 {
		count = 1
	}
	removed := 0
	for removed < count {
		candidates := m.reportSeriesCandidatesLocked()
		if len(candidates) == 0 {
			break
		}
		progress := false
		for _, candidate := range candidates {
			if removed >= count {
				break
			}
			if m.detachScannedReportSeriesLocked(candidate) {
				removed++
				progress = true
			}
		}
		if !progress {
			break
		}
	}
	return removed > 0
}

func (m *Manager) cleanupOrphansLocked(retention time.Duration, now int64, keep map[string]struct{}) {
	cutoff := now - int64(retention.Seconds())
	for id, state := range m.states {
		if _, configured := keep[id]; configured {
			continue
		}
		state.mu.Lock()
		lastSeen := state.LastSeen
		active := state.Active.Load()
		state.mu.Unlock()
		if active == 0 && lastSeen > 0 && lastSeen < cutoff {
			delete(m.states, id)
		}
	}
}

func (m *Manager) Close() error {
	m.configureMu.Lock()
	defer m.configureMu.Unlock()
	var errs []error
	if err := m.stopFlusher(); err != nil {
		errs = append(errs, err)
	}
	oldRuntime := m.runtime.Load()
	oldRuntime.retireRecords()
	// Persist and close the store regardless of flush or portal errors so a
	// failed checkpoint never skips store.Close and leaves the manager half
	// closed. On any failure the manager is still fully disabled below.
	m.mu.Lock()
	if err := m.flushLocked(); err != nil {
		errs = append(errs, err)
	}
	if m.store != nil {
		if err := m.store.Close(); err != nil {
			errs = append(errs, err)
		}
		m.store = nil
	}
	m.dirty.Store(false)
	m.syncStoreMetricsLocked()
	m.runtime.Store(&runtimeState{})
	m.states = make(map[string]*policyState)
	m.reportsMu.Lock()
	m.reports = make(map[string]*reportSeries)
	m.reportsMu.Unlock()
	m.mu.Unlock()
	if err := m.stopPortal(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func prefixContains(prefix netip.Prefix, address netip.Addr) bool { return prefix.Contains(address) }

func reportPairKey(left, right string) string {
	if left > right {
		left, right = right, left
	}
	return left + "|" + right
}

const (
	maxReportKeysPerSession = 128
	maxReportSeries         = 4096
)

func reportKeys(dimensions []string) []string {
	dimensions = uniqueStrings(dimensions)
	capacity := len(dimensions)
	if capacity > maxReportKeysPerSession {
		capacity = maxReportKeysPerSession
	}
	keys := make([]string, 0, capacity)
	for _, dimension := range dimensions {
		if len(keys) == maxReportKeysPerSession {
			return keys
		}
		keys = append(keys, dimension)
	}
	for i := range dimensions {
		for j := i + 1; j < len(dimensions); j++ {
			if len(keys) == maxReportKeysPerSession {
				return keys
			}
			keys = append(keys, reportPairKey(dimensions[i], dimensions[j]))
		}
	}
	return keys
}

func (m *Manager) reportSeries(key string) *reportSeries {
	m.reportsMu.RLock()
	series := m.reports[key]
	m.reportsMu.RUnlock()
	if series != nil {
		return series
	}
	m.reportsMu.Lock()
	defer m.reportsMu.Unlock()
	if series = m.reports[key]; series == nil {
		if len(m.reports) >= maxReportSeries {
			m.evictOldestReportSeriesLocked()
		}
		series = &reportSeries{Key: key, Hourly: make(map[int64]Counters), Daily: make(map[int64]Counters), Monthly: make(map[int64]Counters), Rolled: make(map[int64]bool), dirtySeq: 1}
		m.reports[key] = series
	}
	return series
}

// evictOldestReportSeriesLocked drops the least recently updated series so a
// stream of stale auto-generated dimension keys cannot permanently exhaust the
// series budget and silently stop recording active policies.
func (m *Manager) evictOldestReportSeriesLocked() bool {
	for {
		if len(m.reports) == 0 {
			return false
		}
		candidates := m.reportSeriesCandidatesLocked()
		if len(candidates) == 0 {
			return false
		}
		for _, candidate := range candidates {
			if m.detachScannedReportSeriesLocked(candidate) {
				return true
			}
		}
		// Every candidate was updated between the scan and detach (cached
		// report writes do not hold reportsMu). Rescan instead of evicting a
		// series that may have just received traffic.
		goruntime.Gosched()
	}
}

func (m *Manager) recordReportsBinding(binding *sessionBinding, direction Direction, bytes int64, now time.Time) {
	cfg := binding.runtime.config
	if cfg == nil || !cfg.Reports.Enabled {
		return
	}
	hour := now.Unix() / 3600 * 3600
	updated := now.Unix()
	m.updateReportHourlyCached(binding, hour, updated, func(counters *Counters) {
		counters.add(direction, bytes)
	})
}

// recordReportConnections adds connection counts to the report series for keys
// under runtime's configuration. Configure replaces the reports map and the
// active runtime while holding reportsMu for writing, so the runtime is checked
// under the same lock: a stale runtime's keys must never be written into the
// new map. It returns false when the update was skipped for that reason; the
// caller then leaves the keys uncounted so a rebind retries them.
func (m *Manager) recordReportConnections(runtime *runtimeState, keys []string, count int64) bool {
	if len(keys) == 0 {
		return true
	}
	if runtime == nil || runtime.config == nil || !runtime.config.Reports.Enabled {
		return true
	}
	now := m.now()
	hour := now.Unix() / 3600 * 3600
	updated := now.Unix()
	m.reportsMu.Lock()
	defer m.reportsMu.Unlock()
	if m.runtime.Load() != runtime {
		return false
	}
	for _, key := range keys {
		series := m.reports[key]
		if series == nil {
			if len(m.reports) >= maxReportSeries && !m.evictOldestReportSeriesLocked() {
				continue
			}
			series = &reportSeries{Key: key, Hourly: make(map[int64]Counters), Daily: make(map[int64]Counters), Monthly: make(map[int64]Counters), Rolled: make(map[int64]bool), dirtySeq: 1}
			m.reports[key] = series
		}
		series.mu.Lock()
		counters := series.Hourly[hour]
		counters.Connections += count
		series.Hourly[hour] = counters
		series.Updated = updated
		series.dirtySeq++
		series.mu.Unlock()
	}
	return true
}

func (m *Manager) recordReportExceededBinding(binding *sessionBinding, now time.Time) {
	cfg := binding.runtime.config
	if cfg == nil || !cfg.Reports.Enabled {
		return
	}
	hour := now.Unix() / 3600 * 3600
	m.updateReportHourlyCached(binding, hour, now.Unix(), func(counters *Counters) {
		counters.ExceededEvents++
	})
}

// updateReportHourlyCached applies an hourly increment through the binding's
// cached series pointer, falling back to the reports map only when the cached
// series was detached (evicted/pruned) or has not been resolved yet.
func (m *Manager) updateReportHourlyCached(binding *sessionBinding, hour, updated int64, apply func(*Counters)) {
	keys := binding.reportKeys
	cache := binding.reportSeriesCache
	for i, key := range keys {
		var slot *atomic.Pointer[reportSeries]
		if i < len(cache) {
			slot = &cache[i]
		}
		for {
			var series *reportSeries
			if slot != nil {
				series = slot.Load()
			}
			if series == nil {
				series = m.reportSeries(key)
				if slot != nil {
					slot.Store(series)
				}
			}
			series.mu.Lock()
			if series.detached {
				series.mu.Unlock()
				if slot != nil {
					slot.Store(nil)
				}
				continue
			}
			counters := series.Hourly[hour]
			apply(&counters)
			series.Hourly[hour] = counters
			series.Updated = updated
			series.dirtySeq++
			series.mu.Unlock()
			break
		}
	}
}

// configuredReportDimensions returns every report dimension string the active
// policies can produce. Report keys are either one dimension or a sorted pair
// of two dimensions.
func configuredReportDimensions(policies []*runtimePolicy) map[string]struct{} {
	dimensions := make(map[string]struct{}, len(policies))
	for _, policy := range policies {
		dimensions[policy.dimension] = struct{}{}
	}
	return dimensions
}

func reportKeyConfigured(key string, dimensions map[string]struct{}) bool {
	if _, ok := dimensions[key]; ok {
		return true
	}
	left, right, paired := strings.Cut(key, "|")
	if !paired {
		return false
	}
	_, leftOK := dimensions[left]
	_, rightOK := dimensions[right]
	return leftOK && rightOK
}

func seriesIsStale(series *reportSeries, cutoff int64) bool {
	series.mu.Lock()
	updated := series.Updated
	series.mu.Unlock()
	return updated < cutoff
}

func pruneStagedOrphanReportSeries(reports map[string]*reportSeries, retention time.Duration, now int64, policies []*runtimePolicy) {
	cutoff := now - int64(retention.Seconds())
	dimensions := configuredReportDimensions(policies)
	for key, series := range reports {
		if reportKeyConfigured(key, dimensions) {
			continue
		}
		if seriesIsStale(series, cutoff) {
			delete(reports, key)
		}
	}
}

// pruneOrphanReportSeriesLocked removes report series whose dimensions no
// longer belong to any configured policy and whose last activity predates the
// orphan retention window. Without this, renamed or auto-ID-churned policies
// leave series (and their 397-day Daily/Monthly history) alive until the
// global 4096-series cap is reached.
func (m *Manager) pruneOrphanReportSeriesLocked(retention time.Duration, now int64, policies []*runtimePolicy) {
	cutoff := now - int64(retention.Seconds())
	dimensions := configuredReportDimensions(policies)
	m.reportsMu.RLock()
	candidates := make([]struct {
		key    string
		series *reportSeries
	}, 0)
	for key, series := range m.reports {
		if reportKeyConfigured(key, dimensions) {
			continue
		}
		if seriesIsStale(series, cutoff) {
			candidates = append(candidates, struct {
				key    string
				series *reportSeries
			}{key: key, series: series})
		}
	}
	m.reportsMu.RUnlock()
	if len(candidates) == 0 {
		return
	}
	m.reportsMu.Lock()
	for _, candidate := range candidates {
		if m.reports[candidate.key] != candidate.series {
			continue
		}
		series := candidate.series
		series.mu.Lock()
		stale := series.Updated < cutoff
		if stale {
			series.detached = true
		}
		series.mu.Unlock()
		if stale {
			delete(m.reports, candidate.key)
		}
	}
	m.reportsMu.Unlock()
}

func (m *Manager) rollupAndPruneLocked(now time.Time) error {
	runtime := m.runtime.Load()
	if runtime.config == nil {
		return nil
	}
	reports := runtime.config.Reports
	m.cleanupOrphansLocked(reports.OrphanRetention, now.Unix(), configuredPolicyIDs(runtime.policies))
	m.pruneOrphanReportSeriesLocked(reports.OrphanRetention, now.Unix(), runtime.policies)

	type seriesSnapshot struct {
		key    string
		series *reportSeries
	}
	// Snapshot map entries under a read lock, then roll up and prune each
	// series under its own mutex. Holding reportsMu for writing across the
	// whole scan stalled every Session.Record report update on every 5-minute
	// checkpoint as series and history grew.
	m.reportsMu.RLock()
	snapshot := make([]seriesSnapshot, 0, len(m.reports))
	for key, series := range m.reports {
		snapshot = append(snapshot, seriesSnapshot{key: key, series: series})
	}
	m.reportsMu.RUnlock()

	currentHour := now.UTC().Truncate(time.Hour).Unix()
	hourlyCutoff := now.Add(-reports.HourlyRetention).Unix()
	dailyCutoff := now.Add(-reports.DailyRetention).Unix()
	monthlyCutoff := now.Add(-reports.MonthlyRetention).Unix()
	var empty []seriesSnapshot
	for _, item := range snapshot {
		series := item.series
		series.mu.Lock()
		changed := false
		for start, counters := range series.Hourly {
			if start < currentHour && !series.Rolled[start] {
				t := time.Unix(start, 0).UTC()
				day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC).Unix()
				month := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC).Unix()
				series.Daily[day] = addCounters(series.Daily[day], counters)
				series.Monthly[month] = addCounters(series.Monthly[month], counters)
				series.Rolled[start] = true
				changed = true
			}
			if start < hourlyCutoff {
				delete(series.Hourly, start)
				changed = true
			}
		}
		for start := range series.Rolled {
			if _, exists := series.Hourly[start]; !exists {
				delete(series.Rolled, start)
				changed = true
			}
		}
		for start := range series.Daily {
			if start < dailyCutoff {
				delete(series.Daily, start)
				changed = true
			}
		}
		for start := range series.Monthly {
			if start < monthlyCutoff {
				delete(series.Monthly, start)
				changed = true
			}
		}
		if changed {
			series.dirtySeq++
		}
		isEmpty := len(series.Hourly) == 0 && len(series.Daily) == 0 && len(series.Monthly) == 0
		series.mu.Unlock()
		if isEmpty {
			empty = append(empty, item)
		}
	}
	if len(empty) == 0 {
		return nil
	}
	// Delete only series that are still empty under the write lock; a
	// concurrent Record may have repopulated Hourly since the snapshot scan.
	m.reportsMu.Lock()
	for _, item := range empty {
		if m.reports[item.key] != item.series {
			continue
		}
		series := item.series
		series.mu.Lock()
		stillEmpty := len(series.Hourly) == 0 && len(series.Daily) == 0 && len(series.Monthly) == 0
		if stillEmpty {
			series.detached = true
		}
		series.mu.Unlock()
		if stillEmpty {
			delete(m.reports, item.key)
		}
	}
	m.reportsMu.Unlock()
	return nil
}

func addCounters(left, right Counters) Counters {
	left.UploadBytes += right.UploadBytes
	left.DownloadBytes += right.DownloadBytes
	left.Connections += right.Connections
	left.ExceededEvents += right.ExceededEvents
	return left
}

func (m *Manager) Reports(key, granularity string, from, to time.Time) ([]UsageBucket, error) {
	granularity = strings.ToLower(granularity)
	if granularity != "hour" && granularity != "day" && granularity != "month" {
		return nil, errors.New("invalid report granularity")
	}
	m.reportsMu.RLock()
	series := m.reports[key]
	m.reportsMu.RUnlock()
	if series == nil {
		return nil, nil
	}
	series.mu.Lock()
	defer series.mu.Unlock()
	var source map[int64]Counters
	switch granularity {
	case "hour":
		source = series.Hourly
	case "day":
		source = cloneCountersMap(series.Daily)
		for start, counters := range series.Hourly {
			if series.Rolled[start] {
				continue
			}
			t := time.Unix(start, 0).UTC()
			bucket := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC).Unix()
			source[bucket] = addCounters(source[bucket], counters)
		}
	case "month":
		source = cloneCountersMap(series.Monthly)
		for start, counters := range series.Hourly {
			if series.Rolled[start] {
				continue
			}
			t := time.Unix(start, 0).UTC()
			bucket := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC).Unix()
			source[bucket] = addCounters(source[bucket], counters)
		}
	default:
		return nil, errors.New("invalid report granularity")
	}
	result := make([]UsageBucket, 0)
	for start, counters := range source {
		if start >= from.Unix() && start < to.Unix() {
			result = append(result, UsageBucket{Start: start, Counters: counters})
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Start < result[j].Start })
	return result, nil
}
