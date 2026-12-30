package listener

import (
	"errors"
	"fmt"
	"net"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	C "github.com/Miku0139oao/aster-core/constant"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/listener/http"
	"github.com/Miku0139oao/aster-core/listener/mixed"
	"github.com/Miku0139oao/aster-core/listener/redir"
	embedSS "github.com/Miku0139oao/aster-core/listener/shadowsocks"
	"github.com/Miku0139oao/aster-core/listener/sing_shadowsocks"
	"github.com/Miku0139oao/aster-core/listener/sing_tun"
	"github.com/Miku0139oao/aster-core/listener/sing_vmess"
	"github.com/Miku0139oao/aster-core/listener/socks"
	"github.com/Miku0139oao/aster-core/listener/tproxy"
	"github.com/Miku0139oao/aster-core/listener/tuic"
	LT "github.com/Miku0139oao/aster-core/listener/tunnel"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/samber/lo"
)

var (
	// allowLan and bindAddress are read by every ReCreate* under its own
	// per-listener mutex while configuration reloads and PATCH requests update
	// them, so they are published atomically.
	allowLan    atomic.Bool
	bindAddress atomic.Pointer[string]

	socksListener      *socks.Listener
	socksUDPListener   *socks.UDPListener
	httpListener       *http.Listener
	redirListener      *redir.Listener
	redirUDPListener   *tproxy.UDPListener
	tproxyListener     *tproxy.Listener
	tproxyUDPListener  *tproxy.UDPListener
	mixedListener      *mixed.Listener
	mixedUDPLister     *socks.UDPListener
	tunnelTCPListeners = map[tunnelKey]*LT.Listener{}
	tunnelUDPListeners = map[tunnelKey]*LT.PacketConn{}
	inboundListeners   = map[string]C.InboundListener{}
	// Names registered in inboundListeners that are not serving, because a failed
	// patch could not release them. Guarded by inboundMux.
	unusableInboundListeners = map[string]struct{}{}
	tunLister                tunListener
	newTunListener           = func(config LC.Tun, tunnel C.Tunnel) (tunListener, error) { return sing_tun.New(config, tunnel) }
	newMixedUDP              = socks.NewUDP
	shadowSocksListener      C.MultiAddrListener
	vmessListener            *sing_vmess.Listener
	tuicListener             *tuic.Listener

	// Values passed last to the ReCreate functions, whether they could be applied
	// or not. Each field is guarded by the mutex of its own listener.
	requestedPorts Ports

	// Configurations the running listeners were started from, exactly as passed
	// in. Guarded by the mutex of their listener.
	startedShadowSocksConf LC.ShadowsocksServer
	startedVmessConf       LC.VmessServer
	startedTuicConf        LC.TuicServer

	// lock for recreate function
	socksMux   sync.Mutex
	httpMux    sync.Mutex
	redirMux   sync.Mutex
	tproxyMux  sync.Mutex
	mixedMux   sync.Mutex
	tunnelMux  sync.Mutex
	inboundMux sync.Mutex
	tunMux     sync.Mutex
	ssMux      sync.Mutex
	vmessMux   sync.Mutex
	tuicMux    sync.Mutex

	LastTunConf  LC.Tun
	LastTuicConf LC.TuicServer
)

// tunnelKey identifies a tunnel listener by value; encoding the fields into a
// string would alias entries whose target or proxy name contains '/'.
type tunnelKey struct {
	network string
	addr    string
	target  string
	proxy   string
}

type tunListener interface {
	OnReload()
	Close() error
	Config() LC.Tun
	Address() string
}

type Ports struct {
	Port              int    `json:"port"`
	SocksPort         int    `json:"socks-port"`
	RedirPort         int    `json:"redir-port"`
	TProxyPort        int    `json:"tproxy-port"`
	MixedPort         int    `json:"mixed-port"`
	ShadowSocksConfig string `json:"ss-config"`
	VmessConfig       string `json:"vmess-config"`
}

func GetTunConf() LC.Tun {
	tunMux.Lock()
	defer tunMux.Unlock()
	if tunLister == nil {
		return LastTunConf.Clone()
	}
	return tunLister.Config().Clone()
}

func GetTuicConf() LC.TuicServer {
	tuicMux.Lock()
	defer tuicMux.Unlock()
	if tuicListener == nil {
		return LC.TuicServer{Enable: false}
	}
	return tuicListener.Config()
}

// GetLastTuicConf returns the last TUIC configuration passed to ReCreateTuic,
// protected by tuicMux like its writer. A configuration that could not be applied
// is skipped while the previous listener is still running.
func GetLastTuicConf() LC.TuicServer {
	tuicMux.Lock()
	defer tuicMux.Unlock()
	return LastTuicConf
}

func AllowLan() bool {
	return allowLan.Load()
}

func BindAddress() string {
	if host := bindAddress.Load(); host != nil {
		return *host
	}
	return "*"
}

