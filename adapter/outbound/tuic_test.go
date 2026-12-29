package outbound

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/ca"
	"github.com/Miku0139oao/aster-core/component/ech"
	"github.com/Miku0139oao/aster-core/component/resolver"
	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/metacubex/quic-go"
	"github.com/metacubex/tls"
)

const tuicTestTimeout = 5 * time.Second

// tuicECHResolver answers ECH lookups and records the names they ask for.
type tuicECHResolver struct {
	resolver.Resolver
	configList []byte
	err        error

	mu    sync.Mutex
	names []string
}

func (r *tuicECHResolver) Invalid() bool { return true }

func (r *tuicECHResolver) ResolveECH(_ context.Context, host string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.names = append(r.names, host)
	return r.configList, r.err
}

func (r *tuicECHResolver) lookups() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.names)
}

func installTuicECHResolver(t *testing.T, configList []byte, err error) *tuicECHResolver {
	t.Helper()
	original := resolver.ProxyServerHostResolver
	r := &tuicECHResolver{configList: configList, err: err}
	resolver.ProxyServerHostResolver = r
	t.Cleanup(func() { resolver.ProxyServerHostResolver = original })
	return r
}

// tuicTestDialer opens loopback UDP sockets, or fails with err when it is set.
type tuicTestDialer struct {
	err     error
	sockets atomic.Int32
}

func (d *tuicTestDialer) DialContext(context.Context, string, string) (net.Conn, error) {
	return nil, C.ErrNotSupport
}

func (d *tuicTestDialer) ListenPacket(context.Context, string, string, netip.AddrPort) (net.PacketConn, error) {
	d.sockets.Add(1)
	if d.err != nil {
		return nil, d.err
	}
	return net.ListenPacket("udp4", "127.0.0.1:0")
}

func newTuicForTest(t *testing.T, option TuicOption) *Tuic {
	t.Helper()
	option.Name = "tuic"
	option.Server = "tuic.example"
	option.Ip = "127.0.0.1"
	if option.Port == 0 {
		option.Port = 443
	}
	option.UUID = "b831381d-6324-4d53-ad4f-8cda48b3081c"
	option.Password = "password"
	option.SkipCertVerify = true
	proxy, err := NewTuic(option)
	if err != nil {
		t.Fatalf("NewTuic: %v", err)
	}
	t.Cleanup(func() { _ = proxy.Close() })
	return proxy
}

// checkTuicTLSConfig fails when a dial changed the TLS config that all dials share.
func checkTuicTLSConfig(t *testing.T, proxy *Tuic, serverName string) {
	t.Helper()
	if proxy.tlsConfig.EncryptedClientHelloConfigList != nil {
		t.Error("the shared TLS config got an ECH config list")
	}
	if proxy.tlsConfig.ServerName != serverName {
		t.Errorf("server name of the shared TLS config = %q, want %q", proxy.tlsConfig.ServerName, serverName)
	}
}

