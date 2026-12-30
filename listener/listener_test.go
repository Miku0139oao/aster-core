package listener

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	C "github.com/Miku0139oao/aster-core/constant"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	IN "github.com/Miku0139oao/aster-core/listener/inbound"
	"github.com/Miku0139oao/aster-core/listener/socks"
	LT "github.com/Miku0139oao/aster-core/listener/tunnel"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/stretchr/testify/require"
)

type patchTestConfig string

func (c patchTestConfig) Name() string { return string(c) }
func (c patchTestConfig) Equal(other C.InboundConfig) bool {
	value, ok := other.(patchTestConfig)
	return ok && value == c
}

type patchTestListener struct {
	name                   string
	config                 patchTestConfig
	address                string
	active                 map[string]*patchTestListener
	events                 *[]string
	listenErr              error
	startBeforeListenError bool
	closeErr               error
	listening              bool
	listenCall             int
	closeCall              int
}

func (l *patchTestListener) Name() string            { return l.name }
func (l *patchTestListener) Address() string         { return l.address }
func (l *patchTestListener) RawAddress() string      { return l.address }
func (l *patchTestListener) Config() C.InboundConfig { return l.config }
func (l *patchTestListener) Listen(C.Tunnel) error {
	l.listenCall++
	if l.events != nil {
		*l.events = append(*l.events, "listen:"+l.name)
	}
	if l.listenErr != nil && !l.startBeforeListenError {
		return l.listenErr
	}
	if l.address != "" && l.active != nil {
		if owner := l.active[l.address]; owner != nil && owner != l {
			return fmt.Errorf("address %s already in use by %s", l.address, owner.name)
		}
		l.active[l.address] = l
		l.listening = true
	}
	return l.listenErr
}

func (l *patchTestListener) Close() error {
	l.closeCall++
	if l.events != nil {
		*l.events = append(*l.events, "close:"+l.name)
	}
	if l.listening && l.active != nil && l.active[l.address] == l {
		delete(l.active, l.address)
	}
	l.listening = false
	return l.closeErr
}

func activatePatchTestListener(l *patchTestListener) {
	if l.address != "" && l.active != nil {
		l.active[l.address] = l
		l.listening = true
	}
}

func replaceInboundListenersForTest(t *testing.T, listeners map[string]C.InboundListener) {
	t.Helper()
	inboundMux.Lock()
	previous := inboundListeners
	previousUnusable := unusableInboundListeners
	inboundListeners = listeners
	unusableInboundListeners = map[string]struct{}{}
	inboundMux.Unlock()
	t.Cleanup(func() {
		inboundMux.Lock()
		inboundListeners = previous
		unusableInboundListeners = previousUnusable
		inboundMux.Unlock()
	})
}

func TestPatchInboundListenersPreclosesInDeterministicOrderForAddressTransfer(t *testing.T) {
	var events []string
	active := make(map[string]*patchTestListener)
	oldB := &patchTestListener{name: "old-b", config: "old-b", address: "address-b", active: active, events: &events}
	oldZ := &patchTestListener{name: "old-z", config: "old-z", address: "transferred-address", active: active, events: &events}
	activatePatchTestListener(oldB)
	activatePatchTestListener(oldZ)
	replaceInboundListenersForTest(t, map[string]C.InboundListener{"z": oldZ, "b": oldB})

	newA := &patchTestListener{name: "new-a", config: "new-a", address: "transferred-address", active: active, events: &events}
	newB := &patchTestListener{name: "new-b", config: "new-b", address: "address-b", active: active, events: &events}
	err := PatchInboundListeners(map[string]C.InboundListener{"b": newB, "a": newA}, nil, true)

	require.NoError(t, err)
	require.Equal(t, []string{"close:old-b", "close:old-z", "listen:new-a", "listen:new-b"}, events)
	require.Same(t, newA, inboundListeners["a"])
	require.Same(t, newB, inboundListeners["b"])
	require.NotContains(t, inboundListeners, "z")
}

func TestPatchInboundListenersFailedListenRestoresOnlyCleanedReplacements(t *testing.T) {
	var events []string
	active := make(map[string]*patchTestListener)
	oldA := &patchTestListener{name: "old-a", config: "old-a", address: "address-a", active: active, events: &events}
	oldB := &patchTestListener{name: "old-b", config: "old-b", address: "address-b", active: active, events: &events}
	activatePatchTestListener(oldA)
	activatePatchTestListener(oldB)
	replaceInboundListenersForTest(t, map[string]C.InboundListener{"b": oldB, "a": oldA})

	newA := &patchTestListener{
		name:    "new-a",
		config:  "new-a",
		address: "address-a",
		active:  active,
		events:  &events,
	}
	newB := &patchTestListener{
		name:                   "new-b",
		config:                 "new-b",
		address:                "address-b",
		active:                 active,
		events:                 &events,
		listenErr:              errors.New("listen b failed"),
		startBeforeListenError: true,
		closeErr:               errors.New("cleanup b failed"),
	}
	err := PatchInboundListeners(map[string]C.InboundListener{"b": newB, "a": newA}, nil, true)

	require.ErrorContains(t, err, "listen b failed")
	require.ErrorContains(t, err, "cleanup b failed")
	require.ErrorContains(t, err, "replacement cleanup failed")
	require.Equal(t, []string{
		"close:old-a", "close:old-b",
		"listen:new-a", "listen:new-b",
		"close:new-b", "close:new-a",
		"listen:old-a",
	}, events)
	require.Equal(t, 1, newB.closeCall)
	require.Equal(t, 1, oldB.closeCall)
	require.Same(t, oldA, inboundListeners["a"])
	require.Same(t, newB, inboundListeners["b"])
}

func TestPatchInboundListenersAggregatesPrecloseErrors(t *testing.T) {
	var events []string
	oldA := &patchTestListener{name: "old-a", config: "old-a", events: &events, closeErr: errors.New("close a failed")}
	oldB := &patchTestListener{name: "old-b", config: "old-b", events: &events, closeErr: errors.New("close b failed")}
	replaceInboundListenersForTest(t, map[string]C.InboundListener{"b": oldB, "a": oldA})
	added := &patchTestListener{name: "added", config: "added", events: &events}

	err := PatchInboundListeners(map[string]C.InboundListener{"added": added}, nil, true)

	require.ErrorContains(t, err, "close a failed")
	require.ErrorContains(t, err, "close b failed")
	require.Equal(t, []string{"close:old-a", "close:old-b"}, events)
	require.Zero(t, added.listenCall)
	require.Same(t, oldA, inboundListeners["a"])
	require.Same(t, oldB, inboundListeners["b"])
}

func TestPatchInboundListenersKeepsReplacementWhenRollbackCloseFails(t *testing.T) {
	old := &patchTestListener{name: "service", config: "old"}
	replaceInboundListenersForTest(t, map[string]C.InboundListener{"service": old})
	replacement := &patchTestListener{
		name:                   "service",
		config:                 "new",
		listenErr:              errors.New("listen failed"),
		startBeforeListenError: true,
		closeErr:               errors.New("close failed"),
	}

	err := PatchInboundListeners(map[string]C.InboundListener{"service": replacement}, nil, true)

	require.ErrorContains(t, err, "listen failed")
	require.ErrorContains(t, err, "close failed")
	require.Same(t, replacement, inboundListeners["service"])
	require.Zero(t, old.listenCall)
}

