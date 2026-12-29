package trafficcontrol

import (
	"sort"
	"strings"
)

// ReportKey is a report series that currently has data.
type ReportKey struct {
	Key string `json:"key"`
	// LastSeen is the Unix time in seconds of the latest update.
	LastSeen int64 `json:"last_seen"`
}

// ReportKeys lists the report series whose key starts with prefix, sorted by
// key. A limit outside 1 to maxReportSeries is treated as maxReportSeries. The
// result is never nil.
func (m *Manager) ReportKeys(prefix string, limit int) []ReportKey {
	if limit < 1 || limit > maxReportSeries {
		limit = maxReportSeries
	}
	keys := make([]ReportKey, 0)
	// Same lock order as updateReportHourly: reportsMu, then one series at a time.
	m.reportsMu.RLock()
	for key, series := range m.reports {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		series.mu.Lock()
		updated := series.Updated
		// A series is published just before its first write.
		empty := len(series.Hourly) == 0 && len(series.Daily) == 0 && len(series.Monthly) == 0
		series.mu.Unlock()
		if !empty {
			keys = append(keys, ReportKey{Key: key, LastSeen: updated})
		}
	}
	m.reportsMu.RUnlock()

	sort.Slice(keys, func(i, j int) bool { return keys[i].Key < keys[j].Key })
	if len(keys) > limit {
		keys = keys[:limit]
	}
	return keys
}
