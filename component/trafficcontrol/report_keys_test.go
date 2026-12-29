package trafficcontrol

import (
	"encoding/json"
	"net/netip"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReportKeys(t *testing.T) {
	phoneFlow := Flow{SourceIP: netip.MustParseAddr("192.0.2.9")}

	t.Run("empty", func(t *testing.T) {
		keys := NewManager().ReportKeys("", 0)
		require.NotNil(t, keys)
		require.Empty(t, keys)
		encoded, err := json.Marshal(keys)
		require.NoError(t, err)
		require.Equal(t, "[]", string(encoded))
	})

	t.Run("prefix, order and limit", func(t *testing.T) {
		start := time.Date(2026, time.December, 1, 10, 30, 0, 0, time.UTC)
		now := start
		manager := NewManager()
		manager.now = func() time.Time { return now }
		require.NoError(t, manager.Configure(testManagerConfig(filepath.Join(t.TempDir(), "traffic.db"))))
		// The clock is a plain variable, so nothing may read it in the background.
		require.NoError(t, manager.stopFlusher())
		defer manager.Close()

		phone := manager.Open(phoneFlow)
		require.NotNil(t, phone)
		phone.Record(Upload, 10)
		phone.Close()

		now = start.Add(time.Minute)
		global := manager.Open(Flow{})
		require.NotNil(t, global)
		global.Record(Download, 10)
		global.Close()

		// Created but never written: it has no data to report yet.
		require.NotNil(t, manager.reportSeries("device:unused"))

		device := ReportKey{Key: "device:phone", LastSeen: start.Unix()}
		pair := ReportKey{Key: "device:phone|global:global", LastSeen: start.Unix()}
		total := ReportKey{Key: "global:global", LastSeen: start.Add(time.Minute).Unix()}

		all := []ReportKey{device, pair, total}
		require.Equal(t, all, manager.ReportKeys("", 0))
		require.Equal(t, []ReportKey{device, pair}, manager.ReportKeys("device:", 0))
		require.Equal(t, []ReportKey{pair}, manager.ReportKeys("device:phone|", 0))
		require.Equal(t, []ReportKey{total}, manager.ReportKeys("global:", 0))

		require.Equal(t, []ReportKey{device}, manager.ReportKeys("", 1))
		require.Equal(t, []ReportKey{device, pair}, manager.ReportKeys("", 2))
		require.Equal(t, all, manager.ReportKeys("", -1))
		require.Equal(t, all, manager.ReportKeys("", maxReportSeries+1))

		missing := manager.ReportKeys("rule:", 0)
		require.NotNil(t, missing)
		require.Empty(t, missing)
	})

	t.Run("concurrent with record", func(t *testing.T) {
		manager := NewManager()
		config := testManagerConfig(filepath.Join(t.TempDir(), "traffic.db"))
		config.Policies[0].Quota = QuotaConfig{}
		require.NoError(t, manager.Configure(config))
		defer manager.Close()

		var workers sync.WaitGroup
		for worker := 0; worker < 4; worker++ {
			workers.Add(1)
			go func() {
				defer workers.Done()
				for i := 0; i < 200; i++ {
					session := manager.Open(phoneFlow)
					session.Record(Upload, 1)
					session.Close()
				}
			}()
		}
		done := make(chan struct{})
		go func() {
			workers.Wait()
			close(done)
		}()

		for running := true; running; {
			select {
			case <-done:
				running = false
			default:
			}
			keys := manager.ReportKeys("", 0)
			require.LessOrEqual(t, len(keys), 3)
			require.True(t, sort.SliceIsSorted(keys, func(i, j int) bool { return keys[i].Key < keys[j].Key }))
			for _, key := range keys {
				require.Positive(t, key.LastSeen, key.Key)
			}
		}
		require.Len(t, manager.ReportKeys("", 0), 3)
	})
}