func TestPatchInboundListenersRebuildsListenerLeftUnusableByRollback(t *testing.T) {
	active := make(map[string]*patchTestListener)
	old := &patchTestListener{name: "service", config: "old", address: "address", active: active}
	activatePatchTestListener(old)
	replaceInboundListenersForTest(t, map[string]C.InboundListener{"service": old})
	stuck := &patchTestListener{
		name:                   "service",
		config:                 "new",
		address:                "address",
		active:                 active,
		listenErr:              errors.New("listen failed"),
		startBeforeListenError: true,
		closeErr:               errors.New("close failed"),
	}

	require.Error(t, PatchInboundListeners(map[string]C.InboundListener{"service": stuck}, nil, true))
	require.Same(t, stuck, inboundListeners["service"])

	// The registered listener is not serving, so an identical config must not be
	// mistaken for a healthy listener that can be reused: the next patch has to
	// retry closing it and bind a fresh one.
	stuck.closeErr = nil
	replacement := &patchTestListener{name: "service", config: "new", address: "address", active: active}
	require.NoError(t, PatchInboundListeners(map[string]C.InboundListener{"service": replacement}, nil, true))
	require.Same(t, replacement, inboundListeners["service"])
	require.Equal(t, 2, stuck.closeCall)
	require.Equal(t, 1, replacement.listenCall)
	require.NotContains(t, unusableInboundListeners, "service")
}

type patchNetAddr string

func (a patchNetAddr) Network() string { return "tcp" }
func (a patchNetAddr) String() string  { return string(a) }

type patchNetListener struct {
	closed    chan struct{}
	closeOnce sync.Once
	closeCall int
}

func newPatchNetListener() *patchNetListener {
	return &patchNetListener{closed: make(chan struct{})}
}

func (l *patchNetListener) Accept() (net.Conn, error) {
	<-l.closed
	return nil, net.ErrClosed
}

func (l *patchNetListener) Close() error {
	l.closeCall++
	closed := false
	l.closeOnce.Do(func() {
		closed = true
		close(l.closed)
	})
	if !closed {
		return net.ErrClosed
	}
	return nil
}
func (l *patchNetListener) Addr() net.Addr { return patchNetAddr("127.0.0.1:0") }

type patchListenConfig struct {
	listenCall int
	failListen map[int]error
	listeners  []*patchNetListener
}

func (c *patchListenConfig) Listen(context.Context, string, string) (net.Listener, error) {
	c.listenCall++
	if err := c.failListen[c.listenCall]; err != nil {
		return nil, err
	}
	listener := newPatchNetListener()
	c.listeners = append(c.listeners, listener)
	return listener, nil
}

func (*patchListenConfig) ListenPacket(context.Context, string, string) (net.PacketConn, error) {
	return nil, errors.New("unexpected packet listener")
}

func TestSliceBackedInboundCleansPartialListenAndRestarts(t *testing.T) {
	lc := &patchListenConfig{failListen: map[int]error{2: errors.New("second listen failed")}}
	in, err := IN.NewHTTP(&IN.HTTPOption{BaseOption: IN.BaseOption{
		NameStr:            "http",
		Listen:             "127.0.0.1",
		Port:               "10000-10001",
		ListenConfigForAPI: lc,
	}})
	require.NoError(t, err)

	err = in.Listen(nil)
	require.ErrorContains(t, err, "second listen failed")
	require.Len(t, lc.listeners, 1)
	require.Equal(t, 1, lc.listeners[0].closeCall)
	require.NoError(t, in.Close())
	require.Equal(t, 1, lc.listeners[0].closeCall)

	lc.failListen = nil
	require.NoError(t, in.Listen(nil))
	require.NoError(t, in.Close())
	require.NoError(t, in.Close())
	require.NoError(t, in.Listen(nil))
	require.NoError(t, in.Close())
	for _, listener := range lc.listeners {
		require.Equal(t, 1, listener.closeCall)
	}
}

func TestSliceBackedInboundCleansChildConstructorFailure(t *testing.T) {
	lc := &patchListenConfig{}
	in, err := IN.NewHTTP(&IN.HTTPOption{
		BaseOption: IN.BaseOption{
			NameStr:            "http",
			Listen:             "127.0.0.1",
			Port:               "10000",
			ListenConfigForAPI: lc,
		},
		Certificate: "invalid certificate",
		PrivateKey:  "invalid private key",
	})
	require.NoError(t, err)

	require.Error(t, in.Listen(nil))
	require.Len(t, lc.listeners, 1)
	require.Equal(t, 1, lc.listeners[0].closeCall)
	require.NoError(t, in.Close())
	require.Equal(t, 1, lc.listeners[0].closeCall)
}

func TestPatchInboundListenersRestoredSliceListenerCanCloseAndRestart(t *testing.T) {
	lc := &patchListenConfig{}
	old, err := IN.NewHTTP(&IN.HTTPOption{BaseOption: IN.BaseOption{
		NameStr:            "service",
		Listen:             "127.0.0.1",
		Port:               "10000",
		ListenConfigForAPI: lc,
	}})
	require.NoError(t, err)
	require.NoError(t, old.Listen(nil))
	replaceInboundListenersForTest(t, map[string]C.InboundListener{"service": old})

	replacement := &patchTestListener{name: "replacement", config: "replacement", listenErr: errors.New("replacement failed")}
	err = PatchInboundListeners(map[string]C.InboundListener{"service": replacement}, nil, true)
	require.ErrorContains(t, err, "replacement failed")
	require.Equal(t, 1, replacement.closeCall)
	require.Same(t, old, inboundListeners["service"])
	require.Len(t, lc.listeners, 2)
	require.Equal(t, 1, lc.listeners[0].closeCall)

	require.NoError(t, old.Close())
	require.NoError(t, old.Close())
	require.NoError(t, old.Listen(nil))
	require.NoError(t, old.Close())
	for _, listener := range lc.listeners {
		require.Equal(t, 1, listener.closeCall)
	}
}

type tunLifecycleTestListener struct {
	config      LC.Tun
	address     string
	reloadCalls int
	closeCalls  int
	closeErr    error
}

func (l *tunLifecycleTestListener) OnReload()       { l.reloadCalls++ }
func (l *tunLifecycleTestListener) Config() LC.Tun  { return l.config }
func (l *tunLifecycleTestListener) Address() string { return l.address }
func (l *tunLifecycleTestListener) Close() error {
	l.closeCalls++
	return l.closeErr
}

func replaceTunLifecycleForTest(t *testing.T, config LC.Tun, current tunListener, factory func(LC.Tun, C.Tunnel) (tunListener, error)) {
	t.Helper()
	tunMux.Lock()
	previousConfig := LastTunConf
	previousListener := tunLister
	previousFactory := newTunListener
	LastTunConf = config
	tunLister = current
	newTunListener = factory
	tunMux.Unlock()
	t.Cleanup(func() {
		tunMux.Lock()
		LastTunConf = previousConfig
		tunLister = previousListener
		newTunListener = previousFactory
		tunMux.Unlock()
	})
}

