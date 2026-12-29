//go:build windows

package power

import "testing"

func TestNewEventListenerSuccess(t *testing.T) {
	unreg, err := NewEventListener(func(Type) {})
	if err != nil {
		t.Fatalf("NewEventListener() error = %v", err)
	}
	if unreg == nil {
		t.Fatal("NewEventListener() returned nil unregister func")
	}
	unreg()
}
