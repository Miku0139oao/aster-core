package route

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	N "github.com/Miku0139oao/aster-core/common/net"
	"github.com/Miku0139oao/aster-core/common/utils"
	"github.com/Miku0139oao/aster-core/component/ca"
	"github.com/Miku0139oao/aster-core/component/ech"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"
	"github.com/Miku0139oao/aster-core/ntp"
	"github.com/Miku0139oao/aster-core/tunnel/statistic"

	"github.com/metacubex/chi"
	"github.com/metacubex/chi/cors"
	"github.com/metacubex/chi/middleware"
	"github.com/metacubex/chi/render"
	"github.com/metacubex/http"
	"github.com/metacubex/tls"
)

var (
	uiPath = ""

	httpServer *http.Server
	tlsServer  *http.Server
	unixServer *http.Server
	pipeServer *http.Server
	httpListen net.Listener
	tlsListen  net.Listener
	unixListen net.Listener
	pipeListen net.Listener
	serverMu   sync.Mutex
	serverGen  uint64

	// Connections hijacked for websocket streams are no longer owned by
	// net/http.Server, so Server.Close on reload leaves their handlers (and
	// log/traffic subscriptions) running forever. Track them so ReCreateServer
	// can close them explicitly.
	hijackedMu          sync.Mutex
	hijackedConnections = make(map[net.Conn]struct{})

	embedMode = false
)

// controllerMaxHeaderBytes bounds the headers of one request.
const controllerMaxHeaderBytes = 64 << 10

// Time limits of the controller. They are variables so that tests can shorten
// them; servers and routers keep the values they were created with.
var (
	controllerReadHeaderTimeout = N.ReadHeaderTimeout
	controllerIdleTimeout       = 120 * time.Second
	controllerBodyTimeout       = 30 * time.Second
)

func SetEmbedMode(embed bool) {
	serverMu.Lock()
	defer serverMu.Unlock()
	embedMode = embed
}

type Traffic struct {
	Up        int64 `json:"up"`
	Down      int64 `json:"down"`
	UpTotal   int64 `json:"upTotal"`
	DownTotal int64 `json:"downTotal"`
}

type Memory struct {
	Inuse   uint64 `json:"inuse"`
	OSLimit uint64 `json:"oslimit"` // maybe we need it in the future
}

type Config struct {
	Addr           string
	TLSAddr        string
	UnixAddr       string
	PipeAddr       string
	RoutingMark    int
	Secret         string
	Certificate    string
	PrivateKey     string
	ClientAuthType string
	ClientAuthCert string
	EchKey         string
	DohServer      string
	IsDebug        bool
	Cors           Cors
	// AsterConfigured reports that the configuration has an aster section, even
	// when activating it failed.
	AsterConfigured bool
}

type Cors struct {
	// AllowOrigins lists the origins that may use the API. Nil allows every
	// origin, an empty list only the origin of the controller itself.
	AllowOrigins        []string
	AllowPrivateNetwork bool
}

func (c Cors) Apply(r chi.Router) {
	options := cors.Options{
		AllowedOrigins:      c.AllowOrigins,
		AllowedMethods:      []string{"GET", "POST", "PUT", "PATCH", "DELETE"},
		AllowedHeaders:      []string{"Content-Type", "Authorization"},
		ExposedHeaders:      []string{headerRestartRequired, headerWarning},
		AllowPrivateNetwork: c.AllowPrivateNetwork,
		MaxAge:              300,
	}
	if c.AllowOrigins != nil && len(c.AllowOrigins) == 0 {
		// The middleware takes an empty list for an unset one and allows everything.
		options.AllowOriginFunc = func(*http.Request, string) bool { return false }
	}
	r.Use(cors.New(options).Handler)
}

