package auth

import (
	"sync"
	"testing"

	compauth "github.com/Miku0139oao/aster-core/component/auth"

	"github.com/stretchr/testify/require"
)

func TestAuthStoreConcurrentReadWrite(t *testing.T) {
	store := NewAuthStore(nil)
	authenticator := compauth.NewAuthenticator([]compauth.AuthUser{{User: "alice", Pass: "secret"}})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 1000; i++ {
			store.SetAuthenticator(authenticator)
			store.SetAuthenticator(nil)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 1000; i++ {
			if current := store.Authenticator(); current != nil && current != authenticator {
				t.Errorf("unexpected authenticator %v", current)
			}
		}
	}()
	wg.Wait()

	require.Nil(t, store.Authenticator())
	store.SetAuthenticator(authenticator)
	require.Same(t, authenticator, store.Authenticator())
	store.SetAuthenticator(nil)
	require.Nil(t, store.Authenticator())
}
