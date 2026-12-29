package sing_tun

import (
	"testing"

	LC "github.com/Miku0139oao/aster-core/listener/config"

	"github.com/stretchr/testify/require"
)

func TestKernelDirectBackendError(t *testing.T) {
	probeTrue := func() bool { return true }
	probeFalse := func() bool { return false }

	cases := []struct {
		name       string
		goos       string
		options    LC.Tun
		probe      func() bool
		wantErr    bool
		probeCalls int
	}{
		{
			name:       "linux kernel-direct without nftables",
			goos:       "linux",
			options:    LC.Tun{KernelDirect: true},
			probe:      probeFalse,
			wantErr:    true,
			probeCalls: 1,
		},
		{
			name:       "linux kernel-direct with nftables",
			goos:       "linux",
			options:    LC.Tun{KernelDirect: true},
			probe:      probeTrue,
			wantErr:    false,
			probeCalls: 1,
		},
		{
			name:       "android kernel-direct with nftables probe",
			goos:       "android",
			options:    LC.Tun{KernelDirect: true},
			probe:      probeTrue,
			wantErr:    true,
			probeCalls: 0,
		},
		{
			name:       "android kernel-direct with eBPF",
			goos:       "android",
			options:    LC.Tun{KernelDirect: true, KernelDirectEBPF: true},
			probe:      probeFalse,
			wantErr:    false,
			probeCalls: 0,
		},
		{
			name:       "linux kernel-direct with eBPF ignores missing nftables",
			goos:       "linux",
			options:    LC.Tun{KernelDirect: true, KernelDirectEBPF: true},
			probe:      probeFalse,
			wantErr:    false,
			probeCalls: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			probe := func() bool {
				calls++
				return tc.probe()
			}
			err := kernelDirectBackendError(tc.goos, tc.options, probe)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.probeCalls, calls, "nftables probe calls")
		})
	}

	require.Error(t, kernelDirectBackendError("linux", LC.Tun{KernelDirect: true}, nil))
	require.NoError(t, kernelDirectBackendError("linux", LC.Tun{}, probeFalse))
}

func TestKernelDirectEBPFFallbackError(t *testing.T) {
	probeTrue := func() bool { return true }
	probeFalse := func() bool { return false }

	cases := []struct {
		name       string
		goos       string
		options    LC.Tun
		probe      func() bool
		wantErr    bool
		probeCalls int
	}{
		{
			name:       "linux eBPF fallback without nftables",
			goos:       "linux",
			options:    LC.Tun{KernelDirect: true, KernelDirectEBPF: true},
			probe:      probeFalse,
			wantErr:    true,
			probeCalls: 1,
		},
		{
			name:       "linux eBPF fallback with nftables",
			goos:       "linux",
			options:    LC.Tun{KernelDirect: true, KernelDirectEBPF: true},
			probe:      probeTrue,
			wantErr:    false,
			probeCalls: 1,
		},
		{
			name:       "android eBPF fallback",
			goos:       "android",
			options:    LC.Tun{KernelDirect: true, KernelDirectEBPF: true},
			probe:      probeTrue,
			wantErr:    true,
			probeCalls: 0,
		},
		{
			name:       "eBPF disabled skips fallback check",
			goos:       "linux",
			options:    LC.Tun{KernelDirect: true},
			probe:      probeFalse,
			wantErr:    false,
			probeCalls: 0,
		},
		{
			name:       "kernel-direct disabled skips fallback check",
			goos:       "android",
			options:    LC.Tun{KernelDirectEBPF: true},
			probe:      probeFalse,
			wantErr:    false,
			probeCalls: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			probe := func() bool {
				calls++
				return tc.probe()
			}
			err := kernelDirectEBPFFallbackError(tc.goos, tc.options, probe)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.probeCalls, calls, "nftables probe calls")
		})
	}
}