func SetAllowLan(al bool) {
	allowLan.Store(al)
}

func SetBindAddress(host string) {
	bindAddress.Store(&host)
}

// The ReCreate functions below bring one listener in line with the requested
// setting. A failure is logged and returned; the returned error starts with the
// configuration key it belongs to, for example "mixed-port: listen tcp ...". When
// the new listener cannot be started, the previous one stays or is put back in
// service.

func ReCreateHTTP(port int, tunnel C.Tunnel) error {
	httpMux.Lock()
	defer httpMux.Unlock()
	requestedPorts.Port = port

	addr := genAddr(BindAddress(), port, AllowLan())
	err := rebindPort(port, addr, newSocketSlot("HTTP proxy", &httpListener, http.New, tunnel))
	return reportStartError("HTTP", "port", err)
}

func ReCreateSocks(port int, tunnel C.Tunnel) error {
	socksMux.Lock()
	defer socksMux.Unlock()
	requestedPorts.SocksPort = port

	addr := genAddr(BindAddress(), port, AllowLan())
	err := rebindPort(port, addr,
		newSocketSlot("SOCKS proxy", &socksListener, socks.New, tunnel),
		newSocketSlot("", &socksUDPListener, socks.NewUDP, tunnel),
	)
	return reportStartError("SOCKS", "socks-port", err)
}

func ReCreateRedir(port int, tunnel C.Tunnel) error {
	redirMux.Lock()
	defer redirMux.Unlock()
	requestedPorts.RedirPort = port

	addr := genAddr(BindAddress(), port, AllowLan())
	err := rebindPort(port, addr, newSocketSlot("Redirect proxy", &redirListener, redir.New, tunnel))
	if err == nil {
		rebindOptionalUDP("Redir", port, addr, newSocketSlot("", &redirUDPListener, tproxy.NewUDP, tunnel))
	}
	return reportStartError("Redir", "redir-port", err)
}

func ReCreateShadowSocks(shadowSocksConfig string, tunnel C.Tunnel) error {
	ssMux.Lock()
	defer ssMux.Unlock()
	requestedPorts.ShadowSocksConfig = shadowSocksConfig

	config, err := parseShadowSocksConfig(shadowSocksConfig)
	if err == nil {
		slot := serverSlot[C.MultiAddrListener, LC.ShadowsocksServer]{
			name:    "ShadowSocks",
			current: &shadowSocksListener,
			started: &startedShadowSocksConf,
			listen: func(config LC.ShadowsocksServer) (C.MultiAddrListener, error) {
				return sing_shadowsocks.New(config, inbound.NewListenConfig(), tunnel)
			},
		}
		err = slot.apply(config, config.Enable, config.Listen)
	}
	return reportStartError("ShadowSocks", "ss-config", err)
}

func ReCreateVmess(vmessConfig string, tunnel C.Tunnel) error {
	vmessMux.Lock()
	defer vmessMux.Unlock()
	requestedPorts.VmessConfig = vmessConfig

	config, err := parseVmessConfig(vmessConfig)
	if err == nil {
		slot := serverSlot[*sing_vmess.Listener, LC.VmessServer]{
			name:    "Vmess",
			current: &vmessListener,
			started: &startedVmessConf,
			listen: func(config LC.VmessServer) (*sing_vmess.Listener, error) {
				return sing_vmess.New(config, inbound.NewListenConfig(), tunnel)
			},
		}
		err = slot.apply(config, config.Enable, config.Listen)
	}
	return reportStartError("Vmess", "vmess-config", err)
}

func ReCreateTuic(config LC.TuicServer, tunnel C.Tunnel) error {
	tuicMux.Lock()
	defer tuicMux.Unlock()

	slot := serverSlot[*tuic.Listener, LC.TuicServer]{
		name:    "Tuic",
		current: &tuicListener,
		started: &startedTuicConf,
		listen: func(config LC.TuicServer) (*tuic.Listener, error) {
			listener, err := tuic.New(config, inbound.NewListenConfig(), tunnel)
			if err != nil && strings.Contains(err.Error(), "-----BEGIN") {
				// A key that cannot be loaded is reported with its path, which is
				// the key itself when it was given inline.
				return nil, errInvalidTuicKey
			}
			return listener, err
		},
	}
	err := slot.apply(config, config.Enable, config.Listen)
	if err == nil || tuicListener == nil {
		LastTuicConf = config
	}
	return reportStartError("Tuic", "tuic-server", err)
}

func ReCreateTProxy(port int, tunnel C.Tunnel) error {
	tproxyMux.Lock()
	defer tproxyMux.Unlock()
	requestedPorts.TProxyPort = port

	addr := genAddr(BindAddress(), port, AllowLan())
	err := rebindPort(port, addr, newSocketSlot("TProxy server", &tproxyListener, tproxy.New, tunnel))
	if err == nil {
		rebindOptionalUDP("TProxy", port, addr, newSocketSlot("", &tproxyUDPListener, tproxy.NewUDP, tunnel))
	}
	return reportStartError("TProxy", "tproxy-port", err)
}

