package openvpn

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// maxTLSControlBuffer bounds the TLS control plaintext that is held while
	// waiting for a message to become complete.
	maxTLSControlBuffer = 16 * 1024

	// maxPushReplyTotal bounds all control plaintext that is read while waiting
	// for the complete PUSH_REPLY, which may arrive in any number of segments.
	maxPushReplyTotal = 1 << 20

	// authPendingMaxTimeout caps the timeout of AUTH_PENDING. OpenVPN uses
	// max(reneg-sec/2, hand-window), which is 30 minutes by default.
	authPendingMaxTimeout = 30 * time.Minute

	// maxControlReasonLength bounds server text that is copied into errors.
	maxControlReasonLength = 256
)

var (
	// errAuthFailed is returned when the server sends AUTH_FAILED.
	errAuthFailed = errors.New("openvpn authentication failed")

	// errControlTerminated is returned when the server sends RESTART, HALT or
	// EXIT.
	errControlTerminated = errors.New("openvpn server terminated the control session")
)

// appendTLSControl appends data to buf within maxTLSControlBuffer.
func appendTLSControl(buf, data []byte) ([]byte, error) {
	if len(data) > maxTLSControlBuffer-len(buf) {
		return nil, fmt.Errorf("openvpn TLS control buffer exceeds %d bytes", maxTLSControlBuffer)
	}
	return append(buf, data...), nil
}

// consumeControlMessages parses every complete NUL-terminated control message
// in buf. rest is the incomplete tail, which aliases buf.
//
// reply merges the PUSH_REPLY segments and AUTH_PENDING seen in this call; it
// is nil when there were none. complete reports that the final PUSH_REPLY
// segment was among them. The caller keeps an incomplete reply and merges it
// into the next one with mergePushReply.
//
// AUTH_FAILED, RESTART, HALT, EXIT and a malformed PUSH_REPLY are errors, no
// matter where in buf they are. Other messages are informational and skipped.
func consumeControlMessages(buf []byte) (reply *PushReply, rest []byte, complete bool, err error) {
	for {
		end := bytes.IndexByte(buf, 0)
		if end < 0 {
			return reply, buf, complete, nil
		}
		message := string(buf[:end])
		buf = buf[end+1:]
		switch {
		case strings.HasPrefix(message, "AUTH_FAILED"):
			return nil, buf, false, fmt.Errorf("%w: %s", errAuthFailed, controlReason(message))
		case strings.HasPrefix(message, "RESTART"),
			strings.HasPrefix(message, "HALT"),
			strings.HasPrefix(message, "EXIT"):
			return nil, buf, false, fmt.Errorf("%w: %s", errControlTerminated, controlReason(message))
		case strings.HasPrefix(message, "AUTH_PENDING"):
			reply = mergePushReply(reply, parseAuthPending(message))
		case strings.HasPrefix(message, "PUSH_REPLY"):
			segment, err := parsePushReplyInner(message)
			if err != nil {
				return nil, buf, false, fmt.Errorf("invalid openvpn push reply: %w", err)
			}
			complete = segment.PushContinuation != 2
			reply = mergePushReply(reply, segment)
		}
	}
}

// controlReason quotes a server message for use in an error.
func controlReason(message string) string {
	message = strings.TrimSpace(message)
	if len(message) > maxControlReasonLength {
		message = message[:maxControlReasonLength]
	}
	return strconv.Quote(message)
}

// parseAuthPending parses AUTH_PENDING[,timeout N]. Without a usable timeout it
// falls back to authDeferredExpire.
func parseAuthPending(message string) *PushReply {
	reply := &PushReply{
		PeerID:             PeerIDUnset,
		AuthPending:        true,
		AuthPendingTimeout: authDeferredExpire,
	}
	for _, option := range strings.Split(strings.TrimPrefix(message, "AUTH_PENDING"), ",") {
		fields := strings.Fields(option)
		if len(fields) != 2 || fields[0] != "timeout" {
			continue
		}
		seconds, err := strconv.ParseUint(fields[1], 10, 64)
		switch {
		case errors.Is(err, strconv.ErrRange) || err == nil && seconds > uint64(authPendingMaxTimeout/time.Second):
			reply.AuthPendingTimeout = authPendingMaxTimeout
		case err == nil:
			reply.AuthPendingTimeout = time.Duration(seconds) * time.Second
		}
	}
	return reply
}

// mergePushReply applies next on top of prev and returns the result, reusing
// next. Either may be nil. Repeatable options keep their arrival order; single
// options keep the older value when next does not carry them.
func mergePushReply(prev, next *PushReply) *PushReply {
	if next == nil {
		return prev
	}
	if prev == nil {
		return next
	}
	next.Prefixes = appendUnique(prev.Prefixes, next.Prefixes)
	next.Routes = appendUnique(prev.Routes, next.Routes)
	next.DNS = appendUnique(prev.DNS, next.DNS)
	next.DataCiphers = appendUnique(prev.DataCiphers, next.DataCiphers)
	if next.PeerID == PeerIDUnset {
		next.PeerID = prev.PeerID
	}
	if next.Cipher == "" {
		next.Cipher = prev.Cipher
	}
	if next.AuthTokenUser == "" {
		next.AuthTokenUser = prev.AuthTokenUser
	}
	if next.AuthTokenPass == "" {
		next.AuthTokenPass = prev.AuthTokenPass
	}
	next.Redirect = next.Redirect || prev.Redirect
	next.BlockIPv6 = next.BlockIPv6 || prev.BlockIPv6
	if !next.AuthPending {
		next.AuthPending = prev.AuthPending
		next.AuthPendingTimeout = prev.AuthPendingTimeout
	}
	if !next.HasPushReply {
		next.Raw = prev.Raw
		next.PushContinuation = prev.PushContinuation
		next.HasPushReply = prev.HasPushReply
	}
	return next
}

func appendUnique[T comparable](prev, next []T) []T {
	if len(prev) == 0 {
		return next
	}
	out := slices.Clone(prev)
	for _, item := range next {
		if !slices.Contains(out, item) {
			out = append(out, item)
		}
	}
	return out
}
