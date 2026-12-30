package route

import (
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/tunnel/statistic"

	"github.com/metacubex/http"
	"github.com/metacubex/http/httptest"
	"github.com/stretchr/testify/require"
)

func TestConnectionRouterRejectsMassDelete(t *testing.T) {
	router := connectionRouter()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/", strings.NewReader(""))
	router.ServeHTTP(rec, req)

	require.NotEqual(t, http.StatusNoContent, rec.Code, "DELETE /connections must not close all connections")
	// GET / exists, so an unsupported DELETE should be 405, not 204.
	require.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestConnectionRouterKeepsIndividualClose(t *testing.T) {
	router := connectionRouter()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/nonexistent-id", strings.NewReader(""))
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusNoContent, rec.Code)
}

func TestConnectionIntervalValidation(t *testing.T) {
	tests := []struct {
		name    string
		query   string
		want    time.Duration
		wantErr bool
	}{
		{name: "default", want: time.Second},
		{name: "positive", query: "250", want: 250 * time.Millisecond},
		{name: "below minimum clamps", query: "1", want: 250 * time.Millisecond},
		{name: "slow client", query: "5000", want: 5 * time.Second},
		{name: "zero", query: "0", wantErr: true},
		{name: "negative", query: "-1", wantErr: true},
		{name: "overflow", query: strconv.FormatInt(maxConnectionIntervalMilliseconds+1, 10), wantErr: true},
		{name: "integer overflow", query: "9223372036854775808", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/connections?interval="+test.query, nil)
			got, err := connectionInterval(request)
			if test.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.want, got)
		})
	}
}

func TestConnectionHubSharesSnapshotAcrossClients(t *testing.T) {
	hub := &connectionHub{clients: make(map[*connectionSubscriber]struct{})}
	fast := &connectionSubscriber{interval: 250 * time.Millisecond, notify: make(chan struct{}, 1)}
	slow := &connectionSubscriber{interval: time.Second, notify: make(chan struct{}, 1)}
	hub.clients[fast] = struct{}{}
	hub.clients[slow] = struct{}{}

	t0 := time.Unix(100, 0)
	hub.publishDue(t0)
	fastFirst := fast.pending.Swap(nil)
	slowFirst := slow.pending.Swap(nil)
	require.NotNil(t, fastFirst)
	require.Same(t, fastFirst, slowFirst, "due clients must receive the same encoded snapshot")
	require.Len(t, fast.notify, 1)

	// No subscriber is due 100ms later: no snapshot is built or delivered.
	hub.publishDue(t0.Add(100 * time.Millisecond))
	require.Nil(t, fast.pending.Load())
	require.Nil(t, slow.pending.Load())

	// At 250ms only the fast client is due and gets a fresh snapshot.
	hub.publishDue(t0.Add(250 * time.Millisecond))
	fastSecond := fast.pending.Swap(nil)
	require.NotNil(t, fastSecond)
	require.NotSame(t, fastFirst, fastSecond)
	require.Nil(t, slow.pending.Swap(nil))
}

const (
	testHubTick  = 5 * time.Millisecond
	testHubLimit = 10 * time.Second
)

func newTestConnectionHub() *connectionHub {
	return &connectionHub{tick: testHubTick, clients: make(map[*connectionSubscriber]struct{})}
}

func (h *connectionHub) isStarted() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.started
}

// receiveSnapshot waits for the next snapshot the way getConnections does.
func receiveSnapshot(sub *connectionSubscriber) bool {
	timeout := time.NewTimer(testHubLimit)
	defer timeout.Stop()
	for {
		select {
		case <-sub.notify:
			if snapshot := sub.pending.Swap(nil); snapshot != nil {
				return len(snapshot.data) > 0
			}
		case <-timeout.C:
			return false
		}
	}
}

func TestConnectionsTickerStops(t *testing.T) {
	hub := newTestConnectionHub()
	// Start the publisher here instead of in subscribe to observe its return.
	hub.started = true
	stopped := make(chan struct{})
	first := hub.subscribe(testHubTick)
	second := hub.subscribe(testHubTick)
	go func() {
		defer close(stopped)
		hub.run()
	}()
	require.True(t, receiveSnapshot(first))
	require.True(t, receiveSnapshot(second))

	// One client leaving does not affect the other. The first snapshot may have
	// been published before that, the ones after it were not.
	hub.unsubscribe(first)
	for range 3 {
		require.True(t, receiveSnapshot(second))
	}
	require.True(t, hub.isStarted())

	hub.unsubscribe(second)
	select {
	case <-stopped:
	case <-time.After(testHubLimit):
		t.Fatal("publisher kept running without subscribers")
	}
	require.False(t, hub.isStarted())

	resumed := hub.subscribe(testHubTick)
	require.True(t, hub.isStarted())
	require.True(t, receiveSnapshot(resumed), "a new subscriber must get snapshots again")
	hub.unsubscribe(resumed)
	require.Eventually(t, func() bool { return !hub.isStarted() }, testHubLimit, testHubTick)
}

func TestConnectionHubServesReturningSubscribers(t *testing.T) {
	hub := newTestConnectionHub()
	const workers = 4
	missed := make(chan int, workers)
	var group sync.WaitGroup
	for range workers {
		group.Add(1)
		go func() {
			defer group.Done()
			for round := range 30 {
				sub := hub.subscribe(testHubTick)
				received := receiveSnapshot(sub)
				hub.unsubscribe(sub)
				if !received {
					missed <- round
					return
				}
			}
		}()
	}
	group.Wait()
	close(missed)
	for round := range missed {
		t.Errorf("subscriber got no snapshot in round %d", round)
	}
	require.Eventually(t, func() bool { return !hub.isStarted() }, testHubLimit, testHubTick)
}

func TestConnectionSnapshotUsesEmptyArray(t *testing.T) {
	snapshot := normalizedConnectionSnapshot(&statistic.Snapshot{})
	body, err := json.Marshal(snapshot)
	require.NoError(t, err)
	require.Contains(t, string(body), `"connections":[]`)
}

func TestConnectionRouterRecognizesCaseInsensitiveUpgrade(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/?interval=0", nil)
	request.Header.Set("Upgrade", "WebSocket")
	recorder := httptest.NewRecorder()
	connectionRouter().ServeHTTP(recorder, request)

	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.Contains(t, recorder.Body.String(), "interval must be a positive integer")
}
