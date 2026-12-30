package packet

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"net"
	"os"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/Miku0139oao/aster-core/common/pool"
)

// withBufferStub answers every read with the read function, which gets the buffer like an IP stack connection does.
type withBufferStub struct {
	stubPacketConn
	read func(getBuffer func(sizeHint int) []byte) (int, net.Addr, error)
}

func (c *withBufferStub) ReadFromWithBuffer(getBuffer func(sizeHint int) []byte) (int, net.Addr, error) {
	return c.read(getBuffer)
}

func (c *withBufferStub) ReadFrom(p []byte) (int, net.Addr, error) {
	return c.read(func(int) []byte { return p })
}

// timeoutOnlyError reports a timeout without being os.ErrDeadlineExceeded, like the one of gVisor.
type timeoutOnlyError struct{}

func (timeoutOnlyError) Error() string   { return "i/o timeout" }
func (timeoutOnlyError) Timeout() bool   { return true }
func (timeoutOnlyError) Temporary() bool { return true }

// poolRecorder counts the buffers which leave and re-enter the pool.
type poolRecorder struct {
	pool.Allocator
	mu   sync.Mutex
	gets []int
	puts int
}

func (r *poolRecorder) Get(size int) []byte {
	buf := r.Allocator.Get(size)
	if buf != nil {
		r.mu.Lock()
		r.gets = append(r.gets, size)
		r.mu.Unlock()
	}
	return buf
}

func (r *poolRecorder) Put(buf []byte) error {
	r.mu.Lock()
	r.puts++
	r.mu.Unlock()
	return r.Allocator.Put(buf)
}

func (r *poolRecorder) counts() (gets []int, puts int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.gets...), r.puts
}

func recordPool(t *testing.T) *poolRecorder {
	t.Helper()
	original := pool.DefaultAllocator
	recorder := &poolRecorder{Allocator: original}
	pool.DefaultAllocator = recorder
	t.Cleanup(func() { pool.DefaultAllocator = original })
	return recorder
}

func TestReadWithBufferAllocatesOnArrival(t *testing.T) {
	recorder := recordPool(t)
	synctest.Test(t, func(t *testing.T) {
		payload := bytes.Repeat([]byte("dns"), 100)
		source := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}
		arrived := make(chan struct{})
		conn := NewEnhancePacketConn(&withBufferStub{
			read: func(getBuffer func(sizeHint int) []byte) (int, net.Addr, error) {
				<-arrived
				return copy(getBuffer(len(payload)), payload), source, nil
			},
		})

		type readOutcome struct {
			data []byte
			put  func()
			addr net.Addr
			err  error
		}
		outcomes := make(chan readOutcome, 1)
		go func() {
			data, put, addr, err := conn.WaitReadFrom()
			outcomes <- readOutcome{data, put, addr, err}
		}()

		synctest.Wait() // the reader is blocked now
		if gets, _ := recorder.counts(); len(gets) != 0 {
			t.Errorf("an idle read took buffers of %v bytes from the pool", gets)
		}

		close(arrived)
		got := <-outcomes
		if got.err != nil || got.put == nil || got.addr != source || !bytes.Equal(got.data, payload) {
			t.Fatalf("read = %q, has put %v, %v, %v", got.data, got.put != nil, got.addr, got.err)
		}
		if gets, puts := recorder.counts(); len(gets) != 1 || gets[0] != len(payload) || puts != 0 {
			t.Fatalf("after the datagram arrived: took %v, returned %d; want one buffer of %d bytes", gets, puts, len(payload))
		}

		got.put()
		got.put()
		if _, puts := recorder.counts(); puts != 1 {
			t.Fatalf("buffer returned %d times, want once", puts)
		}
	})
}

func TestReadWithBufferReturnsUnusedBuffer(t *testing.T) {
	source := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}
	errRead := errors.New("read failed")

	testCases := []struct {
		name     string
		sizeHint int // no buffer is requested when negative
		addr     net.Addr
		err      error
		wantErr  error
		wantGets int
	}{
		{name: "empty datagram", sizeHint: 0, addr: source},
		{name: "empty datagram with a size hint", sizeHint: 100, addr: source, wantGets: 1},
		{name: "error after the buffer was taken", sizeHint: 1200, err: errRead, wantErr: errRead, wantGets: 1},
		{name: "error before a datagram arrived", sizeHint: -1, err: net.ErrClosed, wantErr: net.ErrClosed},
		{name: "timeout before a datagram arrived", sizeHint: -1, err: timeoutOnlyError{}, wantErr: os.ErrDeadlineExceeded},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := recordPool(t)
			conn := NewEnhancePacketConn(&withBufferStub{
				read: func(getBuffer func(sizeHint int) []byte) (int, net.Addr, error) {
					if tc.sizeHint >= 0 {
						getBuffer(tc.sizeHint)
					}
					return 0, tc.addr, tc.err
				},
			})

			data, put, addr, err := conn.WaitReadFrom()
			if len(data) != 0 || put != nil {
				t.Fatalf("read = %q, has put %v; want neither", data, put != nil)
			}
			if addr != tc.addr {
				t.Fatalf("addr = %v, want %v", addr, tc.addr)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if gets, puts := recorder.counts(); len(gets) != tc.wantGets || puts != tc.wantGets {
				t.Fatalf("took %v, returned %d; want %d of each", gets, puts, tc.wantGets)
			}
		})
	}
}

