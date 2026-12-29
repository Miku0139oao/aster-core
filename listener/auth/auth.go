package auth

import (
	"sync"

	"github.com/Miku0139oao/aster-core/component/auth"
)

// authStore holds the authenticator in use by listeners. Config reloads
// replace it through SetAuthenticator while connection handlers read it
// concurrently, so access is guarded by mu.
type authStore struct {
	mu            sync.RWMutex
	authenticator auth.Authenticator
}

func (a *authStore) Authenticator() auth.Authenticator {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.authenticator
}

func (a *authStore) SetAuthenticator(authenticator auth.Authenticator) {
	a.mu.Lock()
	a.authenticator = authenticator
	a.mu.Unlock()
}

func NewAuthStore(authenticator auth.Authenticator) auth.AuthStore {
	return &authStore{authenticator: authenticator}
}

var Default auth.AuthStore = NewAuthStore(nil)

type nilAuthStore struct{}

func (a *nilAuthStore) Authenticator() auth.Authenticator {
	return nil
}

func (a *nilAuthStore) SetAuthenticator(authenticator auth.Authenticator) {}

var Nil auth.AuthStore = (*nilAuthStore)(nil) // always return nil, even call SetAuthenticator() with a non-nil authenticator
