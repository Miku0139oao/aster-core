package dns

import (
	"sync"
	"testing"
)

func TestDHCPClientAddressAndReset(t *testing.T) {
	d := newDHCPClient("iface0")
	c1 := &countingResetClient{stubDNSClient: stubDNSClient{addr: "192.0.2.1:53"}}
	c2 := &countingResetClient{stubDNSClient: stubDNSClient{addr: "192.0.2.2:53"}}
	d.clients = []dnsClient{c1, c2}

	if addr := d.Address(); addr != "192.0.2.1:53,192.0.2.2:53" {
		t.Fatalf("Address = %q", addr)
	}
	d.ResetConnection()
	if c1.resets.Load() != 1 || c2.resets.Load() != 1 {
		t.Fatalf("resets = %d, %d; want 1, 1", c1.resets.Load(), c2.resets.Load())
	}
}

// TestDHCPClientConcurrentAddressAndReset exercises Address and ResetConnection
// while another goroutine publishes a new client slice under d.lock. Run with
// -race: the readers must take the same lock (or use an atomic snapshot)
// instead of racing on the d.clients slice header.
func TestDHCPClientConcurrentAddressAndReset(t *testing.T) {
	d := newDHCPClient("iface0")
	c1 := &countingResetClient{stubDNSClient: stubDNSClient{addr: "192.0.2.1:53"}}
	c2 := &countingResetClient{stubDNSClient: stubDNSClient{addr: "192.0.2.2:53"}}
	d.clients = []dnsClient{c1, c2}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			d.lock.Lock()
			if i%2 == 0 {
				d.clients = []dnsClient{c1}
			} else {
				d.clients = []dnsClient{c1, c2}
			}
			d.lock.Unlock()
		}
	}()

	for i := 0; i < 200; i++ {
		if addr := d.Address(); addr == "" {
			t.Fatal("Address returned an empty string")
		}
		d.ResetConnection()
	}
	close(stop)
	wg.Wait()

	if c1.resets.Load() == 0 {
		t.Fatal("ResetConnection did not reset the published inner clients")
	}
}