func ReCreateMixed(port int, tunnel C.Tunnel) error {
	mixedMux.Lock()
	defer mixedMux.Unlock()
	requestedPorts.MixedPort = port

	addr := genAddr(BindAddress(), port, AllowLan())
	err := rebindPort(port, addr, newSocketSlot("Mixed(http+socks) proxy", &mixedListener, mixed.New, tunnel))
	if err == nil {
		rebindOptionalUDP("Mixed", port, addr, newSocketSlot("", &mixedUDPLister, newMixedUDP, tunnel))
	}
	return reportStartError("Mixed(http+socks)", "mixed-port", err)
}

// ReleaseDisabled closes the running listeners that the requested settings turn
// off: ports that are 0, an empty ss-config or vmess-config, and TUIC unless
// tuicEnabled is set. Calling it before other listeners are started lets those
// take over the addresses. Listeners that stay enabled are not touched.
//
// The returned function starts the closed listeners again with their previous
// settings, for a caller that gives up on the new ones. It has to be called
// before the bind address changes. Failures are logged.
func ReleaseDisabled(ports Ports, tuicEnabled bool, tunnel C.Tunnel) (restore func()) {
	running, previous, previousTuic := GetPorts(), GetRequestedPorts(), GetLastTuicConf()

	var restores []func()
	for _, setting := range []struct {
		requested, running, previous int
		recreate                     func(int, C.Tunnel) error
	}{
		{ports.Port, running.Port, previous.Port, ReCreateHTTP},
		{ports.SocksPort, running.SocksPort, previous.SocksPort, ReCreateSocks},
		{ports.RedirPort, running.RedirPort, previous.RedirPort, ReCreateRedir},
		{ports.TProxyPort, running.TProxyPort, previous.TProxyPort, ReCreateTProxy},
		{ports.MixedPort, running.MixedPort, previous.MixedPort, ReCreateMixed},
	} {
		if setting.requested != 0 || setting.running == 0 {
			continue
		}
		_ = setting.recreate(0, tunnel)
		restores = append(restores, func() { _ = setting.recreate(setting.previous, tunnel) })
	}
	if ports.ShadowSocksConfig == "" && runsShadowSocksConfig(previous.ShadowSocksConfig) {
		_ = ReCreateShadowSocks("", tunnel)
		restores = append(restores, func() { _ = ReCreateShadowSocks(previous.ShadowSocksConfig, tunnel) })
	}
	if ports.VmessConfig == "" && runsVmessConfig(previous.VmessConfig) {
		_ = ReCreateVmess("", tunnel)
		restores = append(restores, func() { _ = ReCreateVmess(previous.VmessConfig, tunnel) })
	}
	if !tuicEnabled && GetTuicConf().Enable {
		disabled := previousTuic
		disabled.Enable = false
		_ = ReCreateTuic(disabled, tunnel)
		restores = append(restores, func() { _ = ReCreateTuic(previousTuic, tunnel) })
	}

	return func() {
		for _, restore := range restores {
			restore()
		}
	}
}

// runsShadowSocksConfig reports whether the running listener was started from
// raw. After a setting that is malformed or could not be applied, the listener
// still runs with an earlier one, which raw cannot bring back.
func runsShadowSocksConfig(raw string) bool {
	ssMux.Lock()
	defer ssMux.Unlock()
	if shadowSocksListener == nil {
		return false
	}
	config, err := parseShadowSocksConfig(raw)
	return err == nil && config.String() == startedShadowSocksConf.String()
}

// runsVmessConfig is runsShadowSocksConfig for vmess-config.
func runsVmessConfig(raw string) bool {
	vmessMux.Lock()
	defer vmessMux.Unlock()
	if vmessListener == nil {
		return false
	}
	config, err := parseVmessConfig(raw)
	return err == nil && config.String() == startedVmessConf.String()
}

// reportStartError prefixes err with the configuration key and logs it. It
// returns nil for a nil err.
func reportStartError(server, key string, err error) error {
	if err == nil {
		return nil
	}
	err = fmt.Errorf("%s: %w", key, err)
	log.Errorln("Start %s server error: %s", server, err)
	return err
}

// portListener is a listener that is configured by a port and the bind address.
type portListener interface {
	comparable
	C.Listener
}

// portSocket is one socket of a port setting. open starts a listener next to the
// running one, commit puts it in place and discard drops it again.
type portSocket interface {
	address() string
	open(addr string) error
	commit()
	discard()
	close()
}

// socketSlot implements portSocket for the variable current points to, which
// holds either a serving listener or nil. Working on the concrete type keeps nil
// pointers from being mistaken for a running listener.
type socketSlot[T portListener] struct {
	name    string // announces the listener in the log, unless empty
	current *T
	opened  T
	listen  func(addr string) (T, error)
}

