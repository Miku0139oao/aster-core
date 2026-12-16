package observable

import (
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/common/atomic"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func iterator[T any](item []T) chan T {
	ch := make(chan T)
	go func() {
		time.Sleep(100 * time.Millisecond)
		for _, elm := range item {
			ch <- elm
		}
		close(ch)
	}()
	return ch
}

func TestObservable(t *testing.T) {
	iter := iterator[int]([]int{1, 2, 3, 4, 5})
	src := NewObservable[int](iter)
	data, err := src.Subscribe()
	assert.Nil(t, err)
	count := 0
	for range data {
		count++
	}
	assert.Equal(t, count, 5)
}

func TestObservable_MultiSubscribe(t *testing.T) {
	iter := iterator[int]([]int{1, 2, 3, 4, 5})
	src := NewObservable[int](iter)
	ch1, _ := src.Subscribe()
	ch2, _ := src.Subscribe()
	count := atomic.NewInt32(0)

	var wg sync.WaitGroup
	wg.Add(2)
	waitCh := func(ch <-chan int) {
		for range ch {
			count.Add(1)
		}
		wg.Done()
	}
	go waitCh(ch1)
	go waitCh(ch2)
	wg.Wait()
	assert.Equal(t, int32(10), count.Load())
}

func TestObservable_UnSubscribe(t *testing.T) {
	iter := iterator[int]([]int{1, 2, 3, 4, 5})
	src := NewObservable[int](iter)
	data, err := src.Subscribe()
	assert.Nil(t, err)
	assert.True(t, src.HasSubscribers())
	src.UnSubscribe(data)
	assert.False(t, src.HasSubscribers())
	_, open := <-data
	assert.False(t, open)
}

func TestObservable_SubscribeClosedSource(t *testing.T) {
	iter := iterator[int]([]int{1})
	src := NewObservable[int](iter)
	data, _ := src.Subscribe()
	<-data
	select {
	case <-src.stopCh:
	case <-time.After(time.Second):
		assert.Fail(t, "timeout not stop")
	}
	assert.False(t, src.HasSubscribers())
	src.UnSubscribe(data)
	assert.False(t, src.HasSubscribers())
}

func TestObservable_UnSubscribeWithNotExistSubscription(t *testing.T) {
	sub := Subscription[int](make(chan int))
	iter := iterator[int]([]int{1})
	src := NewObservable[int](iter)
	src.UnSubscribe(sub)
}

func TestObservable_SubscribeGoroutineLeak(t *testing.T) {
	iter := iterator[int]([]int{1, 2, 3, 4, 5})
	src := NewObservable[int](iter)
	max := 100

	var list []Subscription[int]
	for i := 0; i < max; i++ {
		ch, _ := src.Subscribe()
		list = append(list, ch)
	}

	var wg sync.WaitGroup
	wg.Add(max)
	waitCh := func(ch <-chan int) {
		for range ch {
		}
		wg.Done()
	}

	for _, ch := range list {
		go waitCh(ch)
	}
	wg.Wait()

	for _, sub := range list {
		_, more := <-sub
		assert.False(t, more)
	}

	_, more := <-list[0]
	assert.False(t, more)
}

const (
	observableTestTimeout = 5 * time.Second
	observablePollTick    = time.Millisecond
)

func waitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(observableTestTimeout):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func subscriberBufferCap() int {
	return cap(newSubscriber[int]().Out())
}

func TestSubscriberEmitNonBlocking(t *testing.T) {
	sub := newSubscriber[int]()
	bufCap := cap(sub.Out())
	for i := 0; i < bufCap; i++ {
		sub.Emit(i)
	}
	if got := sub.Dropped(); got != 0 {
		t.Fatalf("Dropped() before overflow = %d, want 0", got)
	}
	const overflow = 5
	for i := 0; i < overflow; i++ {
		sub.Emit(bufCap + i)
	}
	if got := sub.Dropped(); got != overflow {
		t.Fatalf("Dropped() after overflow = %d, want %d", got, overflow)
	}
	if got := len(sub.Out()); got != bufCap {
		t.Fatalf("buffered items = %d, want %d", got, bufCap)
	}
	ch := sub.Out()
	for i := 0; i < bufCap; i++ {
		if got := <-ch; got != i {
			t.Fatalf("buffered item %d = %d, want %d", i, got, i)
		}
	}
	sub.Emit(42)
	if got := <-ch; got != 42 {
		t.Fatalf("item after drain = %d, want 42", got)
	}
	if got := sub.Dropped(); got != overflow {
		t.Fatalf("Dropped() after drain = %d, want %d", got, overflow)
	}
	sub.Close()
	if _, ok := <-ch; ok {
		t.Fatal("channel still open after Close")
	}
}