func TestReCreateTunRejectsInvalidCongestionControllerWithoutClosingListener(t *testing.T) {
	for _, method := range []string{"recreate", "patch"} {
		for _, enabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/enabled=%t", method, enabled), func(t *testing.T) {
				previousConfig := LC.Tun{Enable: true, Stack: C.TunGvisor, CongestionController: "not-a-controller"}
				previousListener := &tunLifecycleTestListener{config: previousConfig}
				factoryCalls := 0
				replaceTunLifecycleForTest(t, previousConfig, previousListener, func(LC.Tun, C.Tunnel) (tunListener, error) {
					factoryCalls++
					return nil, errors.New("unexpected TUN creation")
				})
				requestedConfig := previousConfig
				requestedConfig.Stack = C.TunMips
				requestedConfig.Enable = enabled
				var err error
				if method == "recreate" {
					err = ReCreateTun(requestedConfig, nil)
				} else {
					err = PatchTun(func(current LC.Tun) (LC.Tun, error) {
						require.True(t, current.Equal(previousConfig))
						current.Stack = C.TunMips
						current.Enable = enabled
						return current, nil
					}, nil)
				}
				require.ErrorContains(t, err, "invalid tun congestion-controller")
				require.Zero(t, previousListener.closeCalls)
				require.Zero(t, factoryCalls)
				require.Same(t, previousListener, tunLister)
				require.True(t, LastTunConf.Equal(previousConfig))
			})
		}
	}
}

func TestReCreateTunCongestionControllerPreservesValue(t *testing.T) {
	for _, control := range []string{"", "BbR3"} {
		t.Run("control="+control, func(t *testing.T) {
			previousConfig := LC.Tun{Enable: true, Stack: C.TunMips, CongestionController: "cubic"}
			previousListener := &tunLifecycleTestListener{config: previousConfig}
			requestedConfig := previousConfig
			requestedConfig.CongestionController = control
			replacement := &tunLifecycleTestListener{config: requestedConfig}
			factoryCalls := 0
			replaceTunLifecycleForTest(t, previousConfig, previousListener, func(got LC.Tun, _ C.Tunnel) (tunListener, error) {
				factoryCalls++
				require.Equal(t, control, got.CongestionController)
				return replacement, nil
			})
			require.NoError(t, ReCreateTun(requestedConfig, nil))
			require.Equal(t, 1, factoryCalls)
			require.Equal(t, 1, previousListener.closeCalls)
			require.Same(t, replacement, tunLister)
			require.Equal(t, control, LastTunConf.CongestionController)
		})
	}
}

func TestReCreateTunRetriesEnabledSameConfigWithoutListener(t *testing.T) {
	config := LC.Tun{Enable: true, Device: "same-config"}
	creationErr := errors.New("requested creation failed")
	calls := 0
	replaceTunLifecycleForTest(t, config, nil, func(got LC.Tun, _ C.Tunnel) (tunListener, error) {
		calls++
		require.True(t, got.Equal(config))
		return nil, creationErr
	})

	err := ReCreateTun(config, nil)

	require.ErrorIs(t, err, creationErr)
	require.Equal(t, 1, calls)
	require.Nil(t, tunLister)
	require.True(t, LastTunConf.Equal(config))
}

func TestReCreateTunRestoresPreviousListenerAfterReplacementFailure(t *testing.T) {
	previousConfig := LC.Tun{Enable: true, Device: "previous"}
	requestedConfig := LC.Tun{Enable: true, Device: "requested"}
	previousListener := &tunLifecycleTestListener{config: previousConfig, address: "previous"}
	restoredListener := &tunLifecycleTestListener{config: previousConfig, address: "restored"}
	creationErr := errors.New("requested creation failed")
	var calls []LC.Tun
	replaceTunLifecycleForTest(t, previousConfig, previousListener, func(config LC.Tun, _ C.Tunnel) (tunListener, error) {
		calls = append(calls, config)
		if len(calls) == 1 {
			return nil, creationErr
		}
		return restoredListener, nil
	})

	err := ReCreateTun(requestedConfig, nil)

	require.ErrorIs(t, err, creationErr)
	require.Len(t, calls, 2)
	require.True(t, calls[0].Equal(requestedConfig))
	require.True(t, calls[1].Equal(previousConfig))
	require.Equal(t, 1, previousListener.closeCalls)
	require.Same(t, restoredListener, tunLister)
	require.True(t, LastTunConf.Equal(previousConfig))
}

func TestReCreateTunStopsWhenPreviousListenerCloseFails(t *testing.T) {
	previousConfig := LC.Tun{Enable: true, Device: "previous"}
	requestedConfig := LC.Tun{Enable: true, Device: "requested"}
	closeErr := errors.New("close failed")
	previousListener := &tunLifecycleTestListener{config: previousConfig, closeErr: closeErr}
	factoryCalls := 0
	replaceTunLifecycleForTest(t, previousConfig, previousListener, func(LC.Tun, C.Tunnel) (tunListener, error) {
		factoryCalls++
		return &tunLifecycleTestListener{}, nil
	})

	err := ReCreateTun(requestedConfig, nil)

	require.ErrorIs(t, err, closeErr)
	require.Equal(t, 1, previousListener.closeCalls)
	require.Zero(t, factoryCalls)
	require.Same(t, previousListener, tunLister)
	require.True(t, LastTunConf.Equal(previousConfig))
}

func TestReCreateTunJoinsRequestedAndRestoreFailures(t *testing.T) {
	previousConfig := LC.Tun{Enable: true, Device: "previous"}
	requestedConfig := LC.Tun{Enable: true, Device: "requested"}
	previousListener := &tunLifecycleTestListener{config: previousConfig}
	creationErr := errors.New("requested creation failed")
	restoreErr := errors.New("restore failed")
	calls := 0
	replaceTunLifecycleForTest(t, previousConfig, previousListener, func(LC.Tun, C.Tunnel) (tunListener, error) {
		calls++
		if calls == 1 {
			return nil, creationErr
		}
		return nil, restoreErr
	})

	err := ReCreateTun(requestedConfig, nil)

	require.ErrorIs(t, err, creationErr)
	require.ErrorIs(t, err, restoreErr)
	require.ErrorContains(t, err, "restore previous TUN listener")
	require.Equal(t, 2, calls)
	require.Nil(t, tunLister)
	require.True(t, LastTunConf.Equal(previousConfig))
}

type recreateStubTunnel struct{}

func (recreateStubTunnel) HandleTCPConn(net.Conn, *C.Metadata)      {}
func (recreateStubTunnel) HandleUDPPacket(C.UDPPacket, *C.Metadata) {}
func (recreateStubTunnel) NatTable() C.NatTable                     { return nil }

