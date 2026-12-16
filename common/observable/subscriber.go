package observable

import (
	"sync"
	"sync/atomic"
)

type Subscription[T any] <-chan T

type Subscriber[T any] struct {
	buffer  chan T
	once    sync.Once
	dropped atomic.Uint64
	// accept, when non-nil, filters items before they reach the buffer so a
	// filtered subscriber never queues or drops items it does not want.
	accept func(T) bool
}

// Emit delivers item to the subscriber without blocking. If the subscriber's
// buffer is full, the item is dropped and counted by Dropped.
func (s *Subscriber[T]) Emit(item T) {
	s.emit(item)
}

// emit delivers item without blocking and reports whether it was queued.
func (s *Subscriber[T]) emit(item T) bool {
	select {
	case s.buffer <- item:
		return true
	default:
		s.dropped.Add(1)
		return false
	}
}

// Dropped returns the number of items dropped because the subscriber's buffer
// was full.
func (s *Subscriber[T]) Dropped() uint64 {
	return s.dropped.Load()
}

func (s *Subscriber[T]) Out() Subscription[T] {
	return s.buffer
}

func (s *Subscriber[T]) Close() {
	s.once.Do(func() {
		close(s.buffer)
	})
}

func newSubscriber[T any]() *Subscriber[T] {
	sub := &Subscriber[T]{
		buffer: make(chan T, 200),
	}
	return sub
}