func TestTuicAppliesECH(t *testing.T) {
	// dialFails runs one dial that has no socket to use, only the steps before it matter.
	dialFails := func(t *testing.T, proxy *Tuic) error {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), tuicTestTimeout)
		defer cancel()
		conn, err := proxy.dial(ctx)
		if err == nil {
			_ = conn.CloseWithError(0, "")
			t.Error("dial succeeded, want an error")
		}
		return err
	}

	t.Run("every dial looks up the config", func(t *testing.T) {
		echResolver := installTuicECHResolver(t, []byte("config list"), nil)
		dialer := &tuicTestDialer{err: C.ErrNotSupport}
		proxy := newTuicForTest(t, TuicOption{
			BasicOption: BasicOption{DialerForAPI: dialer},
			ECHOpts:     ECHOptions{Enable: true},
		})

		const dials = 8
		var wg sync.WaitGroup
		for range dials {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = dialFails(t, proxy)
			}()
		}
		wg.Wait()

		if got, want := echResolver.lookups(), slices.Repeat([]string{"tuic.example"}, dials); !slices.Equal(got, want) {
			t.Errorf("lookups = %q, want %q", got, want)
		}
		if got := dialer.sockets.Load(); got != dials {
			t.Errorf("%d dials went on after the lookup, want %d", got, dials)
		}
		checkTuicTLSConfig(t, proxy, "tuic.example")
	})

	t.Run("no lookup without ech-opts", func(t *testing.T) {
		echResolver := installTuicECHResolver(t, []byte("config list"), nil)
		dialer := &tuicTestDialer{err: C.ErrNotSupport}
		proxy := newTuicForTest(t, TuicOption{BasicOption: BasicOption{DialerForAPI: dialer}})
		_ = dialFails(t, proxy)
		if got := echResolver.lookups(); len(got) != 0 {
			t.Errorf("lookups = %q, want none", got)
		}
		if got := dialer.sockets.Load(); got != 1 {
			t.Errorf("%d dials reached the dialer, want 1", got)
		}
	})

	t.Run("lookup failure", func(t *testing.T) {
		errLookup := errors.New("no HTTPS record")
		installTuicECHResolver(t, nil, errLookup)
		dialer := &tuicTestDialer{err: C.ErrNotSupport}
		proxy := newTuicForTest(t, TuicOption{
			BasicOption: BasicOption{DialerForAPI: dialer},
			ECHOpts:     ECHOptions{Enable: true},
		})
		if err := dialFails(t, proxy); !errors.Is(err, errLookup) {
			t.Errorf("err = %v, want %v", err, errLookup)
		}
		if got := dialer.sockets.Load(); got != 0 {
			t.Errorf("%d dials went on without ECH, want none", got)
		}
		checkTuicTLSConfig(t, proxy, "tuic.example")
	})

	t.Run("query name", func(t *testing.T) {
		testCases := []struct {
			name           string
			sni            string
			disableSni     bool
			queryName      string
			wantLookup     string
			wantServerName string
		}{
			{name: "server", wantLookup: "tuic.example", wantServerName: "tuic.example"},
			{name: "sni", sni: "sni.example", wantLookup: "sni.example", wantServerName: "sni.example"},
			{name: "disable-sni", disableSni: true, wantLookup: "tuic.example"},
			{name: "disable-sni with sni", sni: "sni.example", disableSni: true, wantLookup: "sni.example"},
			{name: "query-server-name", sni: "sni.example", disableSni: true, queryName: "query.example", wantLookup: "query.example"},
		}
		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				echResolver := installTuicECHResolver(t, []byte("config list"), nil)
				proxy := newTuicForTest(t, TuicOption{
					BasicOption: BasicOption{DialerForAPI: &tuicTestDialer{err: C.ErrNotSupport}},
					SNI:         tc.sni,
					DisableSni:  tc.disableSni,
					ECHOpts:     ECHOptions{Enable: true, QueryServerName: tc.queryName},
				})
				_ = dialFails(t, proxy)
				if got := echResolver.lookups(); !slices.Equal(got, []string{tc.wantLookup}) {
					t.Errorf("lookups = %q, want %q", got, tc.wantLookup)
				}
				checkTuicTLSConfig(t, proxy, tc.wantServerName)
			})
		}
	})

	t.Run("config is not base64", func(t *testing.T) {
		proxy, err := NewTuic(TuicOption{
			Name:    "tuic",
			Server:  "tuic.example",
			Port:    443,
			ECHOpts: ECHOptions{Enable: true, Config: "not base64!"},
		})
		if err == nil {
			_ = proxy.Close()
			t.Fatal("NewTuic accepted the config")
		}
		if !strings.Contains(err.Error(), "base64") {
			t.Errorf("err = %v, want it to mention base64", err)
		}
	})

	t.Run("config is not an ECH config list", func(t *testing.T) {
		proxy := newTuicForTest(t, TuicOption{
			BasicOption: BasicOption{DialerForAPI: &tuicTestDialer{}},
			ECHOpts:     ECHOptions{Enable: true, Config: "bm90IGFuIEVDSCBjb25maWcgbGlzdA=="},
		})
		if err := dialFails(t, proxy); errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("err = %v, want the config to be rejected before the handshake", err)
		}
	})

	configList, echKey, err := ech.GenECHConfig("public.example")
	if err != nil {
		t.Fatalf("GenECHConfig: %v", err)
	}
	for _, tc := range []struct {
		name           string
		disableSni     bool
		wantServerName string
	}{
		{name: "handshake", wantServerName: "tuic.example"},
		{name: "handshake with disable-sni", disableSni: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener := listenTuicTestECH(t, echKey)
			proxy := newTuicForTest(t, TuicOption{
				BasicOption: BasicOption{DialerForAPI: &tuicTestDialer{}},
				Port:        listener.Addr().(*net.UDPAddr).Port,
				DisableSni:  tc.disableSni,
				ECHOpts:     ECHOptions{Enable: true, Config: configList},
			})

			ctx, cancel := context.WithTimeout(context.Background(), tuicTestTimeout)
			defer cancel()
			client, err := proxy.dial(ctx)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer client.CloseWithError(0, "")
			if !client.ConnectionState().TLS.ECHAccepted {
				t.Error("the server did not accept ECH")
			}

			server, err := listener.Accept(ctx)
			if err != nil {
				t.Fatalf("Accept: %v", err)
			}
			defer server.CloseWithError(0, "")
			state := server.ConnectionState().TLS
			if !state.ECHAccepted || state.ServerName != tc.wantServerName {
				t.Errorf("server saw ECH %v and SNI %q, want true and %q", state.ECHAccepted, state.ServerName, tc.wantServerName)
			}
			checkTuicTLSConfig(t, proxy, tc.wantServerName)
		})
	}
}