// trackHijackedConn registers conn so a later ReCreateServer closes it.
// generation identifies the server generation that accepted the request; if a
// reload already retired that generation, conn is closed immediately instead
// of being stored. The old http.Server is still accepting requests between
// ReCreateServer's snapshot and its Close, and Server.Close does not close
// hijacked connections, so storing such a conn would leak its handler until
// the next reload.
func trackHijackedConn(conn net.Conn, generation uint64) func() {
	// Lock order: serverMu before hijackedMu. ReCreateServer bumps serverGen
	// and drains hijackedConnections under the same locks, so the generation
	// check and the insertion are atomic with respect to a reload.
	serverMu.Lock()
	if generation != serverGen {
		serverMu.Unlock()
		_ = conn.Close()
		return func() {}
	}
	hijackedMu.Lock()
	hijackedConnections[conn] = struct{}{}
	hijackedMu.Unlock()
	serverMu.Unlock()
	return func() {
		hijackedMu.Lock()
		delete(hijackedConnections, conn)
		hijackedMu.Unlock()
	}
}

// hijackedGeneration returns the server generation that accepted r. Handlers
// invoked outside a router (tests) fall back to the current generation.
func hijackedGeneration(r *http.Request) uint64 {
	if generation, ok := r.Context().Value(CtxKeyServerGeneration).(uint64); ok {
		return generation
	}
	serverMu.Lock()
	defer serverMu.Unlock()
	return serverGen
}

// detachHijackedConnections removes every tracked hijacked connection from the
// registry and returns it so the caller can close it outside hijackedMu.
func detachHijackedConnections() []net.Conn {
	hijackedMu.Lock()
	defer hijackedMu.Unlock()
	conns := make([]net.Conn, 0, len(hijackedConnections))
	for conn := range hijackedConnections {
		conns = append(conns, conn)
		delete(hijackedConnections, conn)
	}
	return conns
}

func ReCreateServer(cfg *Config) {
	cloned := *cfg
	// Clone keeps the difference between a nil and an empty list.
	cloned.Cors.AllowOrigins = slices.Clone(cfg.Cors.AllowOrigins)
	for _, warning := range unauthenticatedControllerWarnings(&cloned) {
		log.Warnln("%s", warning)
	}
	serverMu.Lock()
	serverGen++
	generation := serverGen
	conns := detachHijackedConnections()
	serverMu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
	go start(&cloned, generation)
	go startTLS(&cloned, generation)
	go startUnix(&cloned, generation)
	if inbound.SupportNamedPipe {
		go startPipe(&cloned, generation)
	}
}

// unauthenticatedControllerWarnings describes the listeners of cfg that anyone who
// can connect to them may use. Unix sockets and named pipes are protected by the
// permissions of the operating system and are not reported.
func unauthenticatedControllerWarnings(cfg *Config) []string {
	if cfg.Secret != "" {
		return nil
	}

	var warnings []string
	warn := func(key, address string) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			port = "9090"
		}
		if ip := net.ParseIP(host); host == "localhost" || (ip != nil && ip.IsLoopback()) {
			warnings = append(warnings, fmt.Sprintf(
				"%s %s has no secret: programs and browsers on this machine can control the core, set secret to require authentication",
				key, address,
			))
			return
		}
		warnings = append(warnings, fmt.Sprintf(
			"%s %s accepts connections from the network without a secret: anyone who can reach it can read the configuration and take control of the core. Set \"secret: <long random text>\", or allow only this machine with \"%s: %s\"",
			key, address, key, net.JoinHostPort("127.0.0.1", port),
		))
	}
	if cfg.Addr != "" {
		warn("external-controller", cfg.Addr)
	}
	// Clients with a verified certificate are already authenticated.
	if cfg.TLSAddr != "" && controllerClientAuth(cfg) != tls.RequireAndVerifyClientCert {
		warn("external-controller-tls", cfg.TLSAddr)
	}
	if len(warnings) > 0 && cfg.AsterConfigured {
		warnings = append(warnings, "the configuration has an aster section but the controller has no secret: "+
			"the API can only reload the current configuration file, and its other functions stay open to everyone who can connect. Set secret to protect them")
	}
	return warnings
}

// controllerClientAuth returns how the TLS listener treats client certificates.
func controllerClientAuth(cfg *Config) tls.ClientAuthType {
	clientAuth := ca.ClientAuthTypeFromString(cfg.ClientAuthType)
	if len(cfg.ClientAuthCert) > 0 && clientAuth == tls.NoClientCert {
		return tls.RequireAndVerifyClientCert
	}
	return clientAuth
}