func TestObservable_SlowSubscriberDoesNotBlock(t *testing.T) {
	const items = 1000
	iter := make(chan int)
	src := NewObservable[int](iter)
	sub, err := src.Subscribe()
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < items; i++ {
			iter <- i
		}
	}()
	waitSignal(t, done, "producer with a non-reading subscriber")

	bufCap := subscriberBufferCap()
	require.Eventually(t, func() bool {
		return src.Dropped() == uint64(items-bufCap)
	}, observableTestTimeout, observablePollTick, "dropped count did not converge")
	if got, want := src.Dropped(), uint64(items-bufCap); got != want {
		t.Fatalf("Dropped() = %d, want %d", got, want)
	}
	if !src.HasSubscribers() {
		t.Fatal("HasSubscribers() = false, want true")
	}
	if got := len(sub); got != bufCap {
		t.Fatalf("slow subscriber buffered %d items, want %d", got, bufCap)
	}

	close(iter)
	waitSignal(t, src.stopCh, "observable stop")
	if got, want := src.Dropped(), uint64(items-bufCap); got != want {
		t.Fatalf("Dropped() after stop = %d, want %d", got, want)
	}
}

func TestObservable_UnSubscribeWhileBufferFull(t *testing.T) {
	iter := make(chan int)
	src := NewObservable[int](iter)
	sub, err := src.Subscribe()
	require.NoError(t, err)
	bufCap := subscriberBufferCap()

	for i := 0; i < bufCap; i++ {
		iter <- i
	}
	require.Eventually(t, func() bool {
		return len(sub) == bufCap
	}, observableTestTimeout, observablePollTick, "subscriber buffer did not fill")

	// An emit into a full buffer must be counted as a drop, not block.
	iter <- bufCap
	require.Eventually(t, func() bool {
		return src.Dropped() == 1
	}, observableTestTimeout, observablePollTick, "drop was not counted")

	unsubDone := make(chan struct{})
	go func() {
		src.UnSubscribe(sub)
		close(unsubDone)
	}()
	waitSignal(t, unsubDone, "UnSubscribe with a full subscriber buffer")

	// Emits after UnSubscribe must not be counted against the removed subscriber.
	for i := 0; i < 10; i++ {
		iter <- 1000 + i
	}
	close(iter)
	waitSignal(t, src.stopCh, "observable stop")

	if got := src.Dropped(); got != 1 {
		t.Fatalf("Dropped() after UnSubscribe = %d, want 1", got)
	}
	if src.HasSubscribers() {
		t.Fatal("HasSubscribers() = true after UnSubscribe")
	}
	for i := 0; i < bufCap; i++ {
		if got, ok := <-sub; !ok || got != i {
			t.Fatalf("queued item %d = (%d,%t), want (%d,true)", i, got, ok, i)
		}
	}
	if _, ok := <-sub; ok {
		t.Fatal("subscription channel still open after source close")
	}
}

func TestObservable_MultiSubscriberSlowFast(t *testing.T) {
	const items = 1000
	iter := make(chan int)
	src := NewObservable[int](iter)
	slow, err := src.Subscribe()
	require.NoError(t, err)
	fast, err := src.Subscribe()
	require.NoError(t, err)

	// Ack every item the fast subscriber reads before the producer sends the
	// next one, so the fast buffer never holds more than one item and cannot
	// overflow regardless of scheduling.
	ack := make(chan int)
	fastGot := make([]int, 0, items)
	fastDone := make(chan struct{})
	go func() {
		defer close(fastDone)
		for v := range fast {
			fastGot = append(fastGot, v)
			ack <- v
		}
	}()

	produceDone := make(chan struct{})
	go func() {
		defer close(produceDone)
		for i := 0; i < items; i++ {
			iter <- i
			<-ack
		}
	}()
	waitSignal(t, produceDone, "producer with slow and fast subscribers")
	close(iter)
	waitSignal(t, src.stopCh, "observable stop")
	waitSignal(t, fastDone, "fast subscriber drain")

	if len(fastGot) != items {
		t.Fatalf("fast subscriber received %d items, want %d", len(fastGot), items)
	}
	for i, v := range fastGot {
		if v != i {
			t.Fatalf("fast subscriber item %d = %d, want %d", i, v, i)
		}
	}
	bufCap := subscriberBufferCap()
	if got, want := src.Dropped(), uint64(items-bufCap); got != want {
		t.Fatalf("Dropped() = %d, want %d", got, want)
	}
	if got := len(slow); got != bufCap {
		t.Fatalf("slow subscriber buffered %d items, want %d", got, bufCap)
	}
}

