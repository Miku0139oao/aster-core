package http

import (
	"context"
	"fmt"
	"io"
	"net"
	stdhttp "net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestUASetAndGetConcurrent(t *testing.T) {
	original := UA()
	t.Cleanup(func() { SetUA(original) })

	const (
		workers    = 8
		iterations = 500
	)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				SetUA(fmt.Sprintf("ua-%d-%d", worker, j))
				_ = UA()
			}
		}(i)
	}
	wg.Wait()
}

func TestHttpRequestDoesNotKeepIdleConnection(t *testing.T) {
	closed := make(chan struct{}, 1)
	srv := httptest.NewUnstartedServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	srv.Config.ConnState = func(_ net.Conn, state stdhttp.ConnState) {
		if state == stdhttp.StateClosed {
			select {
			case closed <- struct{}{}:
			default:
			}
		}
	}
	srv.Start()
	defer srv.Close()

	resp, err := HttpRequest(context.Background(), srv.URL, stdhttp.MethodGet, nil, nil)
	assert.NoError(t, err)
	if err != nil {
		return
	}
	body, err := io.ReadAll(resp.Body)
	assert.NoError(t, err)
	assert.Equal(t, "ok", string(body))
	assert.NoError(t, resp.Body.Close())

	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("connection stayed open after response completed")
	}
}
