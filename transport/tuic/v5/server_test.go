package v5

import (
	"testing"

	"github.com/gofrs/uuid/v5"
)

func TestServerHandlerUdpAssociationCap(t *testing.T) {
	s := NewServerHandler(&ServerOption{}, nil, uuid.Nil).(*serverHandler)
	first := s.udpInput(1)
	if first == nil {
		t.Fatal("expected first association to be accepted")
	}
	if again := s.udpInput(1); again != first {
		t.Fatal("existing association must be reused")
	}
	for i := 2; i <= maxUdpAssociations; i++ {
		if s.udpInput(uint16(i)) == nil {
			t.Fatalf("association %d rejected before reaching the cap", i)
		}
	}
	if extra := s.udpInput(uint16(maxUdpAssociations + 1)); extra != nil {
		t.Fatal("association above the per-connection cap must be rejected")
	}
	if first.writeClosed.Load() {
		t.Fatal("fresh association marked write closed")
	}
	s.dissociate(1)
	if !first.writeClosed.Load() {
		t.Fatal("dissociate must mark the association write closed")
	}
	if next := s.udpInput(uint16(maxUdpAssociations + 1)); next == nil {
		t.Fatal("dissociate must free an association slot")
	}
}