// listenTuicTestECH starts a QUIC server that decrypts ClientHellos with echKey.
func listenTuicTestECH(t *testing.T, echKey string) *quic.Listener {
	t.Helper()
	certificate, privateKey, _, err := ca.NewRandomTLSKeyPair(ca.KeyPairTypeP256)
	if err != nil {
		t.Fatalf("NewRandomTLSKeyPair: %v", err)
	}
	keyPair, err := tls.X509KeyPair([]byte(certificate), []byte(privateKey))
	if err != nil {
		t.Fatalf("X509KeyPair: %v", err)
	}
	tlsConfig := &tls.Config{
		Certificates: []tls.Certificate{keyPair},
		NextProtos:   []string{"h3"},
		MinVersion:   tls.VersionTLS13,
	}
	if err = ech.LoadECHKey(echKey, tlsConfig); err != nil {
		t.Fatalf("LoadECHKey: %v", err)
	}
	listener, err := quic.ListenAddr("127.0.0.1:0", tlsConfig, &quic.Config{EnableDatagrams: true})
	if err != nil {
		t.Fatalf("ListenAddr: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

// tuicFailDialer fails every dial so the test can observe which stage the
// TUIC dial reaches.
type tuicFailDialer struct{}

func (tuicFailDialer) DialContext(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("unexpected TCP dial")
}

func (tuicFailDialer) ListenPacket(context.Context, string, string, netip.AddrPort) (net.PacketConn, error) {
	return nil, errors.New("unexpected UDP dial")
}

func newTestTuic(t *testing.T) *Tuic {
	t.Helper()
	tu, err := NewTuic(TuicOption{
		BasicOption: BasicOption{DialerForAPI: tuicFailDialer{}},
		Name:        "test",
		Server:      "127.0.0.1",
		Port:        443,
		UUID:        "b831381d-6324-4d53-ad4f-8cda48b3081c",
		Password:    "password",
	})
	if err != nil {
		t.Fatalf("NewTuic: %v", err)
	}
	t.Cleanup(func() { _ = tu.Close() })
	return tu
}

// TestTuicDialAppliesECHConfig covers the dial path: ech-opts was parsed and
// stored but never handed to the TLS config passed to the QUIC dial.
func TestTuicDialAppliesECHConfig(t *testing.T) {
	tu := newTestTuic(t)

	called := false
	tu.echConfig = &ech.Config{GetEncryptedClientHelloConfigList: func(context.Context, string) ([]byte, error) {
		called = true
		return nil, errors.New("no ech config")
	}}

	_, err := tu.dial(context.Background())
	if err == nil {
		t.Fatal("dial succeeded, want the ECH config error")
	}
	if !called {
		t.Fatalf("dial error = %v; echConfig.ClientHandle was never invoked", err)
	}
	if !strings.Contains(err.Error(), "resolve ECH config error") {
		t.Fatalf("dial error = %v, want it to contain resolve ECH config error", err)
	}
}

// TestTuicDialDoesNotMutateSharedTLSConfig verifies the ECH config list is set
// on a per-dial clone, since the pool dials concurrently with the shared config.
func TestTuicDialDoesNotMutateSharedTLSConfig(t *testing.T) {
	tu := newTestTuic(t)

	tu.echConfig = &ech.Config{GetEncryptedClientHelloConfigList: func(context.Context, string) ([]byte, error) {
		return []byte{1, 2, 3}, nil
	}}

	_, err := tu.dial(context.Background())
	if err == nil || !strings.Contains(err.Error(), "unexpected UDP dial") {
		t.Fatalf("dial error = %v, want the underlying dial error", err)
	}
	if tu.tlsConfig.EncryptedClientHelloConfigList != nil {
		t.Fatal("dial mutated the shared TLS config")
	}
}