func newSocketSlot[T portListener](name string, current *T, listen func(string, C.Tunnel, ...inbound.Addition) (T, error), tunnel C.Tunnel) *socketSlot[T] {
	return &socketSlot[T]{
		name:    name,
		current: current,
		listen:  func(addr string) (T, error) { return listen(addr, tunnel) },
	}
}

// address returns the configured address of the running listener, or an empty
// string when there is none.
func (s *socketSlot[T]) address() string {
	var none T
	if *s.current == none {
		return ""
	}
	return (*s.current).RawAddress()
}

func (s *socketSlot[T]) open(addr string) error {
	listener, err := s.listen(addr)
	if err != nil {
		return withBindHint(err)
	}
	s.opened = listener
	return nil
}

func (s *socketSlot[T]) commit() {
	s.close()
	var none T
	*s.current, s.opened = s.opened, none
	if s.name != "" {
		log.Infoln("%s listening at: %s", s.name, (*s.current).Address())
	}
}

func (s *socketSlot[T]) discard() {
	var none T
	closeListener(s.opened)
	s.opened = none
}

func (s *socketSlot[T]) close() {
	var none T
	if *s.current == none {
		return
	}
	closeListener(*s.current)
	*s.current = none
}

// closeListener closes a listener that is out of use. The setting itself was
// handled at this point, so a failure is only worth a warning.
func closeListener(listener interface{ Close() error }) {
	if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		log.Warnln("Close listener error: %s", err)
	}
}

// rebindPort makes every socket of a port setting listen at addr and leaves those
// alone that already do. Port 0 closes them.
//
// New sockets are started before the previous ones are closed, so the previous
// port stays in service when the new one is not available. A socket that only
// changes its host cannot coexist with its predecessor: that one is closed first
// and started again at its old address on failure.
func rebindPort(port int, addr string, sockets ...portSocket) error {
	if port == 0 {
		for _, socket := range sockets {
			socket.close()
		}
		return nil
	}

	type releasedSocket struct {
		socket  portSocket
		address string
	}
	var moving []portSocket
	var released []releasedSocket
	for _, socket := range sockets {
		previous := socket.address()
		if previous == addr {
			continue
		}
		moving = append(moving, socket)
		if previous != "" && addressPort(previous) == port {
			socket.close()
			released = append(released, releasedSocket{socket: socket, address: previous})
		}
	}

	for i, socket := range moving {
		err := socket.open(addr)
		if err == nil {
			continue
		}
		for _, opened := range moving[:i] {
			opened.discard()
		}
		for _, previous := range released {
			if restoreErr := previous.socket.open(previous.address); restoreErr != nil {
				// TCP comes first, and UDP alone is of no use without it.
				return errors.Join(err, fmt.Errorf("restore listener at %s: %w", previous.address, restoreErr))
			}
			previous.socket.commit()
		}
		return err
	}
	for _, socket := range moving {
		socket.commit()
	}
	return nil
}

// rebindOptionalUDP moves the UDP socket of a setting that also works without it,
// after its TCP listener has moved to addr. The previous socket is closed even
// when the new one fails, so that it never outlives the address it belongs to.
// The next call tries again.
func rebindOptionalUDP(name string, port int, addr string, socket portSocket) {
	if port != 0 && socket.address() == addr {
		return
	}
	socket.close()
	if port == 0 {
		return
	}
	if err := socket.open(addr); err != nil {
		log.Warnln("Failed to start %s UDP Listener: %s", name, err)
		return
	}
	socket.commit()
}

// addrListener is a listener that is described by a complete configuration.
type addrListener interface {
	comparable
	Close() error
	AddrList() (addrList []net.Addr)
}

// serverSlot manages the listener variable current points to, together with the
// configuration it was started from. The listener's own Config() cannot be used to
// detect changes, because listeners fill in defaults.
type serverSlot[L addrListener, S fmt.Stringer] struct {
	name    string
	current *L
	started *S
	listen  func(config S) (L, error)
}

// apply brings the listener in line with config, which listens at the comma
// separated addresses. As with ports, the new listener is started first unless
// both need the same port, and a failure leaves the previous one in service.
func (s serverSlot[L, S]) apply(config S, enable bool, addresses string) error {
	var none L
	if !enable {
		s.close()
		return nil
	}

	running := *s.current != none
	previous := *s.started
	if running && previous.String() == config.String() {
		return nil
	}
	released := running && sharesPort((*s.current).AddrList(), addresses)
	if released {
		s.close()
	}

	listener, err := s.listen(config)
	if err == nil {
		s.close()
		s.commit(listener, config)
		return nil
	}
	err = withBindHint(err)
	if released {
		restored, restoreErr := s.listen(previous)
		if restoreErr != nil {
			return errors.Join(err, fmt.Errorf("restore previous listener: %w", withBindHint(restoreErr)))
		}
		s.commit(restored, previous)
	}
	return err
}

