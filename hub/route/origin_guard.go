package route

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/metacubex/chi/render"
	"github.com/metacubex/http"
)

// maxReportedHeaderLength bounds the part of a refused header that is repeated in
// the error message.
const maxReportedHeaderLength = 200

// localHostSuffixes are the name spaces reserved for, or commonly used by, private
// networks. Public DNS does not delegate them.
var localHostSuffixes = []string{".localhost", ".local", ".lan", ".home.arpa", ".internal"}

// originAllowed reports whether r may use the API judging by the browser origin
// it was sent from. A nil AllowOrigins allows every origin, an empty one only the
// origin of the controller itself. Requests without an origin are allowed unless
// the browser marked them as cross-site.
func (c Cors) originAllowed(r *http.Request) bool {
	if c.AllowOrigins == nil || slices.Contains(c.AllowOrigins, "*") {
		return true
	}

	origins := r.Header.Values("Origin")
	if len(origins) > 1 {
		return false
	}
	origin := ""
	if len(origins) == 1 {
		origin = strings.ToLower(origins[0])
	}
	// An opaque origin identifies nobody, so no list entry can stand for it.
	if origin == "null" {
		return false
	}

	// Pages cannot set this header. It keeps a dashboard working behind a proxy
	// that rewrites Host. Browsers omit it for some requests, so its absence means
	// nothing.
	fetchSite := strings.ToLower(r.Header.Get("Sec-Fetch-Site"))
	if fetchSite == "same-origin" || fetchSite == "none" {
		return true
	}
	if origin == "" {
		return fetchSite != "cross-site"
	}
	return originMatchesHost(origin, r.Host) || originListed(c.AllowOrigins, origin)
}

// guard rejects requests whose origin is not allowed with 403. CORS headers alone
// only hide the response from the page; they stop neither websockets nor requests
// that need no preflight.
func (c Cors) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c.originAllowed(r) {
			next.ServeHTTP(w, r)
			return
		}
		message := "cross-site request without an origin is not allowed by external-controller-cors.allow-origins"
		if origin := strings.Join(r.Header.Values("Origin"), ", "); origin != "" {
			message = fmt.Sprintf("origin %q is not allowed by external-controller-cors.allow-origins", shortenHeader(origin))
		}
		render.Status(r, http.StatusForbidden)
		render.JSON(w, r, newError(message))
	})
}

// hostGuard rejects requests for foreign host names with 403 when no secret is
// set. IP addresses, local names and hosts listed in cors are accepted. With a
// secret the middleware does nothing.
func hostGuard(secret string, cors Cors) func(http.Handler) http.Handler {
	if secret != "" {
		return func(next http.Handler) http.Handler { return next }
	}
	listed := newListedHosts(cors.AllowOrigins)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			host := hostWithoutPort(r.Host)
			if r.Host == "" || isLocalHost(host) || listed.contains(host) {
				next.ServeHTTP(w, r)
				return
			}
			render.Status(r, http.StatusForbidden)
			render.JSON(w, r, newError(fmt.Sprintf(
				"host %q is not allowed while the controller has no secret: set secret, or add the origin to external-controller-cors.allow-origins",
				shortenHeader(r.Host),
			)))
		})
	}
}

// originWildcard is a list entry split at its "*", which stands for any number of
// characters. Matching follows the CORS middleware.
type originWildcard struct {
	prefix string
	suffix string
}

func (w originWildcard) match(s string) bool {
	return len(s) >= len(w.prefix)+len(w.suffix) && strings.HasPrefix(s, w.prefix) && strings.HasSuffix(s, w.suffix)
}

// originListed reports whether the lower-case origin matches an entry of allowed.
func originListed(allowed []string, origin string) bool {
	for _, entry := range allowed {
		entry = strings.ToLower(entry)
		prefix, suffix, hasWildcard := strings.Cut(entry, "*")
		if hasWildcard {
			if (originWildcard{prefix: prefix, suffix: suffix}).match(origin) {
				return true
			}
		} else if entry == origin {
			return true
		}
	}
	return false
}

// originMatchesHost reports whether the lower-case origin names the host the
// request was sent to. The default port of the origin's scheme may be missing on
// either side.
func originMatchesHost(origin, host string) bool {
	scheme, authority, _ := strings.Cut(origin, "://")
	var defaultPort string
	switch scheme {
	case "http":
		defaultPort = ":80"
	case "https":
		defaultPort = ":443"
	default:
		return false
	}
	authority = strings.TrimSuffix(authority, defaultPort)
	return authority != "" && authority == strings.TrimSuffix(strings.ToLower(host), defaultPort)
}

// listedHosts holds the hosts of the allowed origins.
type listedHosts struct {
	names     map[string]struct{}
	wildcards []originWildcard
}

func newListedHosts(origins []string) listedHosts {
	hosts := listedHosts{names: make(map[string]struct{}, len(origins))}
	for _, origin := range origins {
		// Only one wildcard is supported; an entry with more matches no origin.
		if strings.Count(origin, "*") > 1 {
			continue
		}
		host := origin
		if _, rest, found := strings.Cut(origin, "://"); found {
			host = rest
		}
		host, _, _ = strings.Cut(host, "/")
		prefix, suffix, hasWildcard := strings.Cut(hostWithoutPort(host), "*")
		if hasWildcard && suffix != "" {
			hosts.wildcards = append(hosts.wildcards, originWildcard{prefix: prefix, suffix: suffix})
			continue
		}
		// A name with an open end could belong to any domain, so a trailing wildcard
		// only covers the port. This also keeps "*" from being taken for a host.
		if prefix != "" {
			hosts.names[prefix] = struct{}{}
		}
	}
	return hosts
}

func (h listedHosts) contains(host string) bool {
	if _, ok := h.names[host]; ok {
		return true
	}
	return slices.ContainsFunc(h.wildcards, func(w originWildcard) bool { return w.match(host) })
}

// hostWithoutPort returns the lower-case host of a Host header without its port
// and one trailing dot. The brackets around an IPv6 address are kept.
func hostWithoutPort(hostport string) string {
	host := strings.ToLower(hostport)
	colon := strings.LastIndexByte(host, ':')
	// Several colons without brackets are an IPv6 address that has no port.
	if colon > strings.LastIndexByte(host, ']') && (host[0] == '[' || strings.IndexByte(host, ':') == colon) {
		host = host[:colon]
	}
	return strings.TrimSuffix(host, ".")
}

// isLocalHost reports whether host, as returned by hostWithoutPort, is an IP
// address or a name that is only resolved locally. Other names may be pointed at
// this controller by whoever owns the domain.
func isLocalHost(host string) bool {
	address := host
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		address = host[1 : len(host)-1]
	}
	if _, err := netip.ParseAddr(address); err == nil {
		return true
	}
	// Names without a dot, such as localhost and container names.
	if host != "" && !strings.ContainsAny(host, ".:[]") {
		return true
	}
	return slices.ContainsFunc(localHostSuffixes, func(suffix string) bool { return strings.HasSuffix(host, suffix) })
}

func shortenHeader(value string) string {
	if len(value) > maxReportedHeaderLength {
		return value[:maxReportedHeaderLength]
	}
	return value
}
