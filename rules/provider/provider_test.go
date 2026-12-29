package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Miku0139oao/aster-core/common/utils"
	"github.com/Miku0139oao/aster-core/component/resource"
	C "github.com/Miku0139oao/aster-core/constant"
	P "github.com/Miku0139oao/aster-core/constant/provider"
	tunnelPkg "github.com/Miku0139oao/aster-core/tunnel"
)

func TestRuleSetProviderReportsLastError(t *testing.T) {
	SetTunnel(tunnelPkg.Tunnel)
	t.Cleanup(func() { SetTunnel(nil) })

	var available atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !available.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte("payload:\n  - example.com\n"))
	}))
	t.Cleanup(server.Close)

	vehicle := resource.NewHTTPVehicle(server.URL, filepath.Join(t.TempDir(), "rules.yaml"), "", nil, resource.DefaultHttpTimeout, 0)
	provider := NewRuleSetProvider("last-error", P.Domain, P.YamlRule, 0, vehicle, nil, nil, nil)
	t.Cleanup(func() { _ = provider.(*RuleSetProvider).Close() })
	state := func() map[string]any {
		t.Helper()
		encoded, err := json.Marshal(provider)
		if err != nil {
			t.Fatal(err)
		}
		fields := map[string]any{}
		if err := json.Unmarshal(encoded, &fields); err != nil {
			t.Fatal(err)
		}
		return fields
	}

	if lastError, ok := state()["lastError"]; ok {
		t.Fatalf("lastError is %q before the first load", lastError)
	}
	err := provider.Update()
	if err == nil {
		t.Fatal("the update succeeded without a rule-set")
	}
	if lastError := state()["lastError"]; lastError != err.Error() {
		t.Fatalf("lastError is %q, want %q", lastError, err.Error())
	}

	available.Store(true)
	if err := provider.Update(); err != nil {
		t.Fatal(err)
	}
	fields := state()
	if lastError, ok := fields["lastError"]; ok {
		t.Fatalf("lastError is still %q after a successful update", lastError)
	}
	if fields["ruleCount"] != float64(1) {
		t.Fatalf("ruleCount is %v, want 1", fields["ruleCount"])
	}
}

var errProviderTestRefused = errors.New("connection refused")

// providerTestVehicle is an HTTP vehicle that can be switched on and off. It
// stores the downloaded rule-set in a real file.
type providerTestVehicle struct {
	path      string
	available atomic.Bool
	reads     atomic.Int32
}

func (v *providerTestVehicle) Read(context.Context, utils.HashType) ([]byte, utils.HashType, error) {
	v.reads.Add(1)
	if !v.available.Load() {
		return nil, utils.HashType{}, errProviderTestRefused
	}
	buf := []byte("payload:\n  - example.com\n")
	return buf, utils.MakeHash(buf), nil
}
func (v *providerTestVehicle) Write(buf []byte) error { return os.WriteFile(v.path, buf, 0o600) }
func (v *providerTestVehicle) Path() string           { return v.path }
func (v *providerTestVehicle) Url() string            { return "" }
func (v *providerTestVehicle) Proxy() string          { return "" }
func (v *providerTestVehicle) Type() P.VehicleType    { return P.HTTP }

func TestReloadKeepsRuleSetLoadedAfterFailedInitial(t *testing.T) {
	SetTunnel(tunnelPkg.Tunnel)
	t.Cleanup(func() { SetTunnel(nil) })

	tests := []struct {
		name string
		load func(t *testing.T, provider *RuleSetProvider)
	}{
		{"background retry", func(*testing.T, *RuleSetProvider) {
			synctest.Sleep(time.Minute) // longer than the wait before the only retry
		}},
		{"manual update", func(t *testing.T, provider *RuleSetProvider) {
			if err := provider.Update(); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				vehicle := &providerTestVehicle{path: filepath.Join(t.TempDir(), "rules.yaml")}
				provider := NewRuleSetProvider("late", P.Domain, P.YamlRule, 0, vehicle, nil, nil, nil).(*RuleSetProvider)
				defer func() {
					if err := provider.Close(); err != nil {
						t.Error(err)
					}
					synctest.Wait()
				}()

				if err := provider.Prefetch(); !errors.Is(err, errProviderTestRefused) {
					t.Fatalf("Prefetch error = %v, want %v", err, errProviderTestRefused)
				}
				if err := provider.Initial(); !errors.Is(err, errProviderTestRefused) {
					t.Fatalf("Initial error = %v, want %v", err, errProviderTestRefused)
				}

				vehicle.available.Store(true)
				tc.load(t, provider)
				if reads, count := vehicle.reads.Load(), provider.Count(); reads != 2 || count != 1 {
					t.Fatalf("reads = %d, rules = %d, want 2, 1", reads, count)
				}

				// A reload calls Initial again. It must not download the rule-set
				// once more, which would also fail now.
				vehicle.available.Store(false)
				if err := provider.Initial(); err != nil {
					t.Fatalf("Initial after the rule-set was loaded: %v", err)
				}
				if reads, count := vehicle.reads.Load(), provider.Count(); reads != 2 || count != 1 {
					t.Fatalf("after the reload: reads = %d, rules = %d, want 2, 1", reads, count)
				}
			})
		})
	}
}