// SetUIPath sets the directory served at /ui for routers created afterwards. An
// empty path turns the UI off, and so does a directory that contains the files of
// the core, because /ui needs no authentication.
func SetUIPath(path string) {
	serverMu.Lock()
	defer serverMu.Unlock()
	if path == "" {
		uiPath = ""
		return
	}
	if C.Path.ContainsCoreFiles(path) {
		uiPath = ""
		log.Errorln("external-ui %q contains the configuration directory, /ui is disabled. Use a directory of its own, for example \"external-ui: ui\"", path)
		return
	}
	uiPath = C.Path.Resolve(path)
}

// newControllerServer returns the server every controller listener uses. It sets
// neither a read nor a write timeout, because /logs, /traffic and similar requests
// stay open; requestBodyDeadline covers request bodies instead.
func newControllerServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: controllerReadHeaderTimeout,
		IdleTimeout:       controllerIdleTimeout,
		MaxHeaderBytes:    controllerMaxHeaderBytes,
	}
}

// requestBodyDeadline limits how long a client may take to send a request body.
// The limit ends when the body has been read to its end or closed, so it does not
// apply to the work a handler does afterwards. A handler that returns without
// reading the body leaves it in place, because the server then reads the rest of
// the body before it sends the response.
func requestBodyDeadline(timeout time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ContentLength == 0 || r.Body == nil || r.Body == http.NoBody {
				next.ServeHTTP(w, r)
				return
			}
			// Errors only mean that the connection has no deadlines.
			controller := http.NewResponseController(w)
			_ = controller.SetReadDeadline(time.Now().Add(timeout))
			r.Body = &deadlineBody{
				ReadCloser:    r.Body,
				clearDeadline: sync.OnceFunc(func() { _ = controller.SetReadDeadline(time.Time{}) }),
			}
			next.ServeHTTP(w, r)
		})
	}
}

// deadlineBody removes the read deadline once nothing more is read from the body.
type deadlineBody struct {
	io.ReadCloser
	clearDeadline func()
}

func (b *deadlineBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.clearDeadline()
	}
	return n, err
}

func (b *deadlineBody) Close() error {
	err := b.ReadCloser.Close()
	b.clearDeadline()
	return err
}

func routeNotFound(w http.ResponseWriter, r *http.Request) {
	render.Status(r, http.StatusNotFound)
	render.JSON(w, r, ErrNotFound)
}

func routeMethodNotAllowed(w http.ResponseWriter, r *http.Request) {
	if methods := allowedMethods(r); len(methods) > 0 {
		w.Header().Set("Allow", strings.Join(methods, ", "))
	}
	render.Status(r, http.StatusMethodNotAllowed)
	render.JSON(w, r, newError("Method not allowed"))
}

// routeMethods lists the methods the router knows.
var routeMethods = []string{
	http.MethodGet,
	http.MethodHead,
	http.MethodPost,
	http.MethodPut,
	http.MethodPatch,
	http.MethodDelete,
	http.MethodConnect,
	http.MethodOptions,
	http.MethodTrace,
}

// allowedMethods returns the methods that have a handler for the path of r. It is
// only meaningful while the router refuses the method of r.
func allowedMethods(r *http.Request) []string {
	rctx := chi.RouteContext(r.Context())
	// A method the router does not know is refused before the path is looked at.
	if rctx == nil || rctx.Routes == nil || !slices.Contains(routeMethods, r.Method) {
		return nil
	}

	// A mount accepts every method for its own path, so matching from the root
	// would allow all of them. Follow the mounts the request went through and ask
	// the router behind them.
	routes := rctx.Routes
	mounts := rctx.RoutePatterns
	// A router mounted at "/" has the same path as the routes next to the mount.
	// Matching from the router that has both finds the methods of either.
	for len(mounts) > 0 && mounts[len(mounts)-1] == "/*" {
		mounts = mounts[:len(mounts)-1]
	}
	for _, pattern := range mounts {
		if routes = mountedRoutes(routes, pattern); routes == nil {
			return nil
		}
	}

	path := rctx.RoutePath
	if path == "" {
		path = r.URL.RawPath
	}
	if path == "" {
		path = r.URL.Path
	}
	var methods []string
	for _, method := range routeMethods {
		if routes.Match(chi.NewRouteContext(), method, path) {
			methods = append(methods, method)
		}
	}
	return methods
}

