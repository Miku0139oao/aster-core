package log

import (
	"io"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	log "github.com/sirupsen/logrus"
)

const (
	recentCapacity     = 128
	recentPayloadLimit = 1 << 10
)

// RecentEntry is one retained log event.
type RecentEntry struct {
	Time    time.Time `json:"time"`
	Level   LogLevel  `json:"level"`
	Message string    `json:"message"`
}

type recentBuffer struct {
	mu      sync.Mutex
	entries [recentCapacity]RecentEntry
	next    int
	count   int
}

var recent recentBuffer

func (b *recentBuffer) add(entry RecentEntry) {
	b.mu.Lock()
	b.entries[b.next] = entry
	b.next = (b.next + 1) % recentCapacity
	if b.count < recentCapacity {
		b.count++
	}
	b.mu.Unlock()
}

func (b *recentBuffer) snapshot() []RecentEntry {
	b.mu.Lock()
	defer b.mu.Unlock()
	entries := make([]RecentEntry, 0, b.count)
	start := (b.next - b.count + recentCapacity) % recentCapacity
	for i := 0; i < b.count; i++ {
		entries = append(entries, b.entries[(start+i)%recentCapacity])
	}
	return entries
}

// recordRecent keeps event when it is a warning or worse. Nothing is kept while
// the configured level is silent.
func recordRecent(event Event) {
	if event.LogLevel < WARNING || Level() == SILENT {
		return
	}
	recent.add(RecentEntry{Time: time.Now(), Level: event.LogLevel, Message: truncateRecent(event.Payload)})
}

// truncateRecent copies the retained part, so a long message is not kept alive
// by its prefix, and never cuts a UTF-8 sequence in half.
func truncateRecent(payload string) string {
	if len(payload) <= recentPayloadLimit {
		return payload
	}
	end := recentPayloadLimit
	for end > 0 && !utf8.RuneStart(payload[end]) {
		end--
	}
	return strings.Clone(payload[:end])
}

// Recent returns the latest warnings and errors, oldest first.
func Recent() []RecentEntry {
	return recent.snapshot()
}

// SetOutput redirects console logging. Commands whose standard output has to
// stay machine-readable use it to move logs to standard error.
func SetOutput(w io.Writer) {
	log.SetOutput(w)
}