func (s serverSlot[L, S]) commit(listener L, config S) {
	*s.current, *s.started = listener, config
	for _, addr := range listener.AddrList() {
		log.Infoln("%s proxy listening at: %s", s.name, addr)
	}
}

func (s serverSlot[L, S]) close() {
	var none L
	if *s.current == none {
		return
	}
	closeListener(*s.current)
	*s.current = none
}

// sharesPort reports whether one of the comma separated addresses uses a port of
// the running listener.
func sharesPort(running []net.Addr, addresses string) bool {
	for _, address := range strings.Split(addresses, ",") {
		_, service, err := net.SplitHostPort(address)
		if err != nil {
			continue
		}
		// Service names are accepted as ports, too. Port 0 never conflicts.
		port, err := net.LookupPort("tcp", service)
		if err != nil || port == 0 {
			continue
		}
		for _, addr := range running {
			if addressPort(addr.String()) == port {
				return true
			}
		}
	}
	return false
}

// These replace the original errors, which quote the credentials.
var (
	errInvalidShadowSocksConfig = errors.New("invalid URL, expected ss://method:password@address:port")
	errInvalidVmessConfig       = errors.New("invalid URL, expected vmess://username:uuid@address:port")
	errInvalidTuicKey           = errors.New("invalid certificate, private-key or ech-key")
)

func parseShadowSocksConfig(raw string) (LC.ShadowsocksServer, error) {
	if raw == "" {
		return LC.ShadowsocksServer{}, nil
	}
	addr, cipher, password, err := embedSS.ParseSSURL(raw)
	if err != nil || !validListenAddresses(addr) {
		return LC.ShadowsocksServer{}, errInvalidShadowSocksConfig
	}
	return LC.ShadowsocksServer{
		Enable:   true,
		Listen:   addr,
		Password: password,
		Cipher:   cipher,
		Udp:      true,
	}, nil
}

func parseVmessConfig(raw string) (LC.VmessServer, error) {
	if raw == "" {
		return LC.VmessServer{}, nil
	}
	addr, username, password, err := sing_vmess.ParseVmessURL(raw)
	if err != nil || !validListenAddresses(addr) {
		return LC.VmessServer{}, errInvalidVmessConfig
	}
	return LC.VmessServer{
		Enable: true,
		Listen: addr,
		Users:  []LC.VmessUser{{Username: username, UUID: password, AlterID: 1}},
	}, nil
}

// validListenAddresses reports whether every comma separated entry has the form
// host:port. In share links of other formats the whole content, credentials
// included, ends up in place of the address and must not reach an error message.
func validListenAddresses(addresses string) bool {
	for _, address := range strings.Split(addresses, ",") {
		if _, _, err := net.SplitHostPort(address); err != nil {
			return false
		}
	}
	return true
}

// Winsock error numbers. On Windows the constants of the same name in package
// syscall are placeholders that no socket call returns.
const (
	wsaeAccess    syscall.Errno = 10013
	wsaeAddrInUse syscall.Errno = 10048
)

// bindHint returns advice for the listen failures users can fix themselves, or an
// empty string.
func bindHint(err error) string {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return ""
	}
	windows := runtime.GOOS == "windows"
	switch {
	case errno == syscall.EACCES, errno == syscall.EPERM, windows && errno == wsaeAccess:
		return "insufficient privileges for this address; run as root or administrator, or choose another port"
	case errno == syscall.EADDRINUSE, windows && errno == wsaeAddrInUse:
		return "the port is taken by another program or listener; stop it or choose another port"
	}
	return ""
}

func withBindHint(err error) error {
	if hint := bindHint(err); hint != "" {
		return fmt.Errorf("%w (%s)", err, hint)
	}
	return err
}

func ReCreateTun(tunConf LC.Tun, tunnel C.Tunnel) error {
	tunMux.Lock()
	defer tunMux.Unlock()
	return reCreateTunLocked(tunConf.Clone(), tunnel)
}

// PatchTun serializes snapshot, merge/validation, and activation with full
// configuration reloads. The callback receives a detached copy and may return
// a validation error without changing the live listener.
func PatchTun(build func(LC.Tun) (LC.Tun, error), tunnel C.Tunnel) error {
	tunMux.Lock()
	defer tunMux.Unlock()
	tunConf, err := build(LastTunConf.Clone())
	if err != nil {
		return err
	}
	return reCreateTunLocked(tunConf.Clone(), tunnel)
}

