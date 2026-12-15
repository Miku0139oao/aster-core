package log

import (
	"fmt"
	"os"
	"sync"
	"sync/atomic"

	"github.com/Miku0139oao/aster-core/common/observable"

	log "github.com/sirupsen/logrus"
)

var (
	// logCh is buffered so producers do not rendezvous with the single
	// Observable fan-out goroutine on every event.
	logCh  = make(chan Event, 256)
	source = observable.NewObservable[Event](logCh)
	level  atomic.Int32

	// subscriberMinLevel caches the minimum requested level (the most verbose
	// wanted event) across /logs subscribers, or SILENT when none exist. Hot
	// path Enabled checks load it atomically instead of taking a lock.
	subscriberMinLevel atomic.Int32
	subscriberMu       sync.Mutex
	subscriberLevels   = map[observable.Subscription[Event]]LogLevel{}
	subscriberCounts   [SILENT + 1]int
)

func init() {
	level.Store(int32(INFO))
	subscriberMinLevel.Store(int32(SILENT))
	log.SetOutput(os.Stdout)
	log.SetLevel(log.DebugLevel)
	log.SetFormatter(&log.TextFormatter{
		FullTimestamp:             true,
		TimestampFormat:           "2006-01-02T15:04:05.000000000Z07:00",
		EnvironmentOverrideColors: true,
	})
}

type Event struct {
	LogLevel LogLevel
	Payload  string
}

func (e *Event) Type() string {
	return e.LogLevel.String()
}

func Infoln(format string, v ...any) {
	emit(INFO, format, v...)
}

func Warnln(format string, v ...any) {
	emit(WARNING, format, v...)
}

func Errorln(format string, v ...any) {
	emit(ERROR, format, v...)
}

func Debugln(format string, v ...any) {
	emit(DEBUG, format, v...)
}

func Fatalln(format string, v ...any) {
	log.Fatalf(format, v...)
}

// Subscribe receives every log event, including DEBUG.
func Subscribe() observable.Subscription[Event] {
	return SubscribeLevel(DEBUG)
}

// SubscribeLevel receives events at minLevel and above. The requested level
// bounds global debug work: an error-only dashboard subscriber must not make
// Enabled(DEBUG) true for hot paths that format debug logs before filtering.
func SubscribeLevel(minLevel LogLevel) observable.Subscription[Event] {
	sub, err := source.Subscribe()
	if err != nil {
		return nil
	}
	if minLevel < DEBUG {
		minLevel = DEBUG
	}
	if minLevel > SILENT {
		minLevel = SILENT
	}
	subscriberMu.Lock()
	subscriberLevels[sub] = minLevel
	subscriberCounts[minLevel]++
	subscriberMinLevel.Store(int32(minSubscriberLevelLocked()))
	subscriberMu.Unlock()
	return sub
}

func minSubscriberLevelLocked() LogLevel {
	for l := DEBUG; l <= SILENT; l++ {
		if subscriberCounts[l] > 0 {
			return l
		}
	}
	return SILENT
}

func UnSubscribe(sub observable.Subscription[Event]) {
	subscriberMu.Lock()
	if minLevel, ok := subscriberLevels[sub]; ok {
		delete(subscriberLevels, sub)
		if subscriberCounts[minLevel] > 0 {
			subscriberCounts[minLevel]--
		}
		subscriberMinLevel.Store(int32(minSubscriberLevelLocked()))
	}
	subscriberMu.Unlock()
	source.UnSubscribe(sub)
}

// Dropped returns the number of log events dropped because a subscriber's
// buffer was full. A slow subscriber never blocks logging.
func Dropped() uint64 {
	return source.Dropped()
}

func Level() LogLevel {
	return LogLevel(level.Load())
}

func SetLevel(newLevel LogLevel) {
	level.Store(int32(newLevel))
}

// Enabled reports whether a log call at logLevel has an active destination:
// either the console level includes it or at least one subscriber requested
// that level or a more verbose one.
func Enabled(logLevel LogLevel) bool {
	if logLevel >= Level() {
		return true
	}
	return LogLevel(subscriberMinLevel.Load()) <= logLevel
}

func emit(logLevel LogLevel, format string, v ...any) {
	if !Enabled(logLevel) {
		return
	}
	payload := format
	if len(v) > 0 {
		payload = fmt.Sprintf(format, v...)
	}
	dispatch(Event{LogLevel: logLevel, Payload: payload})
}

func emitArgs(logLevel LogLevel, args ...any) {
	if !Enabled(logLevel) {
		return
	}
	dispatch(Event{LogLevel: logLevel, Payload: fmt.Sprint(args...)})
}

func dispatch(event Event) {
	if source.HasSubscribers() {
		logCh <- event
	}
	print(event)
}

func print(data Event) {
	if data.LogLevel < Level() {
		return
	}

	switch data.LogLevel {
	case INFO:
		log.Infoln(data.Payload)
	case WARNING:
		log.Warnln(data.Payload)
	case ERROR:
		log.Errorln(data.Payload)
	case DEBUG:
		log.Debugln(data.Payload)
	}
}
