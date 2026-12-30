package aster

import (
	"crypto/ecdh"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strings"
	"sync"

	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/listener"
	LI "github.com/Miku0139oao/aster-core/listener/inbound"
)

func (m *Manager) SubscriptionURL(userID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.config == nil {
		return "", ErrDisabled
	}
	if m.config.PublicBaseURL == "" {
		return "", nil
	}
	_, _, user := m.indexedUserLocked(userID)
	if user == nil {
		return "", ErrNotFound
	}
	address, err := m.subscriptionURLLocked(user)
	var unavailable *subscriptionUnavailableError
	if errors.As(err, &unavailable) {
		switch unavailable.reason {
		case SubscriptionUserDisabled, SubscriptionNotManaged:
			return "", ErrNotFound
		default:
			return "", nil
		}
	}
	return address, err
}

// SubscriptionLink returns the share link behind a subscription token.
// Subscription also reports the name and the usage of the user.
func (m *Manager) SubscriptionLink(token string) (string, error) {
	subscription, err := m.resolveSubscription(token)
	if err != nil {
		return "", err
	}
	return subscription.Link, nil
}

// subscriptionURLLocked returns the subscription address of user, provided that
// a share link can be built for it. It fails like subscriptionLinkLocked.
func (m *Manager) subscriptionURLLocked(user *User) (string, error) {
	if _, err := m.subscriptionLinkLocked(user); err != nil {
		return "", err
	}
	token := m.store.Subscriptions[user.ID]
	if token == "" {
		return "", ErrNotFound
	}
	baseURL, err := url.Parse(m.config.PublicBaseURL)
	if err != nil {
		return "", err
	}
	baseURL.Path = strings.TrimRight(baseURL.Path, "/") + "/sub/aster/" + token
	baseURL.RawPath = ""
	return baseURL.String(), nil
}

// subscriptionLinkLocked builds the share link of user. A reason that rules out
// a link is a *subscriptionUnavailableError, except that a listener which is not
// running is reported with the error of the listener package. unavailableReason
// understands both.
func (m *Manager) subscriptionLinkLocked(user *User) (string, error) {
	if m.config.PublicBaseURL == "" {
		return "", &subscriptionUnavailableError{reason: SubscriptionNoPublicBaseURL}
	}
	if !user.Enabled {
		return "", &subscriptionUnavailableError{reason: SubscriptionUserDisabled}
	}
	if _, managed := m.runtime.Load().managed[user.Inbound]; !managed {
		return "", &subscriptionUnavailableError{reason: SubscriptionNotManaged}
	}
	var link string
	err := listener.WithManagedInboundListener(user.Inbound, func(managed C.ManagedUserListener) error {
		var err error
		link, err = buildSubscriptionLink(m.config.PublicBaseURL, managed, user)
		return err
	})
	if err != nil {
		return "", err
	}
	return link, nil
}

// buildSubscriptionLink returns a *subscriptionUnavailableError when a share
// link cannot describe the listener.
func buildSubscriptionLink(publicBaseURL string, managed C.ManagedUserListener, user *User) (string, error) {
	publicURL, err := url.Parse(publicBaseURL)
	if err != nil || publicURL.Hostname() == "" {
		return "", fmt.Errorf("%w: invalid public base URL", ErrInvalid)
	}
	port := listenerPort(managed.Address())
	label := user.Inbound + " - " + user.Name

	switch config := managed.Config().(type) {
	case *LI.VlessOption:
		if config.ShadowTLS.Enable || config.ResTLS.Enable || config.JLSConfig.Enable {
			return "", &subscriptionUnavailableError{reason: SubscriptionUnsupportedSecurity}
		}
		if config.Decryption != "" && config.Decryption != "none" {
			// The matching client encryption key cannot be derived here.
			return "", &subscriptionUnavailableError{reason: SubscriptionUnsupportedSecurity}
		}
		if port == "" {
			port = config.Port
		}
		if port == "" {
			return "", &subscriptionUnavailableError{reason: SubscriptionNoPort}
		}
		if user.UUID == "" {
			return "", &subscriptionUnavailableError{reason: SubscriptionUnsupportedProtocol}
		}
		query := url.Values{"encryption": {"none"}}
		if err := setVLESSNetwork(query, config); err != nil {
			return "", err
		}
		if user.Flow != "" {
			query.Set("flow", user.Flow)
		}
		if err := setSecurityQuery(query, config.RealityConfig, config.Certificate != "" && config.PrivateKey != "", publicURL.Hostname()); err != nil {
			return "", err
		}
		return (&url.URL{
			Scheme:   "vless",
			User:     url.User(user.UUID),
			Host:     net.JoinHostPort(publicURL.Hostname(), port),
			RawQuery: query.Encode(),
			Fragment: label,
		}).String(), nil
	case *LI.AnyTLSOption:
		if config.ShadowTLS.Enable || config.ResTLS.Enable || config.JLSConfig.Enable {
			return "", &subscriptionUnavailableError{reason: SubscriptionUnsupportedSecurity}
		}
		if port == "" {
			port = config.Port
		}
		if port == "" {
			return "", &subscriptionUnavailableError{reason: SubscriptionNoPort}
		}
		if user.Password == "" {
			return "", &subscriptionUnavailableError{reason: SubscriptionUnsupportedProtocol}
		}
		query := url.Values{"type": {"tcp"}}
		if err := setSecurityQuery(query, config.RealityConfig, config.Certificate != "" && config.PrivateKey != "", publicURL.Hostname()); err != nil {
			return "", err
		}
		if query.Get("security") == "" {
			return "", &subscriptionUnavailableError{reason: SubscriptionUnsupportedSecurity}
		}
		return (&url.URL{
			Scheme:   "anytls",
			User:     url.User(user.Password),
			Host:     net.JoinHostPort(publicURL.Hostname(), port),
			RawQuery: query.Encode(),
			Fragment: label,
		}).String(), nil
	default:
		return "", &subscriptionUnavailableError{reason: SubscriptionUnsupportedProtocol}
	}
}