func TestReCreateRedirRetriesUDPWithoutReplacingTCP(t *testing.T) {
	redirMux.Lock()
	oldTCP, oldUDP := redirListener, redirUDPListener
	redirListener, redirUDPListener = nil, nil
	redirMux.Unlock()
	t.Cleanup(func() {
		ReCreateRedir(0, recreateStubTunnel{})
		redirMux.Lock()
		if redirListener != nil {
			_ = redirListener.Close()
		}
		if redirUDPListener != nil {
			_ = redirUDPListener.Close()
		}
		redirListener, redirUDPListener = oldTCP, oldUDP
		redirMux.Unlock()
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	prevAllow, prevBind := AllowLan(), BindAddress()
	SetAllowLan(false)
	SetBindAddress("*")
	t.Cleanup(func() {
		SetAllowLan(prevAllow)
		SetBindAddress(prevBind)
	})

	ReCreateRedir(port, recreateStubTunnel{})
	require.NotNil(t, redirListener)
	firstTCP := redirListener

	ReCreateRedir(port, recreateStubTunnel{})
	require.Same(t, firstTCP, redirListener)
	require.Equal(t, port, GetPorts().RedirPort)
}

func TestReCreateTProxyRetriesUDPIndependently(t *testing.T) {
	tproxyMux.Lock()
	oldTCP, oldUDP := tproxyListener, tproxyUDPListener
	tproxyListener, tproxyUDPListener = nil, nil
	tproxyMux.Unlock()
	t.Cleanup(func() {
		ReCreateTProxy(0, recreateStubTunnel{})
		tproxyMux.Lock()
		if tproxyListener != nil {
			_ = tproxyListener.Close()
		}
		if tproxyUDPListener != nil {
			_ = tproxyUDPListener.Close()
		}
		tproxyListener, tproxyUDPListener = oldTCP, oldUDP
		tproxyMux.Unlock()
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	prevAllow, prevBind := AllowLan(), BindAddress()
	SetAllowLan(false)
	SetBindAddress("*")
	t.Cleanup(func() {
		SetAllowLan(prevAllow)
		SetBindAddress(prevBind)
	})

	ReCreateTProxy(port, recreateStubTunnel{})
	firstTCP := tproxyListener
	ReCreateTProxy(port, recreateStubTunnel{})
	if firstTCP != nil {
		require.Same(t, firstTCP, tproxyListener)
	}
}

func TestGenAddrHandlesIPv6Hosts(t *testing.T) {
	tests := []struct {
		name     string
		host     string
		port     int
		allowLan bool
		want     string
	}{
		{name: "ipv6 loopback", host: "::1", port: 7890, allowLan: true, want: "[::1]:7890"},
		{name: "ipv6 wildcard", host: "::", port: 7890, allowLan: true, want: "[::]:7890"},
		{name: "wildcard", host: "*", port: 7890, allowLan: true, want: ":7890"},
		{name: "ipv4", host: "1.2.3.4", port: 7890, allowLan: true, want: "1.2.3.4:7890"},
		{name: "hostname", host: "localhost", port: 7890, allowLan: true, want: "localhost:7890"},
		{name: "lan disabled", host: "::1", port: 7890, allowLan: false, want: "127.0.0.1:7890"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, genAddr(test.host, test.port, test.allowLan))
		})
	}
}

func TestReCreateMixedAcceptsIPv6BindAddress(t *testing.T) {
	probe, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	require.NoError(t, probe.Close())

	mixedMux.Lock()
	oldTCP, oldUDP := mixedListener, mixedUDPLister
	mixedListener, mixedUDPLister = nil, nil
	mixedMux.Unlock()
	t.Cleanup(func() {
		mixedMux.Lock()
		if mixedListener != nil {
			_ = mixedListener.Close()
		}
		if mixedUDPLister != nil {
			_ = mixedUDPLister.Close()
		}
		mixedListener, mixedUDPLister = oldTCP, oldUDP
		mixedMux.Unlock()
	})

	prevAllow, prevBind := AllowLan(), BindAddress()
	SetAllowLan(true)
	SetBindAddress("::1")
	t.Cleanup(func() {
		SetAllowLan(prevAllow)
		SetBindAddress(prevBind)
	})

	ReCreateMixed(port, recreateStubTunnel{})

	require.NotNil(t, mixedListener, "an IPv6 bind address must not be silently treated as port zero")
	require.Equal(t, fmt.Sprintf("[::1]:%d", port), mixedListener.RawAddress())
	require.Equal(t, port, GetPorts().MixedPort)
}

func TestPatchTunnelKeepsProxyNamesContainingSlash(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	tunnelMux.Lock()
	oldTCP, oldUDP := tunnelTCPListeners, tunnelUDPListeners
	tunnelTCPListeners = map[tunnelKey]*LT.Listener{}
	tunnelUDPListeners = map[tunnelKey]*LT.PacketConn{}
	tunnelMux.Unlock()
	t.Cleanup(func() {
		tunnelMux.Lock()
		for _, l := range tunnelTCPListeners {
			_ = l.Close()
		}
		for _, l := range tunnelUDPListeners {
			_ = l.Close()
		}
		tunnelTCPListeners, tunnelUDPListeners = oldTCP, oldUDP
		tunnelMux.Unlock()
	})

	tunnels := []LC.Tunnel{{
		Network: []string{"tcp"},
		Address: fmt.Sprintf("127.0.0.1:%d", port),
		Target:  "10.0.0.1:80",
		Proxy:   "HK/01",
	}}
	PatchTunnel(tunnels, recreateStubTunnel{})
	require.Len(t, tunnelTCPListeners, 1)
	first := tunnelTCPListeners[tunnelKey{network: "tcp", addr: tunnels[0].Address, target: "10.0.0.1:80", proxy: "HK/01"}]
	require.NotNil(t, first)

	// An unchanged reload must neither recreate nor panic on the old entry.
	PatchTunnel(tunnels, recreateStubTunnel{})
	require.Len(t, tunnelTCPListeners, 1)
	require.Same(t, first, tunnelTCPListeners[tunnelKey{network: "tcp", addr: tunnels[0].Address, target: "10.0.0.1:80", proxy: "HK/01"}])

	// Removing the tunnel must close the exact entry, not a truncated key.
	PatchTunnel(nil, recreateStubTunnel{})
	require.Empty(t, tunnelTCPListeners)
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	return port
}

func TestReCreateMixedKeepsTCPAndRetriesUDP(t *testing.T) {
	mixedMux.Lock()
	oldTCP, oldUDP, oldNewUDP := mixedListener, mixedUDPLister, newMixedUDP
	mixedListener, mixedUDPLister = nil, nil
	mixedMux.Unlock()
	t.Cleanup(func() {
		mixedMux.Lock()
		if mixedListener != nil {
			_ = mixedListener.Close()
		}
		if mixedUDPLister != nil {
			_ = mixedUDPLister.Close()
		}
		mixedListener, mixedUDPLister, newMixedUDP = oldTCP, oldUDP, oldNewUDP
		mixedMux.Unlock()
	})

	port := freeTCPPort(t)

	prevAllow, prevBind := AllowLan(), BindAddress()
	SetAllowLan(false)
	SetBindAddress("*")
	t.Cleanup(func() {
		SetAllowLan(prevAllow)
		SetBindAddress(prevBind)
	})

	newMixedUDP = func(string, C.Tunnel, ...inbound.Addition) (*socks.UDPListener, error) {
		return nil, errors.New("udp bind failed")
	}
	ReCreateMixed(port, recreateStubTunnel{})
	require.NotNil(t, mixedListener, "a UDP bind failure must not tear down the TCP mixed listener")
	require.Nil(t, mixedUDPLister)
	require.Equal(t, port, GetPorts().MixedPort)
	firstTCP := mixedListener

	// Bind the retry on an OS-assigned UDP port: the mixed port may fall inside
	// a Windows excluded UDP port range.
	newMixedUDP = func(_ string, tunnel C.Tunnel, _ ...inbound.Addition) (*socks.UDPListener, error) {
		return socks.NewUDP("127.0.0.1:0", tunnel)
	}
	ReCreateMixed(port, recreateStubTunnel{})
	require.Same(t, firstTCP, mixedListener, "a later reload must retry UDP without replacing TCP")
	require.NotNil(t, mixedUDPLister)
}

func TestReCreateShadowSocksAndVmessLogMalformedConfig(t *testing.T) {
	sub := log.SubscribeLevel(log.ERROR)
	require.NotNil(t, sub)
	t.Cleanup(func() { log.UnSubscribe(sub) })

	ReCreateShadowSocks("ss://%zz", recreateStubTunnel{})
	ReCreateVmess("vmess://%zz", recreateStubTunnel{})

	var payloads []string
	timeout := time.After(2 * time.Second)
	for len(payloads) < 2 {
		select {
		case event := <-sub:
			if strings.Contains(event.Payload, "Start ShadowSocks server error") ||
				strings.Contains(event.Payload, "Start Vmess server error") {
				payloads = append(payloads, event.Payload)
			}
		case <-timeout:
			t.Fatalf("malformed ss-config/vmess-config parse errors were not logged, got %q", payloads)
		}
	}
}

func TestGetPortsAndTuicConfConcurrentWithRecreate(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	prevAllow, prevBind := AllowLan(), BindAddress()
	SetAllowLan(false)
	SetBindAddress("*")
	t.Cleanup(func() {
		ReCreateHTTP(0, recreateStubTunnel{})
		SetAllowLan(prevAllow)
		SetBindAddress(prevBind)
	})

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = GetPorts()
			_ = GetTuicConf()
			_ = GetLastTuicConf()
			_ = AllowLan()
			_ = BindAddress()
			_ = GetTunConf()
		}
	}()
	go func() {
		defer wg.Done()
		defer close(stop)
		for i := 0; i < 10; i++ {
			ReCreateHTTP(port, recreateStubTunnel{})
			ReCreateTuic(LC.TuicServer{Enable: false, Listen: "127.0.0.1:8443"}, recreateStubTunnel{})
		}
	}()
	wg.Wait()
	require.Equal(t, port, GetPorts().Port)
}