func reCreateTunLocked(tunConf LC.Tun, tunnel C.Tunnel) error {
	if err := LC.ValidateTunCongestionController(tunConf.Stack, tunConf.CongestionController); err != nil {
		return err
	}
	tunConf.Sort()
	if tunConf.Equal(LastTunConf) {
		if tunLister != nil { // some default value in dialer maybe changed when config reload, reset at here
			tunLister.OnReload()
			return nil
		}
		if !tunConf.Enable {
			return nil
		}
	}

	if !tunConf.Enable {
		if err := closeTunListenerLocked(); err != nil {
			return fmt.Errorf("close TUN listener: %w", err)
		}
		LastTunConf = tunConf
		return nil
	}

	// sing_tun.New cannot coexist with a live listener: the device name,
	// DefaultInterfaceFinder, and auto-redirect mark are exclusive. Close first
	// so a real reload can start, then restore the previous listener if New fails.
	// LastTunConf is only updated after a successful start so a failed recreate
	// cannot persist the new config or flip Enable to false.
	prevConf := LastTunConf.Clone()
	hadListener := tunLister != nil
	if err := closeTunListenerLocked(); err != nil {
		return fmt.Errorf("close previous TUN listener: %w", err)
	}

	lister, err := newTunListener(tunConf, tunnel)
	if err != nil {
		log.Errorln("Start TUN listening error: %s", err.Error())
		if hadListener {
			restored, restoreErr := newTunListener(prevConf, tunnel)
			if restoreErr != nil {
				contextualRestoreErr := fmt.Errorf("restore previous TUN listener: %w", restoreErr)
				log.Errorln("Restore TUN listening error: %s", restoreErr.Error())
				return errors.Join(err, contextualRestoreErr)
			}
			tunLister = restored
		}
		return err
	}
	tunLister = lister
	LastTunConf = tunConf
	log.Infoln("[TUN] Tun adapter listening at: %s", tunLister.Address())
	return nil
}

func PatchTunnel(tunnels []LC.Tunnel, tunnel C.Tunnel) {
	tunnelMux.Lock()
	defer tunnelMux.Unlock()

	oldElm := make([]tunnelKey, 0, len(tunnelTCPListeners)+len(tunnelUDPListeners))
	for key := range tunnelTCPListeners {
		oldElm = append(oldElm, key)
	}
	for key := range tunnelUDPListeners {
		oldElm = append(oldElm, key)
	}

	newElm := lo.FlatMap(
		tunnels,
		func(tunnel LC.Tunnel, _ int) []tunnelKey {
			return lo.Map(
				tunnel.Network,
				func(network string, _ int) tunnelKey {
					return tunnelKey{
						network: network,
						addr:    tunnel.Address,
						target:  tunnel.Target,
						proxy:   tunnel.Proxy,
					}
				},
			)
		},
	)

	needClose, needCreate := lo.Difference(oldElm, newElm)

	for _, elm := range needClose {
		if elm.network == "tcp" {
			if l, ok := tunnelTCPListeners[elm]; ok {
				l.Close()
				delete(tunnelTCPListeners, elm)
			}
		} else {
			if l, ok := tunnelUDPListeners[elm]; ok {
				l.Close()
				delete(tunnelUDPListeners, elm)
			}
		}
	}

	lc := inbound.NewListenConfig()
	for _, elm := range needCreate {
		if elm.network == "tcp" {
			l, err := LT.New(elm.addr, elm.target, elm.proxy, lc, tunnel)
			if err != nil {
				log.Errorln("Start tunnel %s error: %s", elm.target, err.Error())
				continue
			}
			tunnelTCPListeners[elm] = l
			log.Infoln("Tunnel(tcp/%s) proxy %s listening at: %s", elm.target, elm.proxy, l.Address())
		} else {
			l, err := LT.NewUDP(elm.addr, elm.target, elm.proxy, lc, tunnel)
			if err != nil {
				log.Errorln("Start tunnel %s error: %s", elm.target, err.Error())
				continue
			}
			tunnelUDPListeners[elm] = l
			log.Infoln("Tunnel(udp/%s) proxy %s listening at: %s", elm.target, elm.proxy, l.Address())
		}
	}
}

// inboundListenerError describes a failed action on the named listener together
// with its configured address and, where possible, advice.
func inboundListenerError(action, name string, listener C.InboundListener, err error) error {
	var notes []string
	if address, _, _ := strings.Cut(listener.RawAddress(), ","); address != "" {
		note := "address " + address
		// A port range has one address per port, far too many to list.
		if more := strings.Count(listener.RawAddress(), ","); more > 0 {
			note += fmt.Sprintf(" and %d more", more)
		}
		notes = append(notes, note)
	}
	if hint := bindHint(err); hint != "" {
		notes = append(notes, hint)
	}
	err = fmt.Errorf("%s %q: %w", action, name, err)
	if len(notes) == 0 {
		return err
	}
	return fmt.Errorf("%w (%s)", err, strings.Join(notes, "; "))
}

