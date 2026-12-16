package dns

import (
	"strings"
	"testing"
	"time"

	D "github.com/miekg/dns"
)

func newTXTAnswerMsg(name string, chunks []string) *D.Msg {
	req := new(D.Msg)
	req.SetQuestion(name, D.TypeTXT)
	resp := new(D.Msg)
	resp.SetReply(req)
	resp.Answer = []D.RR{&D.TXT{
		Hdr: D.RR_Header{Name: name, Rrtype: D.TypeTXT, Class: D.ClassINET, Ttl: 300},
		Txt: chunks,
	}}
	return resp
}

func TestMsgCacheSkipsLargeAnswers(t *testing.T) {
	for _, algorithm := range []string{"lru", "arc"} {
		t.Run(algorithm, func(t *testing.T) {
			cache := Config{CacheAlgorithm: algorithm}.newCache()
			mc := cache.(*msgCache)

			// Small TXT response stays within the entry budget.
			smallQ := D.Question{Name: "small.example.", Qtype: D.TypeTXT, Qclass: D.ClassINET}
			putMsgToCache(cache, smallQ, newTXTAnswerMsg(smallQ.Name, []string{"ok"}))
			entry, _, hit := mc.inner.GetWithExpire(cacheKey(smallQ))
			if !hit || entry == nil {
				t.Fatal("small TXT response was not cached")
			}
			if entry.size <= 0 || entry.size > maxCacheEntryBytes {
				t.Fatalf("small entry size = %d, want 0 < size <= %d", entry.size, maxCacheEntryBytes)
			}

			// A large TXT answer must not be retained by either algorithm.
			largeChunks := make([]string, 40)
			for i := range largeChunks {
				largeChunks[i] = strings.Repeat("a", 250)
			}
			largeQ := D.Question{Name: "large.example.", Qtype: D.TypeTXT, Qclass: D.ClassINET}
			largeMsg := newTXTAnswerMsg(largeQ.Name, largeChunks)
			if len(largeMsg.Answer) > 0 && largeMsg.Len() <= maxCacheEntryBytes {
				t.Fatalf("test message is only %d bytes", largeMsg.Len())
			}
			putMsgToCache(cache, largeQ, largeMsg)
			if _, _, hit := getMsgFromCache(cache, largeQ); hit {
				t.Fatal("large TXT response was cached")
			}
			if _, _, hit := mc.inner.GetWithExpire(cacheKey(largeQ)); hit {
				t.Fatal("large TXT response reached the inner cache")
			}

			// Direct SetWithExpire also enforces the bound.
			directQ := D.Question{Name: "direct.example.", Qtype: D.TypeTXT, Qclass: D.ClassINET}
			directMsg := newTXTAnswerMsg(directQ.Name, largeChunks)
			cache.SetWithExpire(cacheKey(directQ), directMsg, time.Now().Add(time.Minute))
			if _, _, hit := mc.inner.GetWithExpire(cacheKey(directQ)); hit {
				t.Fatal("direct SetWithExpire cached an oversized message")
			}
		})
	}
}

func TestMsgCacheKeepsStaleSemanticsForSmallEntries(t *testing.T) {
	for _, algorithm := range []string{"lru", "arc"} {
		t.Run(algorithm, func(t *testing.T) {
			cache := Config{CacheAlgorithm: algorithm}.newCache()
			mc := cache.(*msgCache)
			q := D.Question{Name: "stale-small.example.", Qtype: D.TypeTXT, Qclass: D.ClassINET}
			putMsgToCache(cache, q, newTXTAnswerMsg(q.Name, []string{"stale-ok"}))

			entry, _, hit := mc.inner.GetWithExpire(cacheKey(q))
			if !hit || entry == nil {
				t.Fatal("warm cache miss")
			}
			expired := time.Now().Add(-time.Hour)
			mc.inner.SetWithExpire(cacheKey(q), entry, expired)

			msg, gotExpire, hit := getMsgFromCache(cache, q)
			if !hit || msg == nil {
				t.Fatal("stale entry must remain readable until capacity eviction")
			}
			if !gotExpire.Equal(expired.Truncate(time.Second)) && gotExpire.Unix() != expired.Unix() {
				t.Fatalf("expire = %v, want %v (second resolution)", gotExpire, expired)
			}
			if !gotExpire.Before(time.Now()) {
				t.Fatalf("expire = %v, want an already-expired entry", gotExpire)
			}
		})
	}
}

func TestMsgCacheOversizedRefreshInvalidatesOldEntry(t *testing.T) {
	for _, algorithm := range []string{"lru", "arc"} {
		t.Run(algorithm, func(t *testing.T) {
			cache := Config{CacheAlgorithm: algorithm}.newCache()
			mc := cache.(*msgCache)

			q := D.Question{Name: "grow.example.", Qtype: D.TypeTXT, Qclass: D.ClassINET}
			putMsgToCache(cache, q, newTXTAnswerMsg(q.Name, []string{"small"}))
			entry, _, hit := mc.inner.GetWithExpire(cacheKey(q))
			if !hit || entry == nil {
				t.Fatal("small response was not cached")
			}
			// Age the entry like an expired stale answer waiting for refresh.
			mc.inner.SetWithExpire(cacheKey(q), entry, time.Now().Add(-time.Hour))

			largeChunks := make([]string, 40)
			for i := range largeChunks {
				largeChunks[i] = strings.Repeat("a", 250)
			}
			putMsgToCache(cache, q, newTXTAnswerMsg(q.Name, largeChunks))

			if _, _, hit := getMsgFromCache(cache, q); hit {
				t.Fatal("oversized refresh left the expired cached answer readable")
			}
			if _, _, hit := mc.inner.GetWithExpire(cacheKey(q)); hit {
				t.Fatal("oversized refresh left the old entry in the inner cache")
			}

			// The direct SetWithExpire path must also invalidate a prior entry.
			q2 := D.Question{Name: "direct-grow.example.", Qtype: D.TypeTXT, Qclass: D.ClassINET}
			putMsgToCache(cache, q2, newTXTAnswerMsg(q2.Name, []string{"small"}))
			cache.SetWithExpire(cacheKey(q2), newTXTAnswerMsg(q2.Name, largeChunks), time.Now().Add(time.Minute))
			if _, _, hit := getMsgFromCache(cache, q2); hit {
				t.Fatal("direct oversized SetWithExpire left the old entry cached")
			}
		})
	}
}