type providerTestStrategy struct{ match bool }

func (*providerTestStrategy) Behavior() P.RuleBehavior                    { return P.Domain }
func (s *providerTestStrategy) Match(*C.Metadata, C.RuleMatchHelper) bool { return s.match }
func (*providerTestStrategy) Count() int                                  { return 1 }
func (*providerTestStrategy) Reset()                                      {}
func (*providerTestStrategy) Insert(string)                               {}
func (*providerTestStrategy) FinishInsert()                               {}

type providerTestRuleProvider struct {
	baseProvider
	name string
}

func (p *providerTestRuleProvider) Name() string             { return p.name }
func (*providerTestRuleProvider) VehicleType() P.VehicleType { return P.Inline }
func (*providerTestRuleProvider) Initial() error             { return nil }
func (*providerTestRuleProvider) Update() error              { return nil }

func newProviderTestRuleProvider(name string, match bool) *providerTestRuleProvider {
	provider := &providerTestRuleProvider{baseProvider: baseProvider{behavior: P.Domain}, name: name}
	provider.setStrategy(&providerTestStrategy{match: match})
	return provider
}

func TestRuleSetPinsProviderGeneration(t *testing.T) {
	oldProvider := newProviderTestRuleProvider("rules", true)
	newProvider := newProviderTestRuleProvider("rules", false)
	rule, err := NewRuleSet("rules", "DIRECT", false, true, oldProvider)
	if err != nil {
		t.Fatal(err)
	}
	rule.BindRuleProviders(map[string]P.RuleProvider{"rules": oldProvider})
	if matched, _ := rule.Match(&C.Metadata{Host: "example.com"}, C.RuleMatchHelper{}); !matched {
		t.Fatal("bound provider did not match")
	}
	rule.BindRuleProviders(map[string]P.RuleProvider{"rules": newProvider})
	if matched, _ := rule.Match(&C.Metadata{Host: "example.com"}, C.RuleMatchHelper{}); matched {
		t.Fatal("explicit generation rebind did not take effect")
	}
}

func TestBaseProviderPublishesStrategiesAtomically(t *testing.T) {
	provider := newProviderTestRuleProvider("rules", false)
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < 10_000; i++ {
			provider.setStrategy(&providerTestStrategy{match: i&1 == 0})
		}
	}()
	for i := 0; i < 2; i++ {
		go func() {
			defer wg.Done()
			deadline := time.Now().Add(100 * time.Millisecond)
			for time.Now().Before(deadline) {
				_ = provider.Match(&C.Metadata{Host: "example.com"}, C.RuleMatchHelper{})
				_ = provider.Count()
				_ = provider.Strategy()
			}
		}()
	}
	wg.Wait()
}

func TestRulesParseSingleLineYAMLWithPayloadAndRules(t *testing.T) {
	for _, suffix := range []string{"", "\n"} {
		buf := []byte(`{"payload":["a.example.com"],"rules":["b.example.com"]}` + suffix)
		strategy, err := rulesParse(buf, NewDomainStrategy(), P.YamlRule)
		if err != nil {
			t.Fatalf("parse single-line payload+rules (newline=%q): %v", suffix, err)
		}
		if strategy.Count() != 2 {
			t.Fatalf("newline=%q: count=%d want 2", suffix, strategy.Count())
		}
		for _, host := range []string{"a.example.com", "b.example.com"} {
			if !strategy.Match(&C.Metadata{Host: host}, C.RuleMatchHelper{}) {
				t.Fatalf("newline=%q: host %q not loaded", suffix, host)
			}
		}
	}
}

func TestRulesParseSingleLineYAML(t *testing.T) {
	strategy, err := rulesParse(
		[]byte("payload: [example.com, api.example.com]"),
		NewDomainStrategy(),
		P.YamlRule,
	)
	if err != nil {
		t.Fatalf("parse single-line YAML: %v", err)
	}

	metadata := &C.Metadata{Host: "api.example.com"}
	if !strategy.Match(metadata, C.RuleMatchHelper{}) {
		t.Fatalf("single-line YAML payload was not loaded")
	}
}

func TestDomainDumpMrsSkipsTrieInternalExact(t *testing.T) {
	s := NewDomainStrategy()
	s.Reset()
	s.Insert("+.example.com")
	s.FinishInsert()
	var keys []string
	s.DumpMrs(func(key string) bool {
		keys = append(keys, key)
		return true
	})
	for _, key := range keys {
		if key == "example.com" {
			t.Fatalf("DumpMrs emitted trie-internal exact domain %q among %v", key, keys)
		}
	}
	found := false
	for _, key := range keys {
		if key == "+.example.com" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("DumpMrs missing suffix rule, got %v", keys)
	}
}