// mountedRoutes returns the router that is mounted at pattern, or nil. A mount is
// registered as "/path", "/path/" and "/path/*", but only the last one knows its
// router.
func mountedRoutes(routes chi.Routes, pattern string) chi.Routes {
	path := mountPath(pattern)
	for _, route := range routes.Routes() {
		if route.SubRoutes != nil && mountPath(route.Pattern) == path {
			return route.SubRoutes
		}
	}
	return nil
}

func mountPath(pattern string) string {
	return strings.TrimSuffix(strings.TrimSuffix(pattern, "/*"), "/")
}

// asterRoutePolicy describes the listener a router is built for.
type asterRoutePolicy struct {
	adminAllowed bool
	secure       bool
	// checkHost is set for TCP and TLS listeners that do not require a verified
	// client certificate. Without a secret their API only answers local names.
	checkHost bool
	// asterConfigured mirrors Config.AsterConfigured.
	asterConfigured bool
}

func router(isDebug bool, secret string, dohServer string, cors Cors, asterPolicy asterRoutePolicy) *chi.Mux {
	serverMu.Lock()
	generation := serverGen
	serverMu.Unlock()
	return routerForGeneration(isDebug, secret, dohServer, cors, asterPolicy, generation)
}

// routerForGeneration builds the controller router for the http.Server of the
// given generation. The generation is carried in each request context so
// websocket handlers can register their hijacked connections against the
// server that accepted them.
func routerForGeneration(isDebug bool, secret string, dohServer string, cors Cors, asterPolicy asterRoutePolicy, generation uint64) *chi.Mux {
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := context.WithValue(r.Context(), CtxKeyServerGeneration, generation)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	})
	r.Use(requestBodyDeadline(controllerBodyTimeout))
	cors.Apply(r)
	// Groups and mounted routers copy these handlers when they are created.
	r.NotFound(routeNotFound)
	r.MethodNotAllowed(routeMethodNotAllowed)
	addAsterRoutes(r, asterPolicy)
	r.Group(func(r chi.Router) {
		r.Use(cors.guard)
		if asterPolicy.checkHost {
			r.Use(hostGuard(secret, cors))
		}
		if secret != "" {
			r.Use(authentication(secret))
		}
		if isDebug {
			r.Mount("/debug", func() http.Handler {
				r := chi.NewRouter()
				r.Put("/gc", func(w http.ResponseWriter, r *http.Request) {
					// Immediate return-to-OS. The idle scavenger only runs
					// runtime.GC() and lets the background scavenger finish.
					debug.FreeOSMemory()
				})
				handler := middleware.Profiler
				r.Mount("/", handler())
				return r
			}())
		}
		r.Get("/", hello)
		r.Get("/logs", getLogs)
		r.Get("/traffic", traffic)
		r.Get("/memory", memory)
		r.Get("/version", version)
		r.Mount("/configs", configRouter(configAccess{
			authenticated:   secret != "",
			asterConfigured: asterPolicy.asterConfigured,
		}))
		r.Group(func(r chi.Router) {
			r.Use(compressResponses)
			r.Mount("/proxies", proxyRouter())
			r.Mount("/group", groupRouter())
			r.Mount("/rules", ruleRouter())
			r.Mount("/providers/proxies", proxyProviderRouter())
			r.Mount("/providers/rules", ruleProviderRouter())
		})
		r.Mount("/connections", connectionRouter())
		r.Mount("/cache", cacheRouter())
		r.Mount("/dns", dnsRouter())
		r.Mount("/storage", storageRouter())
		r.Mount("/api/aster", trafficControlRouter())
		if !embedMode { // disallow restart in embed mode
			r.Mount("/restart", restartRouter())
		}
		r.Mount("/upgrade", upgradeRouter())
		addExternalRouters(r)
	})

	if uiPath != "" {
		r.Group(func(r chi.Router) {
			fs := http.StripPrefix("/ui", http.FileServer(http.Dir(uiPath)))
			r.Get("/ui", http.RedirectHandler("/ui/", http.StatusTemporaryRedirect).ServeHTTP)
			r.With(compressResponses).Get("/ui/*", fs.ServeHTTP)
		})
	}
	if len(dohServer) > 0 && dohServer[0] == '/' {
		r.Mount(dohServer, dohRouter())
	}

	return r
}

