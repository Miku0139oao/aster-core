package log

import (
	"io"
	"testing"
	"time"

	logrus "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

func TestEnabled(t *testing.T) {
	oldLevel := Level()
	SetLevel(INFO)
	t.Cleanup(func() { SetLevel(oldLevel) })

	require.False(t, Enabled(DEBUG))
	require.True(t, Enabled(INFO))

	sub := Subscribe()
	t.Cleanup(func() { UnSubscribe(sub) })
	require.True(t, Enabled(DEBUG))

	Debugln("debug event %d", 1)
	select {
	case event := <-sub:
		require.Equal(t, DEBUG, event.LogLevel)
		require.Equal(t, "debug event 1", event.Payload)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for debug event")
	}
}

func TestSubscribeLevelDoesNotEnableMoreVerboseLogs(t *testing.T) {
	oldLevel := Level()
	SetLevel(SILENT)
	t.Cleanup(func() { SetLevel(oldLevel) })

	sub := SubscribeLevel(ERROR)
	t.Cleanup(func() { UnSubscribe(sub) })
	require.False(t, Enabled(DEBUG), "error-level subscriber must not enable debug logging")
	require.False(t, Enabled(INFO), "error-level subscriber must not enable info logging")
	require.False(t, Enabled(WARNING), "error-level subscriber must not enable warning logging")
	require.True(t, Enabled(ERROR))

	debugSub := SubscribeLevel(DEBUG)
	require.True(t, Enabled(DEBUG))
	UnSubscribe(debugSub)
	require.False(t, Enabled(DEBUG))
	UnSubscribe(sub)
}

func TestInfolnDoesNotBlockWithSlowSubscriber(t *testing.T) {
	oldLevel := Level()
	SetLevel(INFO)
	oldOut := logrus.StandardLogger().Out
	logrus.SetOutput(io.Discard)

	sub := Subscribe()
	unsubscribe := func() {
		done := make(chan struct{})
		go func() {
			UnSubscribe(sub)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("UnSubscribe did not return with a full subscriber buffer")
		}
	}
	t.Cleanup(func() {
		unsubscribe()
		SetLevel(oldLevel)
		logrus.SetOutput(oldOut)
	})

	const (
		events                = 1000
		subscriberBufferLimit = 200 // common/observable subscriber buffer capacity
		timeout               = 5 * time.Second
	)
	before := Dropped()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < events; i++ {
			Infoln("slow subscriber event %d", i)
		}
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatal("Infoln blocked with a slow subscriber")
	}
	wantDrops := uint64(events - subscriberBufferLimit)
	require.Eventually(t, func() bool {
		return Dropped()-before == wantDrops
	}, timeout, time.Millisecond, "dropped count did not converge")
	if got := Dropped() - before; got != wantDrops {
		t.Fatalf("Dropped() delta = %d, want %d", got, wantDrops)
	}
	unsubscribe()

	fresh := Subscribe()
	t.Cleanup(func() { UnSubscribe(fresh) })
	Infoln("fresh event %d", 42)
	select {
	case event := <-fresh:
		require.Equal(t, INFO, event.LogLevel)
		require.Equal(t, "fresh event 42", event.Payload)
	case <-time.After(timeout):
		t.Fatal("timed out waiting for event on fresh subscriber")
	}
}

func TestSubscribeLevelFiltersBeforeBuffer(t *testing.T) {
	oldLevel := Level()
	SetLevel(DEBUG)
	oldOut := logrus.StandardLogger().Out
	logrus.SetOutput(io.Discard)
	t.Cleanup(func() {
		SetLevel(oldLevel)
		logrus.SetOutput(oldOut)
	})

	before := Dropped()
	sub := SubscribeLevel(ERROR)
	t.Cleanup(func() { UnSubscribe(sub) })

	const events = 500 // well above the 200-entry subscriber buffer
	for i := 0; i < events; i++ {
		Infoln("info event %d", i)
		Warnln("warn event %d", i)
		Debugln("debug event %d", i)
	}
	Errorln("wanted error")

	select {
	case event := <-sub:
		require.Equal(t, ERROR, event.LogLevel)
		require.Equal(t, "wanted error", event.Payload)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for matching error event")
	}
	require.Equal(t, before, Dropped(), "filtered levels must not fill the buffer or count as drops")
	select {
	case event := <-sub:
		t.Fatalf("unexpected extra event: %#v", event)
	default:
	}
}

func TestSubscriberLevelsAreIndependent(t *testing.T) {
	oldLevel := Level()
	SetLevel(SILENT)
	oldOut := logrus.StandardLogger().Out
	logrus.SetOutput(io.Discard)
	t.Cleanup(func() {
		SetLevel(oldLevel)
		logrus.SetOutput(oldOut)
	})

	before := Dropped()
	debugSub := SubscribeLevel(DEBUG)
	t.Cleanup(func() { UnSubscribe(debugSub) })
	errorSub := SubscribeLevel(ERROR)
	t.Cleanup(func() { UnSubscribe(errorSub) })

	Debugln("debug event")
	Infoln("info event")
	Warnln("warn event")
	Errorln("error event")

	for i, want := range []LogLevel{DEBUG, INFO, WARNING, ERROR} {
		select {
		case event := <-debugSub:
			require.Equal(t, want, event.LogLevel, "debug subscriber event %d", i)
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for debug subscriber event %d", i)
		}
	}
	select {
	case event := <-errorSub:
		require.Equal(t, ERROR, event.LogLevel)
		require.Equal(t, "error event", event.Payload)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for error subscriber event")
	}
	select {
	case event := <-errorSub:
		t.Fatalf("error subscriber received filtered event: %#v", event)
	default:
	}
	require.Equal(t, before, Dropped())
}

func BenchmarkDisabledDebugLog(b *testing.B) {
	oldLevel := Level()
	SetLevel(INFO)
	b.Cleanup(func() { SetLevel(oldLevel) })
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		Debugln("[Rule] use %s rules", "default")
	}
}

func benchmarkEnabledLog(b *testing.B, run func()) {
	b.Helper()
	oldLevel := Level()
	SetLevel(INFO)
	oldOut := logrus.StandardLogger().Out
	logrus.SetOutput(io.Discard)
	b.Cleanup(func() {
		SetLevel(oldLevel)
		logrus.SetOutput(oldOut)
	})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		run()
	}
}

func BenchmarkEnabledInfoLog(b *testing.B) {
	benchmarkEnabledLog(b, func() {
		Infoln("[Rule] use %s rules", "default")
	})
}

func BenchmarkEnabledInfoLogNoArgs(b *testing.B) {
	benchmarkEnabledLog(b, func() {
		Infoln("listener started")
	})
}

func BenchmarkSingLoggerInfo(b *testing.B) {
	benchmarkEnabledLog(b, func() {
		SingLogger.Info("listener", "started")
	})
}
