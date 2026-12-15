package route

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Miku0139oao/aster-core/component/dialer"
	"github.com/Miku0139oao/aster-core/component/resolver"
	"github.com/Miku0139oao/aster-core/hub/executor"
	"github.com/Miku0139oao/aster-core/listener"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/tunnel"

	"github.com/metacubex/http"
	"github.com/metacubex/http/httptest"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

type stubQueryResolver struct {
	exchanges atomic.Int32
}

func (r *stubQueryResolver) LookupIP(context.Context, string) ([]netip.Addr, error) {
	return nil, nil
}

func (r *stubQueryResolver) LookupIPv4(context.Context, string) ([]netip.Addr, error) {
	return nil, nil
}

func (r *stubQueryResolver) LookupIPv6(context.Context, string) ([]netip.Addr, error) {
	return nil, nil
}
func (r *stubQueryResolver) ResolveECH(context.Context, string) ([]byte, error) { return nil, nil }
func (r *stubQueryResolver) ExchangeContext(context.Context, *dns.Msg) (*dns.Msg, error) {
	r.exchanges.Add(1)
	return &dns.Msg{}, nil
}
func (r *stubQueryResolver) Invalid() bool    { return false }
func (r *stubQueryResolver) ClearCache()      {}
func (r *stubQueryResolver) ResetConnection() {}

func TestQueryDNSWithNilResolverReportsDisabled(t *testing.T) {
	previous := resolver.DefaultResolver
	t.Cleanup(func() { resolver.DefaultResolver = previous })

	resolver.DefaultResolver = nil
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "http://controller.example/dns/query?name=example.com", nil)
	queryDNS(recorder, request)
	require.Equal(t, http.StatusInternalServerError, recorder.Code)
	require.Contains(t, recorder.Body.String(), "DNS section is disabled")

	stub := &stubQueryResolver{}
	resolver.DefaultResolver = stub
	recorder = httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodGet, "http://controller.example/dns/query?name=example.com", nil)
	queryDNS(recorder, request)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.EqualValues(t, 1, stub.exchanges.Load())
}

type patchConfigState struct {
	mode      tunnel.TunnelMode
	allowLan  bool
	bindAddr  string
	disableV6 bool
	lastTun   LC.Tun
	lastTuic  LC.TuicServer
	iface     string
	routing   int32
}

func savePatchConfigState() patchConfigState {
	return patchConfigState{
		mode:      tunnel.Mode(),
		allowLan:  listener.AllowLan(),
		bindAddr:  listener.BindAddress(),
		disableV6: resolver.DisableIPv6(),
		lastTun:   listener.LastTunConf,
		lastTuic:  listener.LastTuicConf,
		iface:     dialer.DefaultInterface.Load(),
		routing:   dialer.DefaultRoutingMark.Load(),
	}
}

func restorePatchConfigState(state patchConfigState) {
	listener.ReCreateHTTP(0, tunnel.Tunnel)
	listener.SetAllowLan(state.allowLan)
	listener.SetBindAddress(state.bindAddr)
	listener.LastTunConf = state.lastTun
	listener.LastTuicConf = state.lastTuic
	tunnel.SetMode(state.mode)
	resolver.SetDisableIPv6(state.disableV6)
	dialer.DefaultInterface.Store(state.iface)
	dialer.DefaultRoutingMark.Store(state.routing)
}

func reserveLoopbackPort(t *testing.T) int {
	t.Helper()
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := probe.Addr().(*net.TCPAddr).Port
	require.NoError(t, probe.Close())
	return port
}

func TestConcurrentPatchConfigsKeepRequestedPort(t *testing.T) {
	previous := savePatchConfigState()
	t.Cleanup(func() { restorePatchConfigState(previous) })
	listener.LastTunConf = LC.Tun{}
	listener.SetAllowLan(false)
	listener.SetBindAddress("*")

	port := reserveLoopbackPort(t)

	start := make(chan struct{})
	var wait sync.WaitGroup
	var portResponse, modeResponse httptest.ResponseRecorder
	wait.Add(2)
	go func() {
		defer wait.Done()
		<-start
		request := httptest.NewRequest(http.MethodPatch, "http://controller.example/configs", strings.NewReader(`{"port":`+strconv.Itoa(port)+`}`))
		patchConfigs(&portResponse, request)
	}()
	go func() {
		defer wait.Done()
		<-start
		request := httptest.NewRequest(http.MethodPatch, "http://controller.example/configs", strings.NewReader(`{"allow-lan":true,"ipv6":true,"mode":"global"}`))
		patchConfigs(&modeResponse, request)
	}()

	getDone := make(chan struct{})
	var getErr atomic.Value
	go func() {
		defer close(getDone)
		<-start
		for i := 0; i < 20; i++ {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, "http://controller.example/configs", nil)
			getConfigs(recorder, request)
			if recorder.Code != http.StatusOK {
				getErr.Store(errors.New("GET /configs failed: " + recorder.Body.String()))
				return
			}
		}
	}()

	close(start)
	wait.Wait()
	<-getDone
	if stored := getErr.Load(); stored != nil {
		t.Fatal(stored)
	}
	require.Equal(t, http.StatusNoContent, portResponse.Code, portResponse.Body.String())
	require.Equal(t, http.StatusNoContent, modeResponse.Code, modeResponse.Body.String())
	require.Equal(t, port, executor.GetGeneral().Port, "the mode-only PATCH must not rebind the port set by the port PATCH")
}

