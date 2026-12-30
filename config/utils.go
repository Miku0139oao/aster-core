package config

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"

	"github.com/Miku0139oao/aster-core/adapter/outboundgroup"
	C "github.com/Miku0139oao/aster-core/constant"
	P "github.com/Miku0139oao/aster-core/constant/provider"
)

// sortedKeys returns the keys of m in ascending order. Parsing a map in this
// order always finds the same problem first.
func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}

// itemName returns the name of a list item for messages. Names are decoded
// weakly, so a plain number is a name too.
func itemName(mapping map[string]any) string {
	switch name := mapping["name"].(type) {
	case string:
		return name
	case int, int64, uint64, float64:
		return fmt.Sprint(name)
	default:
		return ""
	}
}

// itemError adds the position in the config file, counted from 0, and the name
// of a list item to err.
func itemError(kind string, index int, name string, err error) error {
	if name == "" {
		return fmt.Errorf("%s %d: %w", kind, index, err)
	}
	return fmt.Errorf("%s %d [%s]: %w", kind, index, name, err)
}

// proxyGroupItem is a proxy group from the config file.
type proxyGroupItem struct {
	// index is the position in the config file, which sorting does not change.
	index  int
	config map[string]any
	option outboundgroup.GroupCommonOption
}

// proxyGroupContext holds what the proxy groups of a configuration refer to.
type proxyGroupContext struct {
	proxies   map[string]C.Proxy
	providers map[string]P.ProxyProvider
	// groupNames holds every group, including those that are not created yet.
	groupNames map[string]struct{}
	// providersFailed is set when providers exist but none could be parsed.
	providersFailed bool
}

// providerNames lists the providers a group can use. Creating a group adds a
// provider with its name, which is not one of them.
func (c *proxyGroupContext) providerNames() []string {
	return slices.DeleteFunc(sortedKeys(c.providers), func(name string) bool {
		_, isGroup := c.groupNames[name]
		return isGroup
	})
}

// checkReferences reports the members of the group at path that do not exist and
// returns the mapping to create the group from. When issues were recorded, the
// mapping has a stand-in for the missing members, so that the rest of the group
// is checked as well.
func (c *proxyGroupContext) checkReferences(group proxyGroupItem, path string, issues *issueCollector) (map[string]any, error) {
	option := group.option
	proxyNames := func() []string {
		return append(sortedKeys(c.proxies), sortedKeys(c.groupNames)...)
	}
	complete := true

	members := make([]string, 0, len(option.Proxies)+1)
	for i, name := range option.Proxies {
		if _, ok := c.proxies[name]; ok {
			members = append(members, name)
			continue
		}
		complete = false
		missing := &notFoundError{kindProxy, name, fmt.Sprintf("proxy [%s] not found", name), proxyNames}
		if err := issues.failItem(elementPath(path+".proxies", i), option.Name, missing); err != nil {
			return nil, err
		}
	}

	use := make([]string, 0, len(option.Use))
	if option.IncludeAll || option.IncludeAllProviders {
		// The group takes every provider, whatever is listed.
		complete = complete && !c.providersFailed
	} else {
		for i, name := range option.Use {
			if _, ok := c.providers[name]; ok {
				use = append(use, name)
				continue
			}
			complete = false
			missing := &notFoundError{
				kindProxyProvider, name, fmt.Sprintf("proxy provider [%s] not found", name),
				c.providerNames,
			}
			if err := issues.failItem(elementPath(path+".use", i), option.Name, missing); err != nil {
				return nil, err
			}
		}
	}

	emptyFallback := option.EmptyFallback
	if emptyFallback != "" {
		_, isProxy := c.proxies[emptyFallback]
		// A group is rejected here, but not for being missing.
		_, isGroup := c.groupNames[emptyFallback]
		if !isProxy && !isGroup {
			complete = false
			missing := &notFoundError{
				kindProxy, emptyFallback, fmt.Sprintf("empty fallback proxy [%s] not found", emptyFallback),
				func() []string { return sortedKeys(c.proxies) },
			}
			if err := issues.failItem(path+".empty-fallback", option.Name, missing); err != nil {
				return nil, err
			}
			emptyFallback = ""
		}
	}

	if complete {
		return group.config, nil
	}
	config := maps.Clone(group.config)
	config["proxies"] = append(members, "COMPATIBLE")
	config["use"] = use
	config["empty-fallback"] = emptyFallback
	return config, nil
}