func start(cfg *Config, generation uint64) {
	serverMu.Lock()
	if generation != serverGen {
		serverMu.Unlock()
		return
	}
	if httpServer != nil {
		_ = httpServer.Close()
		httpServer = nil
	}
	if httpListen != nil {
		_ = httpListen.Close()
		httpListen = nil
	}

	if len(cfg.Addr) == 0 {
		serverMu.Unlock()
		return
	}
	lc := inbound.NewListenConfig()
	lc.SetRouteMark(cfg.RoutingMark)
	l, err := lc.Listen(context.Background(), "tcp", cfg.Addr)
	if err != nil {
		serverMu.Unlock()
		log.Errorln("External controller listen error: %s", err)
		return
	}
	server := newControllerServer(routerForGeneration(cfg.IsDebug, cfg.Secret, cfg.DohServer, cfg.Cors, asterRoutePolicy{
		adminAllowed:    isLoopbackAddress(l.Addr()),
		checkHost:       true,
		asterConfigured: cfg.AsterConfigured,
	}, generation))
	httpServer = server
	httpListen = l
	serverMu.Unlock()
	log.Infoln("RESTful API listening at: %s", l.Addr().String())
	err = server.Serve(l)
	serverMu.Lock()
	if httpServer == server {
		httpServer = nil
		httpListen = nil
	}
	serverMu.Unlock()
	if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
		log.Errorln("External controller serve error: %s", err)
	}
}

func startTLS(cfg *Config, generation uint64) {
	serverMu.Lock()
	if generation != serverGen {
		serverMu.Unlock()
		return
	}
	if tlsServer != nil {
		_ = tlsServer.Close()
		tlsServer = nil
	}
	if tlsListen != nil {
		_ = tlsListen.Close()
		tlsListen = nil
	}

	if len(cfg.TLSAddr) == 0 {
		serverMu.Unlock()
		return
	}
	certLoader, err := ca.NewTLSKeyPairLoader(cfg.Certificate, cfg.PrivateKey)
	if err != nil {
		serverMu.Unlock()
		log.Errorln("External controller tls listen error: %s", err)
		return
	}
	tlsConfig := &tls.Config{Time: ntp.Now, NextProtos: []string{"h2", "http/1.1"}}
	tlsConfig.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		return certLoader()
	}
	tlsConfig.ClientAuth = controllerClientAuth(cfg)
	if tlsConfig.ClientAuth == tls.VerifyClientCertIfGiven || tlsConfig.ClientAuth == tls.RequireAndVerifyClientCert {
		pool, err := ca.LoadCertificates(cfg.ClientAuthCert)
		if err != nil {
			serverMu.Unlock()
			log.Errorln("External controller tls listen error: %s", err)
			return
		}
		tlsConfig.ClientCAs = pool
	}
	if cfg.EchKey != "" {
		if err = ech.LoadECHKey(cfg.EchKey, tlsConfig); err != nil {
			serverMu.Unlock()
			log.Errorln("External controller tls serve error: %s", err)
			return
		}
	}
	lc := inbound.NewListenConfig()
	lc.SetRouteMark(cfg.RoutingMark)
	l, err := lc.Listen(context.Background(), "tcp", cfg.TLSAddr)
	if err != nil {
		serverMu.Unlock()
		log.Errorln("External controller tls listen error: %s", err)
		return
	}
	secureListener := tls.NewListener(l, tlsConfig)
	server := newControllerServer(routerForGeneration(cfg.IsDebug, cfg.Secret, cfg.DohServer, cfg.Cors, asterRoutePolicy{
		adminAllowed:    true,
		secure:          true,
		checkHost:       tlsConfig.ClientAuth != tls.RequireAndVerifyClientCert,
		asterConfigured: cfg.AsterConfigured,
	}, generation))
	tlsServer = server
	tlsListen = secureListener
	serverMu.Unlock()
	log.Infoln("RESTful API tls listening at: %s", l.Addr().String())
	err = server.Serve(secureListener)
	serverMu.Lock()
	if tlsServer == server {
		tlsServer = nil
		tlsListen = nil
	}
	serverMu.Unlock()
	if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
		log.Errorln("External controller tls serve error: %s", err)
	}
}

