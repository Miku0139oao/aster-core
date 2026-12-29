package log

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	logrus "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

// useRecent starts with an empty buffer at the given level, without console
// output, and restores the global state afterwards.
func useRecent(t *testing.T, level LogLevel) {
	t.Helper()
	reset := func() {
		recent.mu.Lock()
		defer recent.mu.Unlock()
		recent.entries = [recentCapacity]RecentEntry{}
		recent.next, recent.count = 0, 0
	}
	oldLevel, oldOut := Level(), logrus.StandardLogger().Out
	reset()
	SetLevel(level)
	SetOutput(io.Discard)
	t.Cleanup(func() {
		SetLevel(oldLevel)
		SetOutput(oldOut)
		reset()
	})
}

func TestRecentKeepsNewest(t *testing.T) {
	t.Run("overwrites the oldest", func(t *testing.T) {
		useRecent(t, INFO)
		require.Empty(t, Recent())

		const extra = 20
		for i := range recentCapacity + extra {
			Warnln("warning %d", i)
		}
		entries := Recent()
		require.Len(t, entries, recentCapacity)
		for i, entry := range entries {
			require.Equal(t, fmt.Sprintf("warning %d", extra+i), entry.Message)
			require.Equal(t, WARNING, entry.Level)
			require.False(t, entry.Time.IsZero())
			if i > 0 {
				require.False(t, entry.Time.Before(entries[i-1].Time))
			}
		}

		// The result is a copy.
		entries[0].Message = "changed"
		require.Equal(t, fmt.Sprintf("warning %d", extra), Recent()[0].Message)
	})

	t.Run("keeps only warnings and errors", func(t *testing.T) {
		useRecent(t, DEBUG)
		Debugln("debug")
		Infoln("info")
		Warnln("warning")
		Errorln("error")

		entries := Recent()
		require.Len(t, entries, 2)
		require.Equal(t, WARNING, entries[0].Level)
		require.Equal(t, "warning", entries[0].Message)
		require.Equal(t, ERROR, entries[1].Level)
		require.Equal(t, "error", entries[1].Message)
	})

	t.Run("truncates long messages", func(t *testing.T) {
		useRecent(t, INFO)
		exact := strings.Repeat("a", recentPayloadLimit)
		Warnln("%s", exact)
		Warnln("%s", exact+"b")
		// The three-byte character starts one or two bytes before the limit.
		for _, room := range []int{1, 2} {
			Warnln("%s", strings.Repeat("a", recentPayloadLimit-room)+"界界")
		}
		// It fits exactly.
		Warnln("%s", strings.Repeat("a", recentPayloadLimit-3)+"界界")

		entries := Recent()
		require.Len(t, entries, 5)
		require.Equal(t, exact, entries[0].Message)
		require.Equal(t, exact, entries[1].Message)
		require.Equal(t, exact[:recentPayloadLimit-1], entries[2].Message)
		require.Equal(t, exact[:recentPayloadLimit-2], entries[3].Message)
		require.Equal(t, exact[:recentPayloadLimit-3]+"界", entries[4].Message)
		for _, entry := range entries {
			require.True(t, utf8.ValidString(entry.Message))
		}
	})

	t.Run("keeps nothing while silent", func(t *testing.T) {
		useRecent(t, SILENT)
		Errorln("without subscriber")

		// A subscriber makes the event pass, it is still not retained.
		sub := SubscribeLevel(ERROR)
		t.Cleanup(func() { UnSubscribe(sub) })
		Errorln("with subscriber")
		select {
		case event := <-sub:
			require.Equal(t, "with subscriber", event.Payload)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for the subscribed event")
		}
		require.Empty(t, Recent())
	})

	t.Run("concurrent use", func(t *testing.T) {
		useRecent(t, INFO)
		const (
			writers = 8
			events  = 100
		)
		var wg sync.WaitGroup
		for writer := range writers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range events {
					Warnln("%d %d", writer, i)
					if n := len(Recent()); n == 0 || n > recentCapacity {
						t.Errorf("Recent returned %d entries", n)
					}
				}
			}()
		}
		wg.Wait()

		entries := Recent()
		require.Len(t, entries, recentCapacity)
		last := [writers]int{}
		for i := range last {
			last[i] = -1
		}
		for _, entry := range entries {
			var writer, i int
			_, err := fmt.Sscanf(entry.Message, "%d %d", &writer, &i)
			require.NoError(t, err)
			require.Greater(t, i, last[writer], "events of one writer must stay in order")
			last[writer] = i
		}
	})
}

func TestSetOutputRedirectsConsole(t *testing.T) {
	useRecent(t, INFO)
	var output bytes.Buffer
	SetOutput(&output)
	Infoln("redirected message")
	require.Contains(t, output.String(), "redirected message")
}