// Check if ProxyGroups form DAG(Directed Acyclic Graph), and return all ProxyGroups sorted by dependency order.
// The names of the groups must be unique.
// If loop is detected, return an error with location of loop.
func proxyGroupsDagSort(groups []proxyGroupItem) ([]proxyGroupItem, error) {
	type graphNode struct {
		indegree int
		// the element of `groups`, nil if the name is not a group
		group *proxyGroupItem
		// `outdegree` and `from` are used in loop locating
		outdegree int
		from      []string
	}

	graph := make(map[string]*graphNode)

	// Step 1.1 build dependency graph
	for i := range groups {
		group := &groups[i]
		if node, ok := graph[group.option.Name]; ok {
			node.group = group
		} else {
			graph[group.option.Name] = &graphNode{group: group}
		}

		for _, proxy := range group.option.Proxies {
			if node, ex := graph[proxy]; ex {
				node.indegree++
			} else {
				graph[proxy] = &graphNode{indegree: 1}
			}
		}
	}
	// Step 1.2 Topological Sort
	// topological index of **ProxyGroup**
	index := 0
	sorted := make([]proxyGroupItem, len(groups))
	queue := make([]string, 0)
	for i := range groups {
		// in the beginning, put nodes that have `node.indegree == 0` into queue.
		// Only groups qualify: any other name is in the graph because a group refers to it.
		if name := groups[i].option.Name; graph[name].indegree == 0 {
			queue = append(queue, name)
		}
	}
	// every element in queue have indegree == 0
	for ; len(queue) > 0; queue = queue[1:] {
		name := queue[0]
		node := graph[name]
		if node.group != nil {
			index++
			sorted[len(sorted)-index] = *node.group

			for _, proxy := range node.group.option.Proxies {
				child := graph[proxy]
				child.indegree--
				if child.indegree == 0 {
					queue = append(queue, proxy)
				}
			}
		}
		delete(graph, name)
	}

	// no loop is detected, return sorted ProxyGroup
	if len(graph) == 0 {
		return sorted, nil
	}

	// if loop is detected, locate the loop and throw an error
	// Step 2.1 rebuild the graph, fill `outdegree` and `from` filed
	for name, node := range graph {
		if node.group == nil {
			continue
		}

		for _, proxy := range node.group.option.Proxies {
			node.outdegree++
			child := graph[proxy]
			if child.from == nil {
				child.from = make([]string, 0, child.indegree)
			}
			child.from = append(child.from, name)
		}
	}
	// Step 2.2 remove nodes outside the loop. so that we have only the loops remain in `graph`
	queue = make([]string, 0)
	// initialize queue with node have outdegree == 0
	for name, node := range graph {
		if node.outdegree == 0 {
			queue = append(queue, name)
		}
	}
	// every element in queue have outdegree == 0
	for ; len(queue) > 0; queue = queue[1:] {
		name := queue[0]
		node := graph[name]
		for _, f := range node.from {
			graph[f].outdegree--
			if graph[f].outdegree == 0 {
				queue = append(queue, f)
			}
		}
		delete(graph, name)
	}
	// Step 2.3 report the elements in loop
	loopElements := make([]string, 0, len(graph))
	for name := range graph {
		loopElements = append(loopElements, name)
		delete(graph, name)
	}
	slices.Sort(loopElements)
	return nil, fmt.Errorf("loop is detected in ProxyGroup, please check following ProxyGroups: %v", loopElements)
}

// validateDialerProxies checks if all dialer-proxy references are valid. paths
// holds the location of the proxies that are defined in the config file.
func validateDialerProxies(proxies map[string]C.Proxy, paths map[string]string, issues *issueCollector) error {
	graph := make(map[string]string) // proxy name -> dialer-proxy name
	dialerPath := func(name string) string {
		if path, ok := paths[name]; ok {
			return path + ".dialer-proxy"
		}
		return "proxies"
	}

	// collect all proxies with dialer-proxy configured
	for _, name := range sortedKeys(proxies) {
		dialerProxy := proxies[name].ProxyInfo().DialerProxy
		if dialerProxy == "" {
			continue
		}

		// validate each dialer-proxy reference
		if _, exist := proxies[dialerProxy]; !exist {
			missing := &notFoundError{
				kindProxy, dialerProxy, fmt.Sprintf("proxy [%s] dialer-proxy [%s] not found", name, dialerProxy),
				func() []string { return sortedKeys(proxies) },
			}
			if err := issues.failItem(dialerPath(name), "", missing); err != nil {
				return err
			}
			continue
		}

		// build dependency graph
		graph[name] = dialerProxy
	}

	// detect cycles in the dialer-proxy dependency graph
	err := validateDialerProxiesHasCycle(graph)
	if err == nil {
		return nil
	}
	path := "proxies"
	var cycle *dialerCycleError
	if errors.As(err, &cycle) {
		path = dialerPath(cycle.proxy)
	}
	return issues.fail(path, "", "", err)
}

// dialerCycleError reports a proxy whose chain of dialer proxies never ends.
type dialerCycleError struct {
	proxy string
}

func (e *dialerCycleError) Error() string {
	return fmt.Sprintf("proxy [%s] has circular dialer-proxy dependency", e.proxy)
}

// validateDialerProxiesHasCycle detects a cycle in the dialer-proxy dependency
// graph, where graph maps a proxy name to the name of its dialer-proxy.
//
// Every proxy has at most one dialer-proxy, so each chain is linear: walk it
// once and remember the outcome.  Reaching a proxy that is on the current walk
// means a cycle; reaching one an earlier walk already proved acyclic means this
// chain is acyclic as well.  This keeps both time and memory linear in the
// number of proxies instead of quadratic.
func validateDialerProxiesHasCycle(graph map[string]string) error {
	const (
		onPath  uint8 = iota + 1 // currently being walked
		acyclic                  // walk that passed through it found no cycle
	)
	state := make(map[string]uint8, len(graph))
	path := make([]string, 0, len(graph))
	for _, name := range sortedKeys(graph) {
		path = path[:0]
		for current, ok := name, true; ok && state[current] != acyclic; current, ok = graph[current] {
			if state[current] == onPath {
				return &dialerCycleError{proxy: name}
			}
			state[current] = onPath
			path = append(path, current)
		}
		for _, p := range path {
			state[p] = acyclic
		}
	}

	return nil
}

func verifyIP6() bool {
	if skip, _ := strconv.ParseBool(os.Getenv("SKIP_SYSTEM_IPV6_CHECK")); skip {
		return true
	}
	if iAddrs, err := net.InterfaceAddrs(); err == nil {
		for _, addr := range iAddrs {
			if prefix, err := netip.ParsePrefix(addr.String()); err == nil {
				if addr := prefix.Addr().Unmap(); addr.Is6() && addr.IsGlobalUnicast() {
					return true
				}
			}
		}
	} else {
		// eg: Calling net.InterfaceAddrs() fails on Android SDK 30
		// https://github.com/golang/go/issues/40569
		return true // just ignore
	}
	return false
}
