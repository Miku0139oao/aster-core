//go:build android && cmfa

package dns

import (
	"sync"

	"github.com/Miku0139oao/aster-core/component/resolver"
)

var (
	systemResolverMu sync.RWMutex
	systemResolver   []dnsClient
)

func FlushCacheWithDefaultResolver() {
	resolver.ClearCache()
	resolver.ResetConnection()
}

func UpdateSystemDNS(addr []string) {
	var clients []dnsClient
	if len(addr) > 0 {
		ns := make([]NameServer, 0, len(addr))
		for _, d := range addr {
			ns = append(ns, NameServer{Addr: d})
		}
		clients = transform(ns, nil)
	}

	systemResolverMu.Lock()
	systemResolver = clients
	systemResolverMu.Unlock()
}

func systemResolverSnapshot() []dnsClient {
	systemResolverMu.RLock()
	defer systemResolverMu.RUnlock()
	if len(systemResolver) == 0 {
		return nil
	}
	clients := make([]dnsClient, len(systemResolver))
	copy(clients, systemResolver)
	return clients
}

func (c *systemClient) getDnsClients() ([]dnsClient, error) {
	return systemResolverSnapshot(), nil
}

func (c *systemClient) ResetConnection() {
	for _, r := range systemResolverSnapshot() {
		r.ResetConnection()
	}
}