func PatchInboundListeners(newListenerMap map[string]C.InboundListener, tunnel C.Tunnel, dropOld bool) error {
	inboundMux.Lock()
	defer inboundMux.Unlock()
	type listenerPatch struct {
		name     string
		listener C.InboundListener
	}

	oldNames := make([]string, 0, len(inboundListeners))
	for name := range inboundListeners {
		oldNames = append(oldNames, name)
	}
	sort.Strings(oldNames)

	newNames := make([]string, 0, len(newListenerMap))
	for name := range newListenerMap {
		newNames = append(newNames, name)
	}
	sort.Strings(newNames)

	// A listener left registered by a failed rollback is not actually serving, so
	// an equal config must not be taken as evidence that it can be reused.
	reusable := func(name string, oldListener, newListener C.InboundListener) bool {
		if _, unusable := unusableInboundListeners[name]; unusable {
			return false
		}
		return oldListener.Config().Equal(newListener.Config())
	}

	stopped := make([]listenerPatch, 0, len(oldNames))
	for _, name := range oldNames {
		oldListener := inboundListeners[name]
		newListener, exists := newListenerMap[name]
		if exists && reusable(name, oldListener, newListener) {
			continue
		}
		if !exists && !dropOld {
			continue
		}
		stopped = append(stopped, listenerPatch{name: name, listener: oldListener})
	}

	replacements := make([]listenerPatch, 0, len(newNames))
	for _, name := range newNames {
		newListener := newListenerMap[name]
		if oldListener, exists := inboundListeners[name]; exists && reusable(name, oldListener, newListener) {
			continue
		}
		replacements = append(replacements, listenerPatch{name: name, listener: newListener})
	}

	started := make([]listenerPatch, 0, len(replacements))
	closed := make([]listenerPatch, 0, len(stopped))
	rollback := func(cause error) error {
		var rollbackErr error
		for i := len(started) - 1; i >= 0; i-- {
			patch := started[i]
			if err := patch.listener.Close(); err != nil {
				rollbackErr = errors.Join(rollbackErr, inboundListenerError("close replacement listener", patch.name, patch.listener, err))
				// The replacement still holds its address, so keep it registered to
				// retain the only handle able to release it later, and remember that
				// it is unusable so the next patch rebuilds it instead of matching
				// its config and assuming it is healthy.
				inboundListeners[patch.name] = patch.listener
				unusableInboundListeners[patch.name] = struct{}{}
				continue
			}
			delete(inboundListeners, patch.name)
			delete(unusableInboundListeners, patch.name)
		}
		for _, patch := range closed {
			if _, exists := inboundListeners[patch.name]; exists {
				rollbackErr = errors.Join(rollbackErr, inboundListenerError("restore listener", patch.name, patch.listener, errors.New("replacement cleanup failed")))
				continue
			}
			if err := patch.listener.Listen(tunnel); err != nil {
				rollbackErr = errors.Join(rollbackErr, inboundListenerError("restore listener", patch.name, patch.listener, err))
				if closeErr := patch.listener.Close(); closeErr != nil {
					rollbackErr = errors.Join(rollbackErr, inboundListenerError("clean up unrestored listener", patch.name, patch.listener, closeErr))
					inboundListeners[patch.name] = patch.listener
					unusableInboundListeners[patch.name] = struct{}{}
				}
				continue
			}
			inboundListeners[patch.name] = patch.listener
			delete(unusableInboundListeners, patch.name)
		}
		return errors.Join(cause, rollbackErr)
	}

	var closeErr error
	for _, patch := range stopped {
		if err := patch.listener.Close(); err != nil {
			closeErr = errors.Join(closeErr, inboundListenerError("close listener", patch.name, patch.listener, err))
			continue
		}
		delete(inboundListeners, patch.name)
		delete(unusableInboundListeners, patch.name)
		closed = append(closed, patch)
	}
	if closeErr != nil {
		return rollback(closeErr)
	}

	for _, patch := range replacements {
		started = append(started, patch)
		if err := patch.listener.Listen(tunnel); err != nil {
			log.Errorln("Listener %s listen err: %s", patch.name, err.Error())
			return rollback(inboundListenerError("listen on listener", patch.name, patch.listener, err))
		}
	}
	for _, patch := range started {
		inboundListeners[patch.name] = patch.listener
		delete(unusableInboundListeners, patch.name)
	}
	return nil
}

var (
	ErrInboundListenerNotFound   = errors.New("inbound listener not found")
	ErrInboundListenerNotManaged = errors.New("inbound listener does not support managed users")
)

func WithManagedInboundListener(name string, fn func(C.ManagedUserListener) error) error {
	inboundMux.Lock()
	defer inboundMux.Unlock()

	inboundListener, exists := inboundListeners[name]
	if !exists {
		return fmt.Errorf("%w: %q", ErrInboundListenerNotFound, name)
	}
	managedListener, ok := inboundListener.(C.ManagedUserListener)
	if !ok {
		return fmt.Errorf("%w: %q", ErrInboundListenerNotManaged, name)
	}
	return fn(managedListener)
}