// portSetting describes one port based setting for the tests below.
type portSetting struct {
	name     string
	key      string
	recreate func(int, C.Tunnel) error
	port     func(*Ports) int
	// udpAddress is set for the settings whose UDP listener is tested along with
	// the TCP one. It returns an empty string while the UDP listener is down.
	udpAddress func() string
}

var (
	httpSetting = portSetting{
		name: "http", key: "port", recreate: ReCreateHTTP,
		port: func(ports *Ports) int { return ports.Port },
	}
	socksSetting = portSetting{
		name: "socks", key: "socks-port", recreate: ReCreateSocks,
		port: func(ports *Ports) int { return ports.SocksPort },
		udpAddress: func() string {
			if socksUDPListener == nil {
				return ""
			}
			return socksUDPListener.RawAddress()
		},
	}
	redirSetting = portSetting{
		name: "redir", key: "redir-port", recreate: ReCreateRedir,
		port: func(ports *Ports) int { return ports.RedirPort },
	}
	tproxySetting = portSetting{
		name: "tproxy", key: "tproxy-port", recreate: ReCreateTProxy,
		port: func(ports *Ports) int { return ports.TProxyPort },
	}
	mixedSetting = portSetting{
		name: "mixed", key: "mixed-port", recreate: ReCreateMixed,
		port: func(ports *Ports) int { return ports.MixedPort },
		udpAddress: func() string {
			if mixedUDPLister == nil {
				return ""
			}
			return mixedUDPLister.RawAddress()
		},
	}
)

// isolateListenerSettings makes the listeners of a test use the IPv4 loopback
// address, and closes them and restores the previous settings afterwards.
func isolateListenerSettings(t *testing.T) {
	t.Helper()
	prevAllow, prevBind := AllowLan(), BindAddress()
	prevRequested, prevTuic := requestedPorts, LastTuicConf
	SetAllowLan(false)
	SetBindAddress("*")
	t.Cleanup(func() {
		for _, setting := range []portSetting{httpSetting, socksSetting, redirSetting, tproxySetting, mixedSetting} {
			require.NoError(t, setting.recreate(0, recreateStubTunnel{}))
		}
		require.NoError(t, ReCreateShadowSocks("", recreateStubTunnel{}))
		require.NoError(t, ReCreateVmess("", recreateStubTunnel{}))
		require.NoError(t, ReCreateTuic(LC.TuicServer{}, recreateStubTunnel{}))
		requestedPorts, LastTuicConf = prevRequested, prevTuic
		SetAllowLan(prevAllow)
		SetBindAddress(prevBind)
	})
}

func loopbackAddress(port int) string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
}

// freeLoopbackPort returns a port that is free for both TCP and UDP. Windows
// hands out TCP ports in sequence and can reserve a whole range for one
// protocol, so the two protocols take turns choosing the port.
func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	const attempts = 128
	var lastErr error
	for i := 0; i < attempts; i++ {
		var port int
		var err error
		if i%2 == 0 {
			port, err = probePortFromTCP()
		} else {
			port, err = probePortFromUDP()
		}
		if err == nil {
			return port
		}
		lastErr = err
	}
	t.Fatalf("no loopback port is free for both TCP and UDP after %d attempts, last error: %v", attempts, lastErr)
	return 0
}

// probePortFromTCP lets TCP choose a port and checks that UDP can use it too.
func probePortFromTCP() (int, error) {
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := tcp.Addr().(*net.TCPAddr).Port
	udp, err := net.ListenPacket("udp", loopbackAddress(port))
	if err != nil {
		return 0, errors.Join(err, tcp.Close())
	}
	return port, errors.Join(udp.Close(), tcp.Close())
}

// probePortFromUDP lets UDP choose a port and checks that TCP can use it too.
func probePortFromUDP() (int, error) {
	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := udp.LocalAddr().(*net.UDPAddr).Port
	tcp, err := net.Listen("tcp", loopbackAddress(port))
	if err != nil {
		return 0, errors.Join(err, udp.Close())
	}
	return port, errors.Join(tcp.Close(), udp.Close())
}

func occupyTCPPort(t *testing.T) (net.Listener, int) {
	t.Helper()
	port := freeLoopbackPort(t)
	occupied, err := net.Listen("tcp", loopbackAddress(port))
	require.NoError(t, err)
	t.Cleanup(func() { _ = occupied.Close() })
	return occupied, port
}

func occupyUDPPort(t *testing.T, port int) net.PacketConn {
	t.Helper()
	occupied, err := net.ListenPacket("udp", loopbackAddress(port))
	require.NoError(t, err)
	t.Cleanup(func() { _ = occupied.Close() })
	return occupied
}

func requireServing(t *testing.T, port int) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", loopbackAddress(port), 5*time.Second)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
}

func requireTCPPortFree(t *testing.T, port int) {
	t.Helper()
	probe, err := net.Listen("tcp", loopbackAddress(port))
	require.NoError(t, err)
	require.NoError(t, probe.Close())
}

func requireKeyedError(t *testing.T, err error, key string) {
	t.Helper()
	require.Error(t, err)
	require.True(t, strings.HasPrefix(err.Error(), key+": "), "error must start with the configuration key: %v", err)
}

