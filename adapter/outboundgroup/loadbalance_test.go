package outboundgroup

import (
	"errors"
	"fmt"
	"math/rand"
	"net/netip"
	"testing"

	"github.com/Miku0139oao/aster-core/common/utils"
	C "github.com/Miku0139oao/aster-core/constant"
	P "github.com/Miku0139oao/aster-core/constant/provider"
)

const loadBalanceTestURL = "https://example.com/generate_204"

func loadBalanceRequest(user, host string) *C.Metadata {
	return &C.Metadata{
		NetWork: C.TCP,
		Host:    host,
		DstPort: 443,
		SrcIP:   netip.MustParseAddr("127.0.0.1"),
		InUser:  user,
	}
}

// parseLoadBalance parses a load-balance group of eight proxies with extra keys
// from the configuration file.
func parseLoadBalance(t *testing.T, extra map[string]any) (*LoadBalance, error) {
	t.Helper()
	proxies := map[string]C.Proxy{"COMPATIBLE": newURLTestProxyStub("COMPATIBLE", true, 10)}
	var names []any
	for i := range 8 {
		name := fmt.Sprintf("proxy-%d", i)
		names = append(names, name)
		proxies[name] = newURLTestProxyStub(name, true, 10)
	}
	config := map[string]any{
		"name":    "balance",
		"type":    "load-balance",
		"url":     loadBalanceTestURL,
		"proxies": names,
	}
	for key, value := range extra {
		config[key] = value
	}
	group, err := ParseProxyGroup(config, proxies, map[string]P.ProxyProvider{}, nil, nil)
	if err != nil {
		return nil, err
	}
	return group.(*LoadBalance), nil
}

func TestLoadBalanceHashKeyInUser(t *testing.T) {
	hosts := []string{"a.example.com", "b.example.org", "c.example.net", "d.example.io"}

	for _, strategy := range []string{"", "consistent-hashing", "sticky-sessions"} {
		t.Run("strategy "+strategy, func(t *testing.T) {
			group, err := parseLoadBalance(t, map[string]any{"strategy": strategy, "hash-key": "in-user"})
			if err != nil {
				t.Fatal(err)
			}
			for _, user := range []string{"alice", "bob"} {
				pinned := group.Unwrap(loadBalanceRequest(user, hosts[0]), true)
				for _, host := range hosts {
					if got := group.Unwrap(loadBalanceRequest(user, host), true); got != pinned {
						t.Fatalf("%s moved from %s to %s for %s", user, pinned.Name(), got.Name(), host)
					}
				}
			}
			group.Unwrap(nil, false) // must not panic
		})
	}

	// Different keys may still select the same proxy, so compare the keys.
	for name, own := range map[string]keyFn{"destination": getKey, "source and destination": getKeyWithSrcAndDst} {
		t.Run(name, func(t *testing.T) {
			withInUser, err := hashKey("in-user")
			if err != nil {
				t.Fatal(err)
			}
			key := withInUser(own)
			if alice, bob := key(loadBalanceRequest("alice", hosts[0])), key(loadBalanceRequest("bob", hosts[0])); alice == bob {
				t.Fatalf("two users share the key %q", alice)
			}
			for _, host := range hosts {
				anonymous := loadBalanceRequest("", host)
				if got, want := key(anonymous), own(anonymous); got != want {
					t.Fatalf("key without a user = %q, want %q", got, want)
				}
			}
			if got, want := key(nil), own(nil); got != want {
				t.Fatalf("key without metadata = %q, want %q", got, want)
			}
		})
	}
}

// referenceConsistentHashing is the selection among healthy proxies before the
// key became configurable.
func referenceConsistentHashing(proxies []C.Proxy, metadata *C.Metadata) C.Proxy {
	return proxies[jumpHash(utils.MapHash(getKey(metadata)), int32(len(proxies)))]
}

func TestLoadBalanceWithoutHashKeyIsUnchanged(t *testing.T) {
	const seed = 20261227
	random := rand.New(rand.NewSource(seed))
	group, err := parseLoadBalance(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 1000 {
		metadata := loadBalanceRequest(fmt.Sprintf("user-%d", random.Intn(10)), "")
		if random.Intn(2) == 0 {
			metadata.Host = fmt.Sprintf("www.site-%d.example", random.Intn(1000))
		} else {
			metadata.DstIP = netip.AddrFrom4([4]byte{203, 0, 113, byte(random.Intn(256))})
		}
		want := referenceConsistentHashing(group.Proxies(), metadata)
		if got := group.Unwrap(metadata, false); got != want {
			t.Fatalf("seed %d, request %d: selected %s, want %s", seed, i, got.Name(), want.Name())
		}
	}
}

func TestLoadBalanceHashKeyRejectsInvalid(t *testing.T) {
	for _, extra := range []map[string]any{
		{"hash-key": "user"},
		{"hash-key": "src-ip", "strategy": "sticky-sessions"},
		{"hash-key": "IN-USER", "strategy": "consistent-hashing"},
		{"hash-key": "in-user", "strategy": "round-robin"},
		{"hash-key": "unknown", "strategy": "round-robin"},
	} {
		if _, err := parseLoadBalance(t, extra); !errors.Is(err, errHashKey) {
			t.Errorf("%v: error = %v, want %v", extra, err, errHashKey)
		}
	}

	if _, err := parseLoadBalance(t, map[string]any{"strategy": "round-robin"}); err != nil {
		t.Errorf("round-robin without a hash-key: %v", err)
	}
}

func TestStickySessionsRefreshesStaleBucketAfterShrink(t *testing.T) {
	strategy := strategyStickySessions("https://example.com", getKeyWithSrcAndDst)

	proxies := make([]C.Proxy, 0, 12)
	for i := 0; i < 12; i++ {
		proxies = append(proxies, newURLTestProxyStub(fmt.Sprintf("p%d", i), true, 10))
	}

	const flows = 200
	metadatas := make([]*C.Metadata, flows)
	for i := range metadatas {
		metadatas[i] = &C.Metadata{
			DstIP: netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)}),
		}
		strategy(proxies, metadatas[i], true)
	}

	// After the proxy list shrinks, entries whose cached bucket is now out of
	// range must be re-hashed once and written back instead of being
	// re-randomised on every request.
	shrunk := proxies[:4]
	for i, metadata := range metadatas {
		first := strategy(shrunk, metadata, true)
		second := strategy(shrunk, metadata, true)
		if first.Name() != second.Name() {
			t.Fatalf("flow %d changed proxy after refresh: first %q, second %q", i, first.Name(), second.Name())
		}
	}
}