func startUnix(cfg *Config, generation uint64) {
	serverMu.Lock()
	if generation != serverGen {
		serverMu.Unlock()
		return
	}
	if unixServer != nil {
		_ = unixServer.Close()
		unixServer = nil
	}
	if unixListen != nil {
		_ = unixListen.Close()
		unixListen = nil
	}

	if len(cfg.UnixAddr) == 0 {
		serverMu.Unlock()
		return
	}
	addr := C.Path.Resolve(cfg.UnixAddr)
	dir := filepath.Dir(addr)
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			serverMu.Unlock()
			log.Errorln("External controller unix listen error: %s", err)
			return
		}
	}

	// A pathname Unix socket must be removed before rebinding on Unix and Windows.
	if err := removeStaleSocket(addr); err != nil {
		serverMu.Unlock()
		log.Errorln("External controller unix listen error: %s", err)
		return
	}
	lc := inbound.NewListenConfig()
	lc.SetRouteMark(0)
	l, err := lc.Listen(context.Background(), "unix", addr)
	if err != nil {
		serverMu.Unlock()
		log.Errorln("External controller unix listen error: %s", err)
		return
	}
	if err = os.Chmod(addr, 0o600); err != nil {
		_ = l.Close()
		serverMu.Unlock()
		log.Errorln("External controller unix permission error: %s", err)
		return
	}
	server := newControllerServer(routerForGeneration(cfg.IsDebug, cfg.Secret, cfg.DohServer, cfg.Cors, asterRoutePolicy{
		adminAllowed:    true,
		asterConfigured: cfg.AsterConfigured,
	}, generation))
	unixServer = server
	unixListen = l
	serverMu.Unlock()
	log.Infoln("RESTful API unix listening at: %s", l.Addr().String())
	err = server.Serve(l)
	serverMu.Lock()
	if unixServer == server {
		unixServer = nil
		unixListen = nil
	}
	serverMu.Unlock()
	if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
		log.Errorln("External controller unix serve error: %s", err)
	}
}

// removeStaleSocket deletes the socket a previous run left at path. Anything else
// at path is kept and reported as an error.
func removeStaleSocket(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%s already exists and is not a socket, refusing to replace it", path)
	}
	return os.Remove(path)
}

func startPipe(cfg *Config, generation uint64) {
	serverMu.Lock()
	if generation != serverGen {
		serverMu.Unlock()
		return
	}
	if pipeServer != nil {
		_ = pipeServer.Close()
		pipeServer = nil
	}
	if pipeListen != nil {
		_ = pipeListen.Close()
		pipeListen = nil
	}

	if len(cfg.PipeAddr) == 0 {
		serverMu.Unlock()
		return
	}
	if !strings.HasPrefix(cfg.PipeAddr, "\\\\.\\pipe\\") { // windows namedpipe must start with "\\.\pipe\"
		serverMu.Unlock()
		log.Errorln("External controller pipe listen error: windows namedpipe must start with \"\\\\.\\pipe\\\"")
		return
	}
	l, err := inbound.ListenNamedPipe(cfg.PipeAddr)
	if err != nil {
		serverMu.Unlock()
		log.Errorln("External controller pipe listen error: %s", err)
		return
	}
	server := newControllerServer(routerForGeneration(cfg.IsDebug, cfg.Secret, cfg.DohServer, cfg.Cors, asterRoutePolicy{
		adminAllowed:    true,
		asterConfigured: cfg.AsterConfigured,
	}, generation))
	pipeServer = server
	pipeListen = l
	serverMu.Unlock()
	log.Infoln("RESTful API pipe listening at: %s", l.Addr().String())
	err = server.Serve(l)
	serverMu.Lock()
	if pipeServer == server {
		pipeServer = nil
		pipeListen = nil
	}
	serverMu.Unlock()
	if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
		log.Errorln("External controller pipe serve error: %s", err)
	}
}

