package inbound

import (
	"sync"
	"testing"

	"github.com/Miku0139oao/aster-core/component/ca"
	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/stretchr/testify/require"
)

func TestFailedInterfaceBackedListenersRemainClosable(t *testing.T) {
	vmess, err := NewVmess(&VmessOption{
		BaseOption:  BaseOption{NameStr: "vmess", Listen: "127.0.0.1", Port: "0"},
		Users:       []VmessUser{{UUID: "00000000-0000-0000-0000-000000000001"}},
		Certificate: "invalid certificate",
		PrivateKey:  "invalid private key",
	})
	require.NoError(t, err)
	require.Error(t, vmess.Listen(nil))
	require.Nil(t, vmess.l)
	require.NoError(t, vmess.Close())

	shadowsocks, err := NewShadowSocks(&ShadowSocksOption{
		BaseOption: BaseOption{NameStr: "shadowsocks", Listen: "127.0.0.1", Port: "0"},
		Password:   "password",
		Cipher:     "invalid",
	})
	require.NoError(t, err)
	require.Error(t, shadowsocks.Listen(nil))
	require.Nil(t, shadowsocks.l)
	require.NoError(t, shadowsocks.Close())
}

func TestTunAddressIsEmptyWhenStopped(t *testing.T) {
	tun, err := NewTun(&TunOption{BaseOption: BaseOption{NameStr: "tun", Listen: "127.0.0.1", Port: "0"}})
	require.NoError(t, err)
	require.Empty(t, tun.Address())
	require.NoError(t, tun.Close())
	require.Empty(t, tun.Address())
}

func TestNewTunKernelDirectMaxEntriesContract(t *testing.T) {
	tun, err := NewTun(&TunOption{BaseOption: BaseOption{NameStr: "tun", Listen: "127.0.0.1", Port: "0"}})
	require.NoError(t, err)
	require.Equal(t, uint32(4096), tun.tun.KernelDirectMaxEntries)
	config, ok := tun.Config().(*TunOption)
	require.True(t, ok)
	require.Equal(t, uint32(4096), config.KernelDirectMaxEntries)

	_, err = NewTun(&TunOption{
		BaseOption:             BaseOption{NameStr: "tun", Listen: "127.0.0.1", Port: "0"},
		KernelDirectMaxEntries: 65537,
	})
	require.Error(t, err)
}

func TestInboundHandleCloseAfterListenIsIdempotent(t *testing.T) {
	httpIn, err := NewHTTP(&HTTPOption{BaseOption: BaseOption{NameStr: "http", Listen: "127.0.0.1", Port: "0"}})
	require.NoError(t, err)
	require.NoError(t, httpIn.Listen(nil))
	require.NotEmpty(t, httpIn.Address())
	require.NoError(t, httpIn.Close())
	require.Nil(t, httpIn.l)
	require.Empty(t, httpIn.Address())
	require.NoError(t, httpIn.Close())

	socksIn, err := NewSocks(&SocksOption{BaseOption: BaseOption{NameStr: "socks", Listen: "127.0.0.1", Port: "0"}})
	require.NoError(t, err)
	require.NoError(t, socksIn.Listen(nil))
	require.NotEmpty(t, socksIn.Address())
	require.NoError(t, socksIn.Close())
	require.Empty(t, socksIn.Address())
	require.NoError(t, socksIn.Close())
}

func TestInboundAddressAndCloseDoNotRace(t *testing.T) {
	httpIn, err := NewHTTP(&HTTPOption{BaseOption: BaseOption{NameStr: "http", Listen: "127.0.0.1", Port: "0"}})
	require.NoError(t, err)
	require.NoError(t, httpIn.Listen(nil))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = httpIn.Address()
	}()
	require.NoError(t, httpIn.Close())
	<-done
}

func TestInboundListenersAddressAndCloseDoNotRace(t *testing.T) {
	base := func() BaseOption {
		return BaseOption{NameStr: "race", Listen: "127.0.0.1", Port: "0"}
	}
	tlsCertificate, tlsPrivateKey, _, err := ca.NewRandomTLSKeyPair(ca.KeyPairTypeP256)
	require.NoError(t, err)
	const testUUID = "00000000-0000-0000-0000-000000000001"
	cases := []struct {
		name string
		new  func() (C.InboundListener, error)
	}{
		{
			name: "shadowsocks",
			new: func() (C.InboundListener, error) {
				return NewShadowSocks(&ShadowSocksOption{BaseOption: base(), Password: "password", Cipher: "aes-128-gcm"})
			},
		},
		{
			name: "snell",
			new: func() (C.InboundListener, error) {
				return NewSnell(&SnellOption{BaseOption: base(), Psk: testUUID})
			},
		},
		{
			name: "trojan",
			new: func() (C.InboundListener, error) {
				return NewTrojan(&TrojanOption{
					BaseOption:    base(),
					Users:         []TrojanUser{{Username: "u", Password: "p"}},
					AllowInsecure: true,
				})
			},
		},
		{
			name: "vmess",
			new: func() (C.InboundListener, error) {
				return NewVmess(&VmessOption{BaseOption: base(), Users: []VmessUser{{UUID: testUUID}}})
			},
		},
		{
			name: "hysteria2",
			new: func() (C.InboundListener, error) {
				return NewHysteria2(&Hysteria2Option{BaseOption: base(), Certificate: tlsCertificate, PrivateKey: tlsPrivateKey})
			},
		},
		{
			name: "hysteria2-realm",
			new: func() (C.InboundListener, error) {
				option := DefaultHysteria2RealmServerOption()
				option.BaseOption = base()
				option.Token = "token"
				option.Certificate = tlsCertificate
				option.PrivateKey = tlsPrivateKey
				return NewHysteria2RealmServer(option)
			},
		},
		{
			name: "tuic",
			new: func() (C.InboundListener, error) {
				return NewTuic(&TuicOption{BaseOption: base(), Certificate: tlsCertificate, PrivateKey: tlsPrivateKey})
			},
		},
		{
			name: "shadowquic",
			new: func() (C.InboundListener, error) {
				return NewShadowQuic(&ShadowQuicOption{
					BaseOption:  base(),
					JLSUpstream: ShadowQuicJLSUpstream{Addr: "127.0.0.1:443"},
				})
			},
		},
		{
			name: "trusttunnel",
			new: func() (C.InboundListener, error) {
				return NewTrustTunnel(&TrustTunnelOption{BaseOption: base(), Certificate: tlsCertificate, PrivateKey: tlsPrivateKey})
			},
		},
		{
			name: "tunnel",
			new: func() (C.InboundListener, error) {
				return NewTunnel(&TunnelOption{BaseOption: base(), Network: []string{"tcp"}, Target: "127.0.0.1:9"})
			},
		},
		{
			name: "sudoku",
			new: func() (C.InboundListener, error) {
				return NewSudoku(&SudokuOption{BaseOption: base(), Key: "key"})
			},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			in, err := tt.new()
			require.NoError(t, err)
			require.NoError(t, in.Listen(nil))

			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := 0; i < 4; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					for j := 0; j < 16; j++ {
						_ = in.Address()
					}
				}()
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_ = in.Close()
			}()
			close(start)
			wg.Wait()
			require.NoError(t, in.Close())
		})
	}
}