func listenerPort(addresses string) string {
	for _, address := range strings.Split(addresses, ",") {
		_, port, err := net.SplitHostPort(strings.TrimSpace(address))
		if err == nil && port != "0" {
			return port
		}
	}
	return ""
}

func setVLESSNetwork(query url.Values, config *LI.VlessOption) error {
	switch {
	case config.WsPath != "":
		query.Set("type", "ws")
		query.Set("path", config.WsPath)
	case config.GrpcServiceName != "":
		query.Set("type", "grpc")
		query.Set("serviceName", config.GrpcServiceName)
	case config.XHTTPConfig.Path != "" || config.XHTTPConfig.Host != "" || config.XHTTPConfig.Mode != "":
		if hasAdvancedXHTTPConfig(config.XHTTPConfig) {
			return &subscriptionUnavailableError{reason: SubscriptionUnsupportedProtocol}
		}
		query.Set("type", "xhttp")
		query.Set("path", config.XHTTPConfig.Path)
		if config.XHTTPConfig.Host != "" {
			query.Set("host", config.XHTTPConfig.Host)
		}
		if config.XHTTPConfig.Mode != "" {
			query.Set("mode", config.XHTTPConfig.Mode)
		}
	default:
		query.Set("type", "tcp")
	}
	return nil
}

func hasAdvancedXHTTPConfig(config LI.XHTTPConfig) bool {
	return config.XPaddingBytes != "" || config.XPaddingObfsMode || config.XPaddingKey != "" ||
		config.XPaddingHeader != "" || config.XPaddingPlacement != "" || config.XPaddingMethod != "" ||
		config.UplinkHTTPMethod != "" || config.SessionPlacement != "" || config.SessionKey != "" ||
		config.SeqPlacement != "" || config.SeqKey != "" || config.UplinkDataPlacement != "" ||
		config.UplinkDataKey != "" || config.UplinkChunkSize != "" || config.NoSSEHeader ||
		config.ScStreamUpServerSecs != "" || config.ScMaxBufferedPosts != "" || config.ScMaxEachPostBytes != ""
}

// realityPublicKeys caches the public key derived from a REALITY private key.
// Deriving it costs a scalar multiplication, and the subscription endpoint that
// needs it is unauthenticated and served while holding the manager lock.
var realityPublicKeys sync.Map

func realityPublicKey(privateKeyBase64 string) (string, error) {
	if cached, ok := realityPublicKeys.Load(privateKeyBase64); ok {
		return cached.(string), nil
	}
	privateKeyBytes, err := base64.RawURLEncoding.DecodeString(privateKeyBase64)
	if err != nil {
		return "", fmt.Errorf("decode REALITY private key: %w", err)
	}
	privateKey, err := ecdh.X25519().NewPrivateKey(privateKeyBytes)
	if err != nil {
		return "", fmt.Errorf("parse REALITY private key: %w", err)
	}
	publicKey := base64.RawURLEncoding.EncodeToString(privateKey.PublicKey().Bytes())
	realityPublicKeys.Store(privateKeyBase64, publicKey)
	return publicKey, nil
}

func setSecurityQuery(query url.Values, reality LI.RealityConfig, hasCertificate bool, defaultSNI string) error {
	if reality.PrivateKey != "" {
		publicKey, err := realityPublicKey(reality.PrivateKey)
		if err != nil {
			return err
		}
		query.Set("security", "reality")
		query.Set("fp", "chrome")
		query.Set("pbk", publicKey)
		serverNames := append([]string(nil), reality.ServerNames...)
		sort.Strings(serverNames)
		if len(serverNames) > 0 {
			query.Set("sni", serverNames[0])
		}
		shortIDs := append([]string(nil), reality.ShortID...)
		sort.Strings(shortIDs)
		if len(shortIDs) > 0 {
			query.Set("sid", shortIDs[0])
		}
		return nil
	}
	if hasCertificate {
		query.Set("security", "tls")
		query.Set("sni", defaultSNI)
	}
	return nil
}