// countLogged counts the retained warnings and errors that contain every part.
func countLogged(parts ...string) (count int) {
	for _, entry := range log.Recent() {
		matches := true
		for _, part := range parts {
			matches = matches && strings.Contains(entry.Message, part)
		}
		if matches {
			count++
		}
	}
	return count
}

func TestPortChangeKeepsOldListener(t *testing.T) {
	for _, setting := range []portSetting{httpSetting, socksSetting, redirSetting, mixedSetting} {
		t.Run(setting.name, func(t *testing.T) {
			isolateListenerSettings(t)
			port := freeLoopbackPort(t)
			require.NoError(t, setting.recreate(port, recreateStubTunnel{}))
			occupied, occupiedPort := occupyTCPPort(t)

			err := setting.recreate(occupiedPort, recreateStubTunnel{})
			requireKeyedError(t, err, setting.key)
			require.ErrorContains(t, err, loopbackAddress(occupiedPort))
			require.ErrorContains(t, err, "choose another port")
			var opErr *net.OpError
			require.ErrorAs(t, err, &opErr)
			require.Equal(t, 1, countLogged(setting.key+": ", loopbackAddress(occupiedPort)), "a failure must be logged once")

			requireServing(t, port)
			require.Equal(t, port, setting.port(GetPorts()))
			require.Equal(t, port, setting.port(GetRequestedPorts()))
			if setting.udpAddress != nil {
				require.Equal(t, loopbackAddress(port), setting.udpAddress())
			}

			require.NoError(t, occupied.Close())
			require.NoError(t, setting.recreate(occupiedPort, recreateStubTunnel{}))
			requireServing(t, occupiedPort)
			requireTCPPortFree(t, port)
			require.Equal(t, occupiedPort, setting.port(GetPorts()))
			if setting.udpAddress != nil {
				require.Equal(t, loopbackAddress(occupiedPort), setting.udpAddress())
			}
		})
	}
}

func TestBindAddressChangeRestoresOldListener(t *testing.T) {
	for _, setting := range []portSetting{httpSetting, socksSetting, mixedSetting} {
		t.Run(setting.name, func(t *testing.T) {
			isolateListenerSettings(t)
			port := freeLoopbackPort(t)
			require.NoError(t, setting.recreate(port, recreateStubTunnel{}))

			// Another name for the same address, so both cannot be bound at once.
			SetAllowLan(true)
			SetBindAddress("localhost")
			require.NoError(t, setting.recreate(port, recreateStubTunnel{}))
			requireServing(t, port)

			SetBindAddress("not an address")
			err := setting.recreate(port, recreateStubTunnel{})
			requireKeyedError(t, err, setting.key)
			require.ErrorContains(t, err, "not an address")
			requireServing(t, port)
			require.Equal(t, port, setting.port(GetPorts()))
			require.Equal(t, port, setting.port(GetRequestedPorts()))
			if setting.udpAddress != nil {
				require.Equal(t, "localhost:"+strconv.Itoa(port), setting.udpAddress())
			}

			SetAllowLan(false)
			require.NoError(t, setting.recreate(port, recreateStubTunnel{}))
			requireServing(t, port)
		})
	}
}

// The mixed port keeps serving TCP without UDP instead, see
// TestReCreateMixedKeepsTCPAndRetriesUDP.
func TestUDPFailureReleasesPortAndCanBeRetried(t *testing.T) {
	for _, setting := range []portSetting{socksSetting} {
		t.Run(setting.name, func(t *testing.T) {
			isolateListenerSettings(t)
			port := freeLoopbackPort(t)
			occupied := occupyUDPPort(t, port)

			err := setting.recreate(port, recreateStubTunnel{})
			requireKeyedError(t, err, setting.key)
			require.Zero(t, setting.port(GetPorts()), "a closed port must not be reported")
			require.Equal(t, port, setting.port(GetRequestedPorts()))
			require.Empty(t, setting.udpAddress())
			requireTCPPortFree(t, port)

			require.NoError(t, occupied.Close())
			require.NoError(t, setting.recreate(setting.port(GetRequestedPorts()), recreateStubTunnel{}))
			requireServing(t, port)
			require.Equal(t, port, setting.port(GetPorts()))
			require.Equal(t, loopbackAddress(port), setting.udpAddress())
		})
	}
}

func TestReCreateSocksOnlyStartsMissingUDP(t *testing.T) {
	isolateListenerSettings(t)
	port := freeLoopbackPort(t)
	require.NoError(t, ReCreateSocks(port, recreateStubTunnel{}))
	tcp := socksListener
	require.NoError(t, socksUDPListener.Close())
	socksUDPListener = nil
	occupied := occupyUDPPort(t, port)

	requireKeyedError(t, ReCreateSocks(port, recreateStubTunnel{}), "socks-port")
	require.Same(t, tcp, socksListener, "a TCP listener that was already running must stay")
	require.Nil(t, socksUDPListener)
	requireServing(t, port)

	require.NoError(t, occupied.Close())
	require.NoError(t, ReCreateSocks(port, recreateStubTunnel{}))
	require.Same(t, tcp, socksListener)
	require.NotNil(t, socksUDPListener)
}

func TestFailedStartKeepsRequestedPort(t *testing.T) {
	for _, setting := range []portSetting{httpSetting, socksSetting, redirSetting, tproxySetting, mixedSetting} {
		t.Run(setting.name, func(t *testing.T) {
			isolateListenerSettings(t)
			_, port := occupyTCPPort(t)

			requireKeyedError(t, setting.recreate(port, recreateStubTunnel{}), setting.key)
			require.Zero(t, setting.port(GetPorts()))
			require.Equal(t, port, setting.port(GetRequestedPorts()))

			require.NoError(t, setting.recreate(0, recreateStubTunnel{}))
			require.Zero(t, setting.port(GetRequestedPorts()), "a listener that was turned off must stay off")
		})
	}
}

type fakePortListener struct {
	address   string
	closeCall int
}

func (l *fakePortListener) RawAddress() string { return l.address }
func (l *fakePortListener) Address() string    { return l.address }
func (l *fakePortListener) Close() error {
	l.closeCall++
	return nil
}

func TestRebindPortJoinsRestoreFailure(t *testing.T) {
	startErr, restoreErr := errors.New("start failed"), errors.New("restore failed")
	oldTCP := &fakePortListener{address: "127.0.0.1:7890"}
	oldUDP := &fakePortListener{address: "127.0.0.1:7890"}
	tcp, udp := oldTCP, oldUDP
	listen := func(addr string) (*fakePortListener, error) {
		if addr == ":7890" {
			return nil, startErr
		}
		return nil, restoreErr
	}

	err := rebindPort(7890, ":7890",
		&socketSlot[*fakePortListener]{current: &tcp, listen: listen},
		&socketSlot[*fakePortListener]{current: &udp, listen: listen},
	)

	require.ErrorIs(t, err, startErr)
	require.ErrorIs(t, err, restoreErr)
	require.ErrorContains(t, err, "restore listener at 127.0.0.1:7890")
	require.Equal(t, 1, oldTCP.closeCall)
	require.Equal(t, 1, oldUDP.closeCall)
	require.Nil(t, tcp)
	require.Nil(t, udp)
}

