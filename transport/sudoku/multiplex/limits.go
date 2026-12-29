package multiplex

const (
	// maxStreams bounds the streams a peer may have open on one server session,
	// including the ones still waiting for AcceptStream. Further opens are
	// answered with a reset.
	maxStreams = 4096

	// maxOpenPayload bounds the payload of an open frame, which carries a single
	// target address.
	maxOpenPayload = 512

	// maxQueuedBytesPerSession bounds the unread payload retained by all streams
	// of one session together. The stream that exceeds it is reset. The limit of
	// a single stream is maxQueuedBytesPerStream.
	maxQueuedBytesPerSession = 64 * 1024 * 1024

	// maxQueuedResets bounds the resets waiting to be written. A peer that lets
	// more of them pile up is not reading, so the session is closed.
	maxQueuedResets = 1024
)

// sessionLimits overrides the limits of one session. A zero field stands for the
// constant, so a session built without them is limited all the same.
type sessionLimits struct {
	streams     int
	openPayload int
	queuedBytes int64
}

func (l sessionLimits) streamLimit() int {
	if l.streams > 0 {
		return l.streams
	}
	return maxStreams
}

func (l sessionLimits) openPayloadLimit() int {
	if l.openPayload > 0 {
		return l.openPayload
	}
	return maxOpenPayload
}

func (l sessionLimits) queuedBytesLimit() int64 {
	if l.queuedBytes > 0 {
		return l.queuedBytes
	}
	return maxQueuedBytesPerSession
}