func FailClosedManagedInboundListener(name string) error {
	inboundMux.Lock()
	defer inboundMux.Unlock()

	inboundListener, exists := inboundListeners[name]
	if !exists {
		return nil
	}
	managedListener, ok := inboundListener.(C.ManagedUserListener)
	if !ok {
		return nil
	}
	if err := managedListener.UpdateManagedUsers(nil); err == nil {
		return nil
	} else {
		closeErr := managedListener.Close()
		if closeErr == nil {
			delete(inboundListeners, name)
		}
		return errors.Join(err, closeErr)
	}
}

func ClearManagedInboundListeners(names []string) error {
	var clearErr error
	for _, name := range names {
		err := WithManagedInboundListener(name, func(managed C.ManagedUserListener) error {
			return managed.UpdateManagedUsers(nil)
		})
		if err == nil {
			continue
		}
		closeErr := FailClosedManagedInboundListener(name)
		clearErr = errors.Join(clearErr, fmt.Errorf("clear managed listener %q: %w", name, err), closeErr)
	}
	return clearErr
}

// GetPorts return the ports of proxy servers
func GetPorts() *Ports {
	ports := &Ports{}

	httpMux.Lock()
	if httpListener != nil {
		ports.Port = addressPort(httpListener.Address())
	}
	httpMux.Unlock()

	socksMux.Lock()
	if socksListener != nil {
		ports.SocksPort = addressPort(socksListener.Address())
	}
	socksMux.Unlock()

	redirMux.Lock()
	if redirListener != nil {
		ports.RedirPort = addressPort(redirListener.Address())
	}
	redirMux.Unlock()

	tproxyMux.Lock()
	if tproxyListener != nil {
		ports.TProxyPort = addressPort(tproxyListener.Address())
	}
	tproxyMux.Unlock()

	mixedMux.Lock()
	if mixedListener != nil {
		ports.MixedPort = addressPort(mixedListener.Address())
	}
	mixedMux.Unlock()

	ssMux.Lock()
	if shadowSocksListener != nil {
		ports.ShadowSocksConfig = shadowSocksListener.Config()
	}
	ssMux.Unlock()

	vmessMux.Lock()
	if vmessListener != nil {
		ports.VmessConfig = vmessListener.Config()
	}
	vmessMux.Unlock()

	return ports
}

// GetRequestedPorts returns the values to pass to the ReCreate functions in order
// to keep the current setup. They are those of the running listeners, or the
// ones requested last for listeners that are down because they failed to start,
// so a caller never disables a listener by accident. ShadowSocksConfig and
// VmessConfig are always the strings passed last, in the URL form the ReCreate
// functions accept, unlike the ones of GetPorts.
func GetRequestedPorts() *Ports {
	ports := &Ports{}

	httpMux.Lock()
	ports.Port = runningPort(httpListener, requestedPorts.Port)
	httpMux.Unlock()

	socksMux.Lock()
	ports.SocksPort = runningPort(socksListener, requestedPorts.SocksPort)
	socksMux.Unlock()

	redirMux.Lock()
	ports.RedirPort = runningPort(redirListener, requestedPorts.RedirPort)
	redirMux.Unlock()

	tproxyMux.Lock()
	ports.TProxyPort = runningPort(tproxyListener, requestedPorts.TProxyPort)
	tproxyMux.Unlock()

	mixedMux.Lock()
	ports.MixedPort = runningPort(mixedListener, requestedPorts.MixedPort)
	mixedMux.Unlock()

	ssMux.Lock()
	ports.ShadowSocksConfig = requestedPorts.ShadowSocksConfig
	ssMux.Unlock()

	vmessMux.Lock()
	ports.VmessConfig = requestedPorts.VmessConfig
	vmessMux.Unlock()

	return ports
}

// runningPort returns the port of listener, or requested when it is not running.
func runningPort[T portListener](listener T, requested int) int {
	var none T
	if listener == none {
		return requested
	}
	return addressPort(listener.Address())
}

func addressPort(address string) int {
	_, portStr, err := net.SplitHostPort(address)
	if err != nil {
		return 0
	}
	port, _ := strconv.Atoi(portStr)
	return port
}

func genAddr(host string, port int, allowLan bool) string {
	if allowLan {
		if host == "*" {
			return fmt.Sprintf(":%d", port)
		}
		return net.JoinHostPort(host, strconv.Itoa(port))
	}

	return fmt.Sprintf("127.0.0.1:%d", port)
}

func closeTunListenerLocked() error {
	if tunLister == nil {
		return nil
	}
	if err := tunLister.Close(); err != nil {
		return err
	}
	tunLister = nil
	return nil
}

func Cleanup() {
	tunMux.Lock()
	defer tunMux.Unlock()
	if err := closeTunListenerLocked(); err != nil {
		log.Warnln("Close TUN listener error: %s", err)
	}
}
