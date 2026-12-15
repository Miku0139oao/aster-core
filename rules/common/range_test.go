package common

import (
	"testing"

	C "github.com/Miku0139oao/aster-core/constant"
)

func TestPortRejectsOutOfRangeValues(t *testing.T) {
	for _, payload := range []string{"65536", "65536-65535", "1-65536"} {
		if _, err := NewPort(payload, "DIRECT", C.DstPort); err == nil {
			t.Errorf("NewPort(%q) = nil error, want error", payload)
		}
	}
	for _, payload := range []string{"65535", "0-65535", "443"} {
		if _, err := NewPort(payload, "DIRECT", C.DstPort); err != nil {
			t.Errorf("NewPort(%q) = %v, want nil", payload, err)
		}
	}
}

func TestDSCPRejectsOutOfRangeValues(t *testing.T) {
	for _, payload := range []string{"256", "300"} {
		if _, err := NewDSCP(payload, "DIRECT"); err == nil {
			t.Errorf("NewDSCP(%q) = nil error, want error", payload)
		}
	}
	for _, payload := range []string{"0", "63", "0-63"} {
		if _, err := NewDSCP(payload, "DIRECT"); err != nil {
			t.Errorf("NewDSCP(%q) = %v, want nil", payload, err)
		}
	}
}