func TestRebindPortClosesOldListenerLast(t *testing.T) {
	previous := &fakePortListener{address: "127.0.0.1:7890"}
	current := previous
	slot := &socketSlot[*fakePortListener]{current: &current, listen: func(addr string) (*fakePortListener, error) {
		require.Zero(t, previous.closeCall, "the previous port must stay open until the new one is")
		return &fakePortListener{address: addr}, nil
	}}

	require.NoError(t, rebindPort(7891, "127.0.0.1:7891", slot))
	require.Equal(t, 1, previous.closeCall)
	require.Equal(t, "127.0.0.1:7891", current.address)
}

func TestReCreateShadowSocksKeepsRawConfig(t *testing.T) {
	isolateListenerSettings(t)
	raw := "ss://aes-256-gcm:pass%2Fword@" + loopbackAddress(freeLoopbackPort(t))
	require.NoError(t, ReCreateShadowSocks(raw, recreateStubTunnel{}))
	first := shadowSocksListener
	require.NotNil(t, first)
	require.Equal(t, raw, GetRequestedPorts().ShadowSocksConfig)
	require.Equal(t, first.Config(), GetPorts().ShadowSocksConfig)

	require.NoError(t, ReCreateShadowSocks(GetRequestedPorts().ShadowSocksConfig, recreateStubTunnel{}))
	require.Same(t, first, shadowSocksListener)

	require.NoError(t, ReCreateShadowSocks("", recreateStubTunnel{}))
	require.True(t, shadowSocksListener == nil)
	require.Empty(t, GetRequestedPorts().ShadowSocksConfig)
}

func TestReCreateVmessKeepsRawConfig(t *testing.T) {
	isolateListenerSettings(t)
	raw := "vmess://user:b831381d-6324-4d53-ad4f-8cda48b30811@" + loopbackAddress(freeLoopbackPort(t))
	require.NoError(t, ReCreateVmess(raw, recreateStubTunnel{}))
	first := vmessListener
	require.NotNil(t, first)
	require.Equal(t, raw, GetRequestedPorts().VmessConfig)
	require.Equal(t, first.Config(), GetPorts().VmessConfig)

	require.NoError(t, ReCreateVmess(GetRequestedPorts().VmessConfig, recreateStubTunnel{}))
	require.Same(t, first, vmessListener)

	require.NoError(t, ReCreateVmess("", recreateStubTunnel{}))
	require.Nil(t, vmessListener)
}

func TestReCreateShadowSocksFailureKeepsOldListener(t *testing.T) {
	isolateListenerSettings(t)
	port := freeLoopbackPort(t)
	raw := "ss://aes-256-gcm:password@" + loopbackAddress(port)
	require.NoError(t, ReCreateShadowSocks(raw, recreateStubTunnel{}))
	first := shadowSocksListener

	_, occupiedPort := occupyTCPPort(t)
	requested := "ss://aes-256-gcm:password@" + loopbackAddress(occupiedPort)
	err := ReCreateShadowSocks(requested, recreateStubTunnel{})
	requireKeyedError(t, err, "ss-config")
	require.ErrorContains(t, err, "choose another port")
	require.Same(t, first, shadowSocksListener)
	require.Equal(t, requested, GetRequestedPorts().ShadowSocksConfig)
	requireServing(t, port)

	requireKeyedError(t, ReCreateShadowSocks("not a url", recreateStubTunnel{}), "ss-config")
	require.Same(t, first, shadowSocksListener)
	requireServing(t, port)

	// The same port cannot be bound twice, so this one is closed and put back.
	requireKeyedError(t, ReCreateShadowSocks("ss://unknown-method:password@"+loopbackAddress(port), recreateStubTunnel{}), "ss-config")
	restored := shadowSocksListener
	require.NotNil(t, restored)
	require.NotSame(t, first, restored)
	requireServing(t, port)

	require.NoError(t, ReCreateShadowSocks(raw, recreateStubTunnel{}))
	require.Same(t, restored, shadowSocksListener, "the running configuration must not be restarted")
}

func TestReCreateShadowSocksFailedStartLeavesNoListener(t *testing.T) {
	isolateListenerSettings(t)
	_, port := occupyTCPPort(t)
	raw := "ss://aes-256-gcm:password@" + loopbackAddress(port)
	requireKeyedError(t, ReCreateShadowSocks(raw, recreateStubTunnel{}), "ss-config")
	require.True(t, shadowSocksListener == nil)
	require.Empty(t, GetPorts().ShadowSocksConfig)
	require.Equal(t, raw, GetRequestedPorts().ShadowSocksConfig)
}

func TestListenerConfigErrorsHideCredentials(t *testing.T) {
	shareLink := base64.StdEncoding.EncodeToString([]byte(`{"v":"2","id":"b831381d-6324-4d53-ad4f-8cda48b30811"}`))
	for _, test := range []struct {
		name     string
		key      string
		recreate func(string, C.Tunnel) error
		config   string
		secret   string
	}{
		{name: "ss invalid escape", key: "ss-config", recreate: ReCreateShadowSocks, config: "ss://aes-256-gcm:hunter2%zz@127.0.0.1:1000", secret: "hunter2"},
		{name: "ss slash in password", key: "ss-config", recreate: ReCreateShadowSocks, config: "ss://aes-256-gcm:hunter2/x@127.0.0.1:1000", secret: "hunter2"},
		{name: "ss without address", key: "ss-config", recreate: ReCreateShadowSocks, config: "ss://hunter2", secret: "hunter2"},
		{name: "ss json", key: "ss-config", recreate: ReCreateShadowSocks, config: `{"Enable":true,"Password":"hunter2"}`, secret: "hunter2"},
		{name: "ss unsupported method", key: "ss-config", recreate: ReCreateShadowSocks, config: "ss://unknown:hunter2@127.0.0.1:0", secret: "hunter2"},
		{name: "vmess invalid port", key: "vmess-config", recreate: ReCreateVmess, config: "vmess://user:hunter2@127.0.0.1:port", secret: "hunter2"},
		{name: "vmess share link", key: "vmess-config", recreate: ReCreateVmess, config: "vmess://" + shareLink, secret: shareLink[:12]},
	} {
		t.Run(test.name, func(t *testing.T) {
			isolateListenerSettings(t)
			err := test.recreate(test.config, recreateStubTunnel{})
			requireKeyedError(t, err, test.key)
			require.NotContains(t, err.Error(), test.secret)
			require.Zero(t, countLogged(test.secret))
		})
	}
}

func TestReCreateTuicErrorHidesInlineKey(t *testing.T) {
	isolateListenerSettings(t)
	err := ReCreateTuic(LC.TuicServer{
		Enable:      true,
		Listen:      "127.0.0.1:0",
		Certificate: "-----BEGIN CERTIFICATE-----\nbroken\n-----END CERTIFICATE-----",
		PrivateKey:  "-----BEGIN PRIVATE KEY-----\nhunter2\n-----END PRIVATE KEY-----",
	}, recreateStubTunnel{})
	requireKeyedError(t, err, "tuic-server")
	require.NotContains(t, err.Error(), "-----BEGIN")
	require.NotContains(t, err.Error(), "hunter2")
}