func isLoopbackAddress(address net.Addr) bool {
	if tcpAddress, ok := address.(*net.TCPAddr); ok {
		return tcpAddress.IP.IsLoopback()
	}
	host, _, err := net.SplitHostPort(address.String())
	if err != nil {
		return false
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func safeEqual(a, b string) bool {
	aBuf := utils.ImmutableBytesFromString(a)
	bBuf := utils.ImmutableBytesFromString(b)
	return subtle.ConstantTimeCompare(aBuf, bBuf) == 1
}

func authentication(secret string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		fn := func(w http.ResponseWriter, r *http.Request) {
			// Browser websocket not support custom header
			if isWebSocketRequest(r) && r.URL.Query().Get("token") != "" {
				token := r.URL.Query().Get("token")
				if !safeEqual(token, secret) {
					render.Status(r, http.StatusUnauthorized)
					render.JSON(w, r, ErrUnauthorized)
					return
				}
				next.ServeHTTP(w, r)
				return
			}

			header := r.Header.Get("Authorization")
			bearer, token, found := strings.Cut(header, " ")

			hasInvalidHeader := !strings.EqualFold(bearer, "Bearer")
			hasInvalidSecret := !found || !safeEqual(token, secret)
			if hasInvalidHeader || hasInvalidSecret {
				render.Status(r, http.StatusUnauthorized)
				render.JSON(w, r, ErrUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		}
		return http.HandlerFunc(fn)
	}
}

const streamWriteTimeout = 10 * time.Second

// wsReadPump drains the client side of an upgraded websocket connection.
// After Hijack, net/http no longer watches the connection and does not cancel
// the request context on peer disconnect, so without a reader a closed client
// is noticed only when the next write fails. The returned channel is closed
// when the peer disconnects or the handler closes the connection; the pump
// never closes the connection itself.
func wsReadPump(conn net.Conn) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(io.Discard, conn)
	}()
	return done
}

func wsWriteServerTextWithDeadline(conn net.Conn, data []byte) error {
	_ = conn.SetWriteDeadline(time.Now().Add(streamWriteTimeout))
	defer func() { _ = conn.SetWriteDeadline(time.Time{}) }()
	return wsWriteServerText(conn, data)
}

func writeStreamingResponse(w http.ResponseWriter, data []byte) error {
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Now().Add(streamWriteTimeout))
	defer func() { _ = controller.SetWriteDeadline(time.Time{}) }()
	if _, err := w.Write(data); err != nil {
		return err
	}
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	return nil
}

func hello(w http.ResponseWriter, r *http.Request) {
	render.JSON(w, r, render.M{"hello": "mihomo"})
}

func traffic(w http.ResponseWriter, r *http.Request) {
	var wsConn net.Conn
	var wsDone <-chan struct{}
	if isWebSocketRequest(r) {
		var err error
		wsConn, _, err = wsUpgrade(r, w)
		if err != nil {
			if wsConn != nil {
				_ = wsConn.Close()
			}
			return
		}
		defer wsConn.Close()
		defer trackHijackedConn(wsConn, hijackedGeneration(r))()
		wsDone = wsReadPump(wsConn)
	}

	if wsConn == nil {
		w.Header().Set("Content-Type", "application/json")
		render.Status(r, http.StatusOK)
	}

	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	t := statistic.DefaultManager
	buf := &bytes.Buffer{}
	var err error
	for {
		select {
		case <-r.Context().Done():
			return
		case <-wsDone:
			return
		case <-tick.C:
			buf.Reset()
			up, down := t.Now()
			upTotal, downTotal := t.Total()
			if err := json.NewEncoder(buf).Encode(Traffic{
				Up:        up,
				Down:      down,
				UpTotal:   upTotal,
				DownTotal: downTotal,
			}); err != nil {
				return
			}

			if wsConn == nil {
				err = writeStreamingResponse(w, buf.Bytes())
			} else {
				err = wsWriteServerTextWithDeadline(wsConn, buf.Bytes())
			}

			if err != nil {
				return
			}
		}
	}
}

