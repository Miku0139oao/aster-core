package dns

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
)

// dhcpTestClient counts its resets and runs onReset, when set, during each of them.
type dhcpTestClient struct {
	stubDNSClient
	resets  atomic.Int32
	onReset func()
}

func (c *dhcpTestClient) ResetConnection() {
	c.resets.Add(1)
	if c.onReset != nil {
		c.onReset()
	}
}

func newDHCPTestClient(addr string) *dhcpTestClient {
	return &dhcpTestClient{stubDNSClient: stubDNSClient{addr: addr}}
}

// The unsynchronized access this guards against is only reported by go test -race.
// The updating goroutine shares nothing with the others but the start signal and the
// client under test, so the report does not depend on how they are scheduled.
func TestDHCPClientConcurrentUpdate(t *testing.T) {
	const (
		workers = 4
		rounds  = 500
	)

	answers := [2][2]*dhcpTestClient{
		{newDHCPTestClient("192.0.2.1:53"), newDHCPTestClient("192.0.2.2:53")},
		{newDHCPTestClient("198.51.100.1:53"), newDHCPTestClient("198.51.100.2:53")},
	}
	const (
		firstAddress  = "192.0.2.1:53,192.0.2.2:53"
		secondAddress = "198.51.100.1:53,198.51.100.2:53"
	)

	d := &dhcpClient{clients: []dnsClient{answers[0][0], answers[0][1]}}

	start := make(chan struct{})
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for i := 1; i <= rounds; i++ {
			answer := answers[i%len(answers)]
			clients := []dnsClient{answer[0], answer[1]}
			d.lock.Lock()
			d.clients = clients
			d.lock.Unlock()
		}
	}()

	for range workers {
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			for range rounds {
				if addr := d.Address(); addr != firstAddress && addr != secondAddress {
					t.Errorf("Address() = %q, want the servers of one DHCP answer", addr)
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			for range rounds {
				d.ResetConnection()
			}
		}()
	}

	close(start)
	wg.Wait()

	var total int32
	for i, answer := range answers {
		first, second := answer[0].resets.Load(), answer[1].resets.Load()
		if first != second {
			t.Errorf("answer %d: servers were reset %d and %d times, want the same count", i, first, second)
		}
		total += first
	}
	if want := int32(workers * rounds); total != want {
		t.Errorf("%d answers were reset, want one for each of the %d calls", total, want)
	}
}

func TestDHCPClientResetDoesNotHoldLock(t *testing.T) {
	d := &dhcpClient{}
	clients := make([]*dhcpTestClient, 3)
	for i := range clients {
		client := newDHCPTestClient(fmt.Sprintf("192.0.2.%d:53", i+1))
		client.onReset = func() {
			if !d.lock.TryLock() {
				t.Errorf("the lock was held while %s was reset", client.Address())
				return
			}
			d.lock.Unlock()
		}
		clients[i] = client
		d.clients = append(d.clients, client)
	}

	d.ResetConnection()

	for _, client := range clients {
		if got := client.resets.Load(); got != 1 {
			t.Errorf("%s was reset %d times, want 1", client.Address(), got)
		}
	}
	if !d.lock.TryLock() {
		t.Fatal("the lock is still held after the reset")
	}
	d.lock.Unlock()
}
