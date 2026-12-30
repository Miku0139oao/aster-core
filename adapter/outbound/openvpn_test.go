package outbound

import (
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/common/structure"
)

func TestNewOpenVPNRejectsPortOutsideUint16Range(t *testing.T) {
	for _, port := range []int{-1, 65536} {
		_, err := NewOpenVPN(OpenVPNOption{Server: "vpn.example.com", Port: port})
		if err == nil {
			t.Fatalf("port %d was accepted, want validation error", port)
		}
		if got, want := err.Error(), "openvpn port must be between 1 and 65535"; got != want {
			t.Fatalf("port %d error = %q, want %q", port, got, want)
		}
	}
}

// openVPNTestOption is a minimal valid proxy entry with extra on top.
func openVPNTestOption(t *testing.T, extra map[string]any) OpenVPNOption {
	t.Helper()
	mapping := map[string]any{
		"name":     "vpn",
		"server":   "vpn.example.com",
		"port":     1194,
		"ca":       "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n",
		"username": "user",
		"password": "password",
	}
	for key, value := range extra {
		mapping[key] = value
	}
	var option OpenVPNOption
	decoder := structure.NewDecoder(structure.Option{TagName: "proxy", WeaklyTypedInput: true, KeyReplacer: structure.DefaultKeyReplacer})
	if err := decoder.Decode(mapping, &option); err != nil {
		t.Fatal(err)
	}
	return option
}

func TestOpenVPNTransitionWindow(t *testing.T) {
	tests := []struct {
		name       string
		extra      map[string]any
		wantWindow time.Duration
		wantSet    bool
	}{
		{name: "absent"},
		{name: "zero", extra: map[string]any{"tran-window": 0}, wantSet: true},
		{name: "seconds", extra: map[string]any{"tran-window": 90}, wantWindow: 90 * time.Second, wantSet: true},
		{name: "text", extra: map[string]any{"tran-window": "600"}, wantWindow: 10 * time.Minute, wantSet: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			outbound, err := NewOpenVPN(openVPNTestOption(t, test.extra))
			if err != nil {
				t.Fatal(err)
			}
			defer outbound.Close()
			if got, set := outbound.config.TransitionWindow, outbound.config.TransitionWindowSet; got != test.wantWindow || set != test.wantSet {
				t.Fatalf("transition window = %s, set=%t; want %s, set=%t", got, set, test.wantWindow, test.wantSet)
			}
		})
	}
}

func TestOpenVPNRejectsInvalidTransitionWindow(t *testing.T) {
	tests := []struct {
		name  string
		value int
		want  string
	}{
		{"negative", -1, "openvpn tran-window must be non-negative"},
	}
	if strconv.IntSize == 64 {
		// A 32-bit int cannot hold a number of seconds that overflows.
		tests = append(tests, struct {
			name  string
			value int
			want  string
		}{"overflow", math.MaxInt, "openvpn tran-window is too large"})
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := NewOpenVPN(openVPNTestOption(t, map[string]any{"tran-window": test.value}))
			if err == nil {
				t.Fatalf("tran-window %d was accepted", test.value)
			}
			if err.Error() != test.want {
				t.Fatalf("tran-window %d error = %q, want %q", test.value, err, test.want)
			}
		})
	}
}