func TestReCreateTuicKeepsUnchangedListener(t *testing.T) {
	isolateListenerSettings(t)
	config := LC.TuicServer{Enable: true, Listen: loopbackAddress(freeLoopbackPort(t)), Token: []string{"hunter2"}}
	require.NoError(t, ReCreateTuic(config, recreateStubTunnel{}))
	first := tuicListener
	require.NotNil(t, first)
	require.NotEqual(t, config.String(), first.Config().String(), "the listener fills in defaults")

	require.NoError(t, ReCreateTuic(config, recreateStubTunnel{}))
	require.Same(t, first, tuicListener)
	require.NoError(t, ReCreateTuic(GetLastTuicConf(), recreateStubTunnel{}))
	require.Same(t, first, tuicListener)

	// A real change at the same address replaces the listener.
	changed := config
	changed.Token = []string{"changed"}
	require.NoError(t, ReCreateTuic(changed, recreateStubTunnel{}))
	require.NotSame(t, first, tuicListener)
	require.Equal(t, changed, GetLastTuicConf())
}

func TestReCreateTuicFailureKeepsOldConfig(t *testing.T) {
	isolateListenerSettings(t)
	port := freeLoopbackPort(t)
	occupied := occupyUDPPort(t, port)
	unavailable := LC.TuicServer{Enable: true, Listen: loopbackAddress(port), Token: []string{"hunter2"}}

	// Without a running listener the request is remembered for the next attempt.
	err := ReCreateTuic(unavailable, recreateStubTunnel{})
	requireKeyedError(t, err, "tuic-server")
	require.NotContains(t, err.Error(), "hunter2")
	require.Nil(t, tuicListener)
	require.Equal(t, unavailable, GetLastTuicConf())

	running := LC.TuicServer{Enable: true, Listen: loopbackAddress(freeLoopbackPort(t)), Token: []string{"hunter2"}}
	require.NoError(t, ReCreateTuic(running, recreateStubTunnel{}))
	listener := tuicListener
	requireKeyedError(t, ReCreateTuic(unavailable, recreateStubTunnel{}), "tuic-server")
	require.Same(t, listener, tuicListener)
	require.Equal(t, running, GetLastTuicConf())

	require.NoError(t, occupied.Close())
	require.NoError(t, ReCreateTuic(unavailable, recreateStubTunnel{}))
	require.Equal(t, unavailable, GetLastTuicConf())
}

func TestBindHint(t *testing.T) {
	const privileges, taken = "insufficient privileges", "the port is taken"
	bindError := func(errno syscall.Errno) error {
		return fmt.Errorf("port: %w", &net.OpError{Op: "listen", Net: "tcp", Err: os.NewSyscallError("bind", errno)})
	}

	require.Contains(t, bindHint(bindError(syscall.EACCES)), privileges)
	require.Contains(t, bindHint(bindError(syscall.EPERM)), privileges)
	require.Contains(t, bindHint(bindError(syscall.EADDRINUSE)), taken)
	require.Empty(t, bindHint(bindError(syscall.ENOENT)))
	require.Empty(t, bindHint(errors.New("address already in use")))

	// The numbers of Winsock mean something else, or nothing, elsewhere.
	if runtime.GOOS == "windows" {
		require.Contains(t, bindHint(bindError(10013)), privileges)
		require.Contains(t, bindHint(bindError(10048)), taken)
	} else {
		require.Empty(t, bindHint(bindError(10013)))
		require.Empty(t, bindHint(bindError(10048)))
	}
}

func TestPatchInboundListenersErrorNamesAddress(t *testing.T) {
	replaceInboundListenersForTest(t, map[string]C.InboundListener{})
	listenErr := &net.OpError{Op: "listen", Net: "tcp", Err: os.NewSyscallError("bind", syscall.EADDRINUSE)}
	service := &patchTestListener{name: "service", config: "new", address: "127.0.0.1:7890,127.0.0.1:7891,127.0.0.1:7892", listenErr: listenErr}

	err := PatchInboundListeners(map[string]C.InboundListener{"service": service}, nil, true)

	require.ErrorIs(t, err, syscall.EADDRINUSE)
	require.ErrorContains(t, err, `listen on listener "service": `+listenErr.Error())
	require.ErrorContains(t, err, "address 127.0.0.1:7890 and 2 more; the port is taken")
}

// isolateTunnelListeners starts the test without tunnel listeners. It closes
// those the test leaves behind and puts the previous ones back.
func isolateTunnelListeners(t *testing.T) {
	t.Helper()
	tunnelMux.Lock()
	previousTCP, previousUDP := tunnelTCPListeners, tunnelUDPListeners
	tunnelTCPListeners = map[tunnelKey]*LT.Listener{}
	tunnelUDPListeners = map[tunnelKey]*LT.PacketConn{}
	tunnelMux.Unlock()
	t.Cleanup(func() {
		PatchTunnel(nil, recreateStubTunnel{})
		tunnelMux.Lock()
		tunnelTCPListeners, tunnelUDPListeners = previousTCP, previousUDP
		tunnelMux.Unlock()
	})
}

func TestPatchTunnelKeepsProxyNamesWithSlash(t *testing.T) {
	type addressed interface{ Address() string }

	// byProxy returns the running listeners of a network by their proxy.
	byProxy := map[string]func() map[string]addressed{
		"tcp": func() map[string]addressed {
			running := map[string]addressed{}
			for key, listener := range tunnelTCPListeners {
				running[key.proxy] = listener
			}
			return running
		},
		"udp": func() map[string]addressed {
			running := map[string]addressed{}
			for key, listener := range tunnelUDPListeners {
				running[key.proxy] = listener
			}
			return running
		},
	}

	for _, network := range []string{"tcp", "udp"} {
		t.Run(network, func(t *testing.T) {
			isolateTunnelListeners(t)
			listeners := byProxy[network]
			viaProxy := func(proxy string) LC.Tunnel {
				return LC.Tunnel{Network: []string{network}, Address: "127.0.0.1:0", Target: "127.0.0.1:1", Proxy: proxy}
			}
			first, second := viaProxy("HK/01"), viaProxy("HK/02")

			PatchTunnel([]LC.Tunnel{first}, recreateStubTunnel{})
			running := listeners()
			require.Len(t, running, 1)
			require.Contains(t, running, "HK/01")
			firstListener := running["HK/01"]
			firstAddress := firstListener.Address()

			// Applying the same configuration again keeps the listener.
			require.NotPanics(t, func() { PatchTunnel([]LC.Tunnel{first}, recreateStubTunnel{}) })
			running = listeners()
			require.Len(t, running, 1)
			require.Same(t, firstListener, running["HK/01"])
			require.Equal(t, firstAddress, running["HK/01"].Address())

			// Names that only differ after the slash are separate tunnels.
			PatchTunnel([]LC.Tunnel{first, second}, recreateStubTunnel{})
			running = listeners()
			require.Len(t, running, 2)
			require.Same(t, firstListener, running["HK/01"])
			require.Contains(t, running, "HK/02")
			secondListener := running["HK/02"]
			require.NotEqual(t, firstAddress, secondListener.Address())

			PatchTunnel([]LC.Tunnel{second}, recreateStubTunnel{})
			running = listeners()
			require.Len(t, running, 1)
			require.Same(t, secondListener, running["HK/02"])

			PatchTunnel(nil, recreateStubTunnel{})
			require.Empty(t, tunnelTCPListeners)
			require.Empty(t, tunnelUDPListeners)
		})
	}
}
