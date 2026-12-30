package executor

import (
	"sync"

	mihomoHttp "github.com/Miku0139oao/aster-core/component/http"
	"github.com/Miku0139oao/aster-core/config"
	C "github.com/Miku0139oao/aster-core/constant"
	P "github.com/Miku0139oao/aster-core/constant/provider"
	"github.com/Miku0139oao/aster-core/log"
	"github.com/Miku0139oao/aster-core/tunnel"
)

// prefetchProviders downloads the providers of cfg that have no local copy yet
// and waits for all of them. Call it while the previous configuration still
// handles traffic: the downloads use its proxies, and new connections do not
// have to wait for them.
func prefetchProviders(cfg *config.Config) {
	proxies := tunnel.Proxies()

	var wg sync.WaitGroup
	// Subscriptions may answer differently depending on the user agent, and the
	// one of cfg is not in effect yet.
	if cfg.General.GlobalUA == mihomoHttp.UA() {
		wg.Go(func() {
			forEachProvider(cfg.Providers, func(provider P.ProxyProvider) { prefetchProvider(provider, proxies) })
		})
	}
	forEachProvider(cfg.RuleProviders, func(provider P.RuleProvider) { prefetchProvider(provider, proxies) })
	wg.Wait()
}

// prefetchProvider downloads provider through the running configuration, which
// uses proxies. Nothing is downloaded here when the provider asks for a proxy
// that only exists in the new configuration. Such an attempt would always fail,
// and a failed one delays the next until some time after the reload.
func prefetchProvider(provider P.Provider, proxies map[string]C.Proxy) {
	prefetcher, ok := provider.(interface{ Prefetch() error })
	if !ok {
		return
	}
	if source, ok := provider.(interface{ Vehicle() P.Vehicle }); ok {
		if name := source.Vehicle().Proxy(); name != "" {
			if _, exist := proxies[name]; !exist {
				return
			}
		}
	}
	if err := prefetcher.Prefetch(); err != nil {
		log.Warnln("[Provider] %s could not be downloaded before the reload: %s", provider.Name(), err)
	}
}

func loadProvider[T P.Provider](providers map[string]T) {
	forEachProvider(providers, func(pv T) {
		name := pv.Name()
		if pv.VehicleType() == P.Compatible {
			log.Infoln("Start initial compatible provider %s", name)
		} else {
			log.Infoln("Start initial provider %s", name)
		}

		if err := pv.Initial(); err != nil {
			switch pv.Type() {
			case P.Proxy:
				log.Errorln("initial proxy provider %s error: %v", name, err)
			case P.Rule:
				log.Errorln("initial rule provider %s error: %v", name, err)
			}
		}
	})
}

// forEachProvider runs fn for all providers, up to concurrentCount at a time,
// and returns when all calls have ended.
func forEachProvider[T P.Provider](providers map[string]T, fn func(T)) {
	var wg sync.WaitGroup
	slots := make(chan struct{}, concurrentCount)
	for _, pv := range providers {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			fn(pv)
		})
	}
	wg.Wait()
}
