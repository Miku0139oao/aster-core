package aster

import (
	"crypto/subtle"
	"errors"

	"github.com/Miku0139oao/aster-core/listener"
)

// SubscriptionUnavailableReason is a stable code explaining why a user has no
// subscription address. It is only shown to authenticated administrators.
type SubscriptionUnavailableReason string

const (
	// SubscriptionNoPublicBaseURL means aster.public-base-url is not configured.
	SubscriptionNoPublicBaseURL SubscriptionUnavailableReason = "no_public_base_url"
	// SubscriptionUserDisabled means the user exists but is disabled.
	SubscriptionUserDisabled SubscriptionUnavailableReason = "user_disabled"
	// SubscriptionNotManaged means the listener of the user is not running or is
	// not managed by Aster.
	SubscriptionNotManaged SubscriptionUnavailableReason = "not_managed"
	// SubscriptionUnsupportedProtocol means a share link cannot express the
	// protocol or transport of the listener.
	SubscriptionUnsupportedProtocol SubscriptionUnavailableReason = "unsupported_protocol"
	// SubscriptionUnsupportedSecurity means a share link cannot express the
	// security layer of the listener.
	SubscriptionUnsupportedSecurity SubscriptionUnavailableReason = "unsupported_security"
	// SubscriptionNoPort means the listener has no usable port.
	SubscriptionNoPort SubscriptionUnavailableReason = "no_port"
)

// SubscriptionStatus holds either the subscription address of a user or the
// reason why there is none.
type SubscriptionStatus struct {
	URL         string
	Unavailable SubscriptionUnavailableReason
}

// Subscription is the content served to the holder of a subscription token.
type Subscription struct {
	// Link is the share link of the user.
	Link string
	// Name is the user name.
	Name string
	// UploadBytes and DownloadBytes are the current usage, including traffic
	// that has not been persisted yet.
	UploadBytes   int64
	DownloadBytes int64
}

// subscriptionUnavailableError reports that a user has no share link. It matches
// ErrNotFound, so callers that do not ask for the reason treat the link as
// missing.
type subscriptionUnavailableError struct {
	reason SubscriptionUnavailableReason
}

func (e *subscriptionUnavailableError) Error() string {
	return "aster subscription is unavailable: " + string(e.reason)
}

func (e *subscriptionUnavailableError) Unwrap() error {
	return ErrNotFound
}

// unavailableReason returns the reason err carries, or an empty string when err
// is nil or an internal failure.
func unavailableReason(err error) SubscriptionUnavailableReason {
	var unavailable *subscriptionUnavailableError
	switch {
	case errors.As(err, &unavailable):
		return unavailable.reason
	case errors.Is(err, listener.ErrInboundListenerNotFound), errors.Is(err, listener.ErrInboundListenerNotManaged):
		return SubscriptionNotManaged
	default:
		return ""
	}
}

// SubscriptionStatus returns the subscription address of a user. Exactly one of
// URL and Unavailable is set when the error is nil. An unknown user is
// ErrNotFound and a disabled manager is ErrDisabled.
func (m *Manager) SubscriptionStatus(userID string) (SubscriptionStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.config == nil {
		return SubscriptionStatus{}, ErrDisabled
	}
	_, _, user := m.indexedUserLocked(userID)
	if user == nil {
		return SubscriptionStatus{}, ErrNotFound
	}
	address, err := m.subscriptionURLLocked(user)
	if reason := unavailableReason(err); reason != "" {
		return SubscriptionStatus{Unavailable: reason}, nil
	}
	if err != nil {
		return SubscriptionStatus{}, err
	}
	return SubscriptionStatus{URL: address}, nil
}

// Subscription resolves a subscription token. Every reason that prevents
// serving the token matches ErrNotFound, so callers cannot tell them apart. Any
// other error is an internal failure that belongs in the log.
func (m *Manager) Subscription(token string) (Subscription, error) {
	subscription, err := m.resolveSubscription(token)
	if reason := unavailableReason(err); reason != "" {
		return Subscription{}, &subscriptionUnavailableError{reason: reason}
	}
	return subscription, err
}

func (m *Manager) resolveSubscription(token string) (Subscription, error) {
	userID, exists := m.runtime.Load().subscriptions[token]
	if !exists || token == "" {
		return Subscription{}, ErrNotFound
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.config == nil {
		return Subscription{}, ErrNotFound
	}
	// The token may have been replaced since the lookup above.
	if current := m.store.Subscriptions[userID]; subtle.ConstantTimeCompare([]byte(current), []byte(token)) != 1 {
		return Subscription{}, ErrNotFound
	}
	_, _, user := m.indexedUserLocked(userID)
	if user == nil {
		return Subscription{}, ErrNotFound
	}
	link, err := m.subscriptionLinkLocked(user)
	if err != nil {
		return Subscription{}, err
	}
	// The stored counters are only as recent as the last flush.
	current := *user
	m.syncUserTrafficLocked(&current)
	return Subscription{
		Link: link, Name: current.Name,
		UploadBytes: current.UploadBytes, DownloadBytes: current.DownloadBytes,
	}, nil
}