func memory(w http.ResponseWriter, r *http.Request) {
	var wsConn net.Conn
	var wsDone <-chan struct{}
	if isWebSocketRequest(r) {
		var err error
		wsConn, _, err = wsUpgrade(r, w)
		if err != nil {
			if wsConn != nil {
				_ = wsConn.Close()
			}
			return
		}
		defer wsConn.Close()
		defer trackHijackedConn(wsConn, hijackedGeneration(r))()
		wsDone = wsReadPump(wsConn)
	}

	if wsConn == nil {
		w.Header().Set("Content-Type", "application/json")
		render.Status(r, http.StatusOK)
	}

	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	t := statistic.DefaultManager
	buf := &bytes.Buffer{}
	var err error
	first := true
	for {
		select {
		case <-r.Context().Done():
			return
		case <-wsDone:
			return
		case <-tick.C:
			buf.Reset()

			inuse := t.Memory()
			// make chat.js begin with zero
			// this is shit var,but we need output 0 for first time
			if first {
				inuse = 0
				first = false
			}
			if err := json.NewEncoder(buf).Encode(Memory{
				Inuse:   inuse,
				OSLimit: 0,
			}); err != nil {
				return
			}
			if wsConn == nil {
				err = writeStreamingResponse(w, buf.Bytes())
			} else {
				err = wsWriteServerTextWithDeadline(wsConn, buf.Bytes())
			}

			if err != nil {
				return
			}
		}
	}
}

type Log struct {
	Type    string `json:"type"`
	Payload string `json:"payload"`
}
type LogStructuredField struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}
type LogStructured struct {
	Time    string               `json:"time"`
	Level   string               `json:"level"`
	Message string               `json:"message"`
	Fields  []LogStructuredField `json:"fields"`
}

// logStreamLevels lists the levels /logs accepts, for its error message.
var logStreamLevels = strings.Join([]string{
	log.DEBUG.String(),
	log.INFO.String(),
	log.WARNING.String(),
	log.ERROR.String(),
	log.SILENT.String(),
}, ", ")

func getLogs(w http.ResponseWriter, r *http.Request) {
	levelText := r.URL.Query().Get("level")
	if levelText == "" {
		levelText = "info"
	}

	formatText := r.URL.Query().Get("format")
	isStructured := false
	if formatText == "structured" {
		isStructured = true
	}

	level, ok := log.LogLevelMapping[levelText]
	if !ok {
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, newErrorDetail(ErrBadRequest.Message, "query parameter \"level\" must be one of "+logStreamLevels))
		return
	}

	var wsConn net.Conn
	var wsDone <-chan struct{}
	if isWebSocketRequest(r) {
		var err error
		wsConn, _, err = wsUpgrade(r, w)
		if err != nil {
			if wsConn != nil {
				_ = wsConn.Close()
			}
			return
		}
		defer wsConn.Close()
		defer trackHijackedConn(wsConn, hijackedGeneration(r))()
		wsDone = wsReadPump(wsConn)
	}

	if wsConn == nil {
		w.Header().Set("Content-Type", "application/json")
		render.Status(r, http.StatusOK)
	}

	sub := log.SubscribeLevel(level)
	defer log.UnSubscribe(sub)
	buf := &bytes.Buffer{}

	// The observable already filters by this subscriber's level and drops
	// non-blockingly when its buffer is full, so select on the subscription
	// directly instead of adding a forwarding goroutine and second buffer.
	for {
		select {
		case <-r.Context().Done():
			return
		case <-wsDone:
			return
		case logM, ok := <-sub:
			if !ok {
				return
			}
			if logM.LogLevel < level {
				continue
			}
			buf.Reset()

			if !isStructured {
				if err := json.NewEncoder(buf).Encode(Log{
					Type:    logM.Type(),
					Payload: logM.Payload,
				}); err != nil {
					return
				}
			} else {
				newLevel := logM.Type()
				if newLevel == "warning" {
					newLevel = "warn"
				}
				if err := json.NewEncoder(buf).Encode(LogStructured{
					Time:    time.Now().Format(time.TimeOnly),
					Level:   newLevel,
					Message: logM.Payload,
					Fields:  []LogStructuredField{},
				}); err != nil {
					return
				}
			}

			var err error
			if wsConn == nil {
				err = writeStreamingResponse(w, buf.Bytes())
			} else {
				err = wsWriteServerTextWithDeadline(wsConn, buf.Bytes())
			}

			if err != nil {
				return
			}
		}
	}
}

func version(w http.ResponseWriter, r *http.Request) {
	render.JSON(w, r, render.M{"meta": C.Meta, "version": C.Version})
}
