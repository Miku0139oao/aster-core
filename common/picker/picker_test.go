package picker

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
)

func sleepAndSend[T any](ctx context.Context, delay int, input T) func() (T, error) {
	return func() (T, error) {
		timer := time.NewTimer(time.Millisecond * time.Duration(delay))
		select {
		case <-timer.C:
			return input, nil
		case <-ctx.Done():
			return lo.Empty[T](), ctx.Err()
		}
	}
}

func TestPicker_Basic(t *testing.T) {
	t.Parallel()
	picker, ctx := WithContext[int](context.Background())
	picker.Go(sleepAndSend(ctx, 200, 2))
	picker.Go(sleepAndSend(ctx, 100, 1))

	number := picker.Wait()
	assert.NotNil(t, number)
	assert.Equal(t, number, 1)
}

func TestPicker_Timeout(t *testing.T) {
	t.Parallel()
	picker, ctx := WithTimeout[int](context.Background(), time.Millisecond*5)
	picker.Go(sleepAndSend(ctx, 100, 1))

	number := picker.Wait()
	assert.Equal(t, number, lo.Empty[int]())
	assert.NotNil(t, picker.Error())
}

// TestPicker_CloseWhileTasksRunning mirrors batchExchange: Close is called
// without Wait while previously spawned tasks may still be finishing and
// entering the once.Do success path.
func TestPicker_CloseWhileTasksRunning(t *testing.T) {
	for i := 0; i < 200; i++ {
		p, _ := WithTimeout[int](context.Background(), time.Hour)
		taskDone := make(chan struct{})
		p.Go(func() (int, error) {
			defer close(taskDone)
			return 1, nil
		})
		if err := p.Close(); err != nil {
			t.Fatalf("iteration %d: Close() = %v, want nil", i, err)
		}
		<-taskDone
		if got := p.Wait(); got != 1 {
			t.Fatalf("iteration %d: Wait() = %d, want 1", i, got)
		}
		if err := p.Close(); err != nil {
			t.Fatalf("iteration %d: repeated Close() = %v, want nil", i, err)
		}
	}
}

// TestPicker_ConcurrentCloseAndGoResult races a finishing Go task with Close
// and then Wait.
func TestPicker_ConcurrentCloseAndGoResult(t *testing.T) {
	for i := 0; i < 200; i++ {
		p, _ := WithTimeout[int](context.Background(), time.Hour)
		start := make(chan struct{})
		var closeWG sync.WaitGroup
		closeWG.Add(1)
		p.Go(func() (int, error) {
			<-start
			return 7, nil
		})
		go func() {
			defer closeWG.Done()
			<-start
			_ = p.Close()
		}()
		close(start)
		closeWG.Wait()
		if got := p.Wait(); got != 7 {
			t.Fatalf("iteration %d: Wait() = %d, want 7", i, got)
		}
		// Close after Wait must also be safe.
		_ = p.Close()
	}
}

// TestPicker_CloseCancelsContext verifies Close cancels the derived context
// and that Wait still returns after Close.
func TestPicker_CloseCancelsContext(t *testing.T) {
	p, ctx := WithTimeout[int](context.Background(), time.Hour)
	observed := make(chan error, 1)
	p.Go(func() (int, error) {
		<-ctx.Done()
		observed <- ctx.Err()
		return 0, ctx.Err()
	})
	if err := p.Close(); err != nil {
		t.Fatalf("Close() = %v, want nil", err)
	}
	select {
	case err := <-observed:
		if err != context.Canceled {
			t.Fatalf("task saw ctx.Err() = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for task to observe cancellation")
	}
	_ = p.Wait()
	if p.Error() != context.Canceled {
		t.Fatalf("Error() = %v, want context.Canceled", p.Error())
	}
}
