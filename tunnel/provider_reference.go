package tunnel

// RuleProviderReferenced exposes the package-level reference check on the
// production tunnel type. The TUN listener's kernel-direct update guard
// type-asserts its tunnel for this method so unreferenced rule-provider
// refreshes cannot flush learned DIRECT/PROXY state.
func (t tunnel) RuleProviderReferenced(name string) bool {
	return RuleProviderReferenced(name)
}

var _ interface {
	RuleProviderReferenced(string) bool
} = Tunnel