func TestObservable_FilteredSubscriptionSkipsRejectedItems(t *testing.T) {
	iter := make(chan int)
	src := NewObservable[int](iter)
	filtered, err := src.SubscribeFiltered(func(v int) bool { return v%2 == 1 })
	require.NoError(t, err)

	// More rejected items than the subscriber buffer must queue nothing and
	// must not be counted as drops.
	bufCap := subscriberBufferCap()
	for i := 0; i < bufCap+50; i++ {
		iter <- i * 2
	}
	iter <- 4242*2 + 1
	select {
	case got := <-filtered:
		require.Equal(t, 4242*2+1, got, "filtered subscriber queued a rejected item")
	case <-time.After(observableTestTimeout):
		t.Fatal("timed out waiting for matching filtered item")
	}
	if got := src.Dropped(); got != 0 {
		t.Fatalf("Dropped() = %d, want 0 for rejected items", got)
	}
	src.UnSubscribe(filtered)
	close(iter)
	waitSignal(t, src.stopCh, "observable stop")
}

func TestObservable_CloseWithFullSubscriber(t *testing.T) {
	iter := make(chan int)
	src := NewObservable[int](iter)
	sub, err := src.Subscribe()
	require.NoError(t, err)
	bufCap := subscriberBufferCap()

	for i := 0; i < bufCap; i++ {
		iter <- i
	}
	require.Eventually(t, func() bool {
		return len(sub) == bufCap
	}, observableTestTimeout, observablePollTick, "subscriber buffer did not fill")

	close(iter)
	waitSignal(t, src.stopCh, "observable stop")

	if src.HasSubscribers() {
		t.Fatal("HasSubscribers() = true after source close")
	}
	if got := src.Dropped(); got != 0 {
		t.Fatalf("Dropped() = %d, want 0", got)
	}
	for i := 0; i < bufCap; i++ {
		select {
		case got, ok := <-sub:
			if !ok || got != i {
				t.Fatalf("queued item %d = (%d,%t), want (%d,true)", i, got, ok, i)
			}
		case <-time.After(observableTestTimeout):
			t.Fatalf("timed out reading queued item %d", i)
		}
	}
	if _, ok := <-sub; ok {
		t.Fatal("subscription channel still open after close")
	}
}

func TestObservable_DroppedCounterSurvivesUnsubscribe(t *testing.T) {
	iter := make(chan int)
	src := NewObservable[int](iter)
	sub, err := src.Subscribe()
	require.NoError(t, err)
	bufCap := subscriberBufferCap()

	const extra = 50
	for i := 0; i < bufCap+extra; i++ {
		iter <- i
	}
	require.Eventually(t, func() bool {
		return src.Dropped() == extra
	}, observableTestTimeout, observablePollTick, "drops were not counted")
	src.UnSubscribe(sub)
	if got := src.Dropped(); got != extra {
		t.Fatalf("Dropped() after UnSubscribe = %d, want %d", got, extra)
	}
	if src.HasSubscribers() {
		t.Fatal("HasSubscribers() = true after UnSubscribe")
	}

	close(iter)
	waitSignal(t, src.stopCh, "observable stop")
	if got := src.Dropped(); got != extra {
		t.Fatalf("Dropped() after source close = %d, want %d", got, extra)
	}
}

func Benchmark_Observable_1000(b *testing.B) {
	ch := make(chan int)
	o := NewObservable[int](ch)
	num := 1000

	subs := []Subscription[int]{}
	for i := 0; i < num; i++ {
		sub, _ := o.Subscribe()
		subs = append(subs, sub)
	}

	wg := sync.WaitGroup{}
	wg.Add(num)

	b.ResetTimer()
	for _, sub := range subs {
		go func(s Subscription[int]) {
			for range s {
			}
			wg.Done()
		}(sub)
	}

	for i := 0; i < b.N; i++ {
		ch <- i
	}

	close(ch)
	wg.Wait()
}
