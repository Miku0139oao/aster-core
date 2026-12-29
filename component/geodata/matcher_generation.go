package geodata

import (
	"sync"
	"sync/atomic"

	"github.com/Miku0139oao/aster-core/common/singleflight"
)

var (
	// matcherGeneration is the generation that loaded matchers are marked with.
	matcherGeneration atomic.Uint64

	geoSiteMatcherUsage matcherUsage
	geoIPMatcherUsage   matcherUsage
)

// matcherUsage records the generation that last asked for each cached matcher,
// by cache key.
type matcherUsage struct {
	mu   sync.Mutex
	last map[string]uint64
}

func (u *matcherUsage) mark(key string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.last == nil {
		u.last = make(map[string]uint64)
	}
	u.last[key] = matcherGeneration.Load()
}

// retainMatchers drops the matchers in cache that were last used before
// generation. A matcher that is still being loaded stays in the cache.
func retainMatchers[T any](cache *singleflight.Group[T], usage *matcherUsage, generation uint64) {
	usage.mu.Lock()
	defer usage.mu.Unlock()
	for key, last := range usage.last {
		if last < generation {
			delete(usage.last, key)
		}
	}
	cache.Retain(func(key string) bool {
		_, used := usage.last[key]
		return used
	})
}

// BeginMatcherGeneration starts a new generation of cached geo matchers and
// returns its number. Every matcher loaded afterwards, cached or not, is marked
// as used by that generation. Call it before a configuration is parsed.
func BeginMatcherGeneration() uint64 {
	return matcherGeneration.Add(1)
}

// RetainGeoMatchers drops the cached matchers that were last used before
// generation. Call it only after the configuration parsed in that generation was
// applied: a failed parse must keep the matchers of the running configuration.
//
// Rules hold on to their own matcher, so dropping it here never affects a rule
// that is still in use. The rules inside a reused rule provider are not parsed
// again and therefore do not mark their matchers. Two things follow: the next
// update of that provider loads its lists again, and its rules keep the matcher
// kind they were created with until the GeoSite data is replaced.
func RetainGeoMatchers(generation uint64) {
	retainMatchers(&loadGeoSiteMatcherSF, &geoSiteMatcherUsage, generation)
	retainMatchers(&loadGeoIPMatcherSF, &geoIPMatcherUsage, generation)
}