func TestReadWithBufferNormalizesTimeout(t *testing.T) {
	errOther := &net.OpError{Op: "read", Net: "udp", Err: errors.New("port unreachable")}
	wrapped := &net.OpError{Op: "read", Net: "udp", Err: os.ErrDeadlineExceeded}

	testCases := []struct {
		name string
		err  error
		want error
	}{
		{name: "none"},
		{name: "timeout of gVisor", err: &net.OpError{Op: "read", Net: "udp", Err: timeoutOnlyError{}}, want: os.ErrDeadlineExceeded},
		{name: "timeout of mipstack is kept", err: wrapped, want: wrapped},
		{name: "other errors are kept", err: errOther, want: errOther},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			conn := NewEnhancePacketConn(&withBufferStub{
				read: func(func(sizeHint int) []byte) (int, net.Addr, error) { return 0, nil, tc.err },
			})
			if _, _, _, err := conn.WaitReadFrom(); err != tc.want {
				t.Errorf("WaitReadFrom err = %v, want %v", err, tc.want)
			}
			if _, _, err := conn.ReadFrom(make([]byte, 16)); err != tc.want {
				t.Errorf("ReadFrom err = %v, want %v", err, tc.want)
			}
		})
	}
}

// TestReadWithBufferMatchesGenericRead feeds the same datagrams to the read path that takes a full buffer up front
// and to the one that waits for the datagram.
func TestReadWithBufferMatchesGenericRead(t *testing.T) {
	const (
		seed   = 20261227
		rounds = 2000
	)
	rng := rand.New(rand.NewPCG(seed, seed))
	sizes := []int{0, 1, 63, 64, 65, 512, 1200, 1500, udpRightSizeThreshold - 1, udpRightSizeThreshold, udpRightSizeThreshold + 1, 4096, pool.UDPBufferSize - 1, pool.UDPBufferSize}
	readErrs := []error{nil, nil, nil, os.ErrDeadlineExceeded, net.ErrClosed, errors.New("read failed")}

	content := make([]byte, pool.UDPBufferSize)
	for i := range content {
		content[i] = byte(rng.Uint32())
	}

	var (
		payload []byte
		source  net.Addr
		readErr error
	)
	stub := &withBufferStub{
		read: func(getBuffer func(sizeHint int) []byte) (int, net.Addr, error) {
			return copy(getBuffer(len(payload)), payload), source, readErr
		},
	}
	reference := &enhancePacketConn{PacketConn: stub}
	conn := NewEnhancePacketConn(stub)
	if _, ok := conn.(*enhanceWithBufferPacketConn); !ok {
		t.Fatalf("NewEnhancePacketConn returned %T", conn)
	}

	for round := range rounds {
		size := sizes[rng.IntN(len(sizes))]
		if rng.IntN(2) == 0 {
			size = rng.IntN(pool.UDPBufferSize + 1)
		}
		offset := rng.IntN(pool.UDPBufferSize - size + 1)
		payload = content[offset : offset+size]
		source = &net.UDPAddr{IP: net.IPv4(192, 0, 2, byte(rng.IntN(256))), Port: rng.IntN(1 << 16)}
		readErr = readErrs[rng.IntN(len(readErrs))]

		wantData, wantPut, wantAddr, wantErr := reference.WaitReadFrom()
		data, put, addr, err := conn.WaitReadFrom()
		if !bytes.Equal(data, wantData) || (put == nil) != (wantPut == nil) || addr != wantAddr || err != wantErr {
			t.Fatalf("seed %d round %d size %d: got %d bytes, has put %v, %v, %v; want %d bytes, has put %v, %v, %v",
				seed, round, size, len(data), put != nil, addr, err, len(wantData), wantPut != nil, wantAddr, wantErr)
		}
		if put != nil {
			put()
			wantPut()
		}
	}
}

// poolDropsItems reports whether sync.Pool discards a share of its items, which it does under the race detector.
func poolDropsItems() bool {
	var (
		items   sync.Pool
		dropped int
	)
	const rounds = 1000
	for range rounds {
		items.Put(new(int))
		if items.Get() == nil {
			dropped++
		}
	}
	return dropped > rounds/10
}

func TestReadWithBufferDoesNotAllocate(t *testing.T) {
	if poolDropsItems() {
		t.Skip("sync.Pool drops items under the race detector")
	}
	payload := bytes.Repeat([]byte("x"), 1200)
	source := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}
	conn := NewEnhancePacketConn(&withBufferStub{
		read: func(getBuffer func(sizeHint int) []byte) (int, net.Addr, error) {
			return copy(getBuffer(len(payload)), payload), source, nil
		},
	})
	allocs := testing.AllocsPerRun(1000, func() {
		if _, put, _, err := conn.WaitReadFrom(); err == nil && put != nil {
			put()
		}
	})
	if allocs != 0 {
		t.Fatalf("a read allocates %v times, want 0", allocs)
	}
}

func BenchmarkReadWithBuffer(b *testing.B) {
	payload := bytes.Repeat([]byte("x"), 1200)
	source := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}
	stub := &withBufferStub{
		read: func(getBuffer func(sizeHint int) []byte) (int, net.Addr, error) {
			return copy(getBuffer(len(payload)), payload), source, nil
		},
	}
	for _, bc := range []struct {
		name string
		conn EnhancePacketConn
	}{
		{"generic", &enhancePacketConn{PacketConn: stub}},
		{"with buffer", NewEnhancePacketConn(stub)},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, put, _, err := bc.conn.WaitReadFrom()
				if err != nil {
					b.Fatal(err)
				}
				put()
			}
		})
	}
}