func TestGetGeneralConcurrentWithListenerRecreate(t *testing.T) {
	previous := savePatchConfigState()
	t.Cleanup(func() { restorePatchConfigState(previous) })
	listener.LastTunConf = LC.Tun{}
	listener.SetAllowLan(false)
	listener.SetBindAddress("*")

	port := reserveLoopbackPort(t)
	stop := make(chan struct{})
	errCh := make(chan string, 1)
	var wait sync.WaitGroup
	wait.Add(2)
	go func() {
		defer wait.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			general := executor.GetGeneral()
			if general.Port != 0 && general.Port != port {
				select {
				case errCh <- "unexpected port":
				default:
				}
				return
			}
		}
	}()
	go func() {
		defer wait.Done()
		defer close(stop)
		for i := 0; i < 10; i++ {
			listener.ReCreateHTTP(port, tunnel.Tunnel)
			listener.ReCreateTuic(LC.TuicServer{Enable: false, Listen: "127.0.0.1:8443"}, tunnel.Tunnel)
			request := httptest.NewRequest(http.MethodPatch, "http://controller.example/configs", strings.NewReader(`{"mode":"global"}`))
			response := httptest.NewRecorder()
			patchConfigs(response, request)
			if response.Code != http.StatusNoContent {
				select {
				case errCh <- "PATCH /configs failed: " + response.Body.String():
				default:
				}
				return
			}
		}
	}()
	wait.Wait()
	select {
	case message := <-errCh:
		t.Fatal(message)
	default:
	}
}

func TestConcurrentUpdateConfigsFailingParseKeepsAppliedGeneral(t *testing.T) {
	previous := savePatchConfigState()
	t.Cleanup(func() { restorePatchConfigState(previous) })
	previousHostMapper := resolver.DefaultHostMapper
	previousService := resolver.DefaultService
	previousProxyResolver := resolver.ProxyServerHostResolver
	previousDirectResolver := resolver.DirectHostResolver
	t.Cleanup(func() {
		resolver.DefaultHostMapper = previousHostMapper
		resolver.DefaultService = previousService
		resolver.ProxyServerHostResolver = previousProxyResolver
		resolver.DirectHostResolver = previousDirectResolver
	})
	listener.LastTunConf = LC.Tun{}
	listener.SetAllowLan(false)
	listener.SetBindAddress("*")

	validPayload := "mode: direct\nipv6: true\nlog-level: warning\nprofile:\n  store-selected: false\ndns:\n  enable: false\n"
	invalidPayload := "mode: global\nipv6: false\nlog-level: warning\nrules:\n  - \"not-a-valid-rule\"\n"

	// Order the invalid request first so that, without serializing parse and
	// apply, its rollback would restore the pre-request general settings after
	// the valid request committed.
	start := make(chan struct{})
	var wait sync.WaitGroup
	var invalidResponse, validResponse httptest.ResponseRecorder
	wait.Add(2)
	go func() {
		defer wait.Done()
		<-start
		body, _ := jsonStringBody(validPayload)
		request := httptest.NewRequest(http.MethodPut, "http://controller.example/configs", strings.NewReader(body))
		updateConfigs(&validResponse, request)
	}()
	go func() {
		defer wait.Done()
		<-start
		body, _ := jsonStringBody(invalidPayload)
		request := httptest.NewRequest(http.MethodPut, "http://controller.example/configs", strings.NewReader(body))
		updateConfigs(&invalidResponse, request)
	}()

	close(start)
	wait.Wait()

	require.Equal(t, http.StatusBadRequest, invalidResponse.Code, invalidResponse.Body.String())
	require.Equal(t, http.StatusNoContent, validResponse.Code, validResponse.Body.String())
	general := executor.GetGeneral()
	require.Equal(t, tunnel.Direct, general.Mode, "a failed concurrent parse must not roll back the applied config")
	require.True(t, general.IPv6, "a failed concurrent parse must not roll back the applied config")
}

func jsonStringBody(payload string) (string, error) {
	encoded, err := json.Marshal(map[string]string{"payload": payload})
	return string(encoded), err
}
