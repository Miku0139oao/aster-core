package sing

import (
	"context"
	"net"
	"sync"

	"github.com/Miku0139oao/aster-core/adapter/inbound"
	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/metacubex/sing/common/auth"
	"golang.org/x/exp/slices"
)

// Context keys are pointer-typed unique values rather than a string kind.
// Converting a string-kind value into context.Value's `any` parameter makes the
// compiler box it, which allocates on every lookup — and these are read once per
// UDP datagram on the TUN/sing path. metacubex/sing's own auth package uses the
// same pointer-key pattern.
type (
	additionsKey       struct{}
	inAddrKey          struct{}
	handshakeFinishKey struct{}
)

var (
	ctxKeyAdditions       = &additionsKey{}
	ctxKeyInAddr          = &inAddrKey{}
	ctxKeyHandshakeFinish = &handshakeFinishKey{}
)

func WithAdditions(ctx context.Context, additions ...inbound.Addition) context.Context {
	return context.WithValue(ctx, ctxKeyAdditions, additions)
}

func AdditionsFromContext(ctx context.Context) []inbound.Addition { return getAdditions(ctx) }

func getAdditions(ctx context.Context) (additions []inbound.Addition) {
	if v := ctx.Value(ctxKeyAdditions); v != nil {
		if a, ok := v.([]inbound.Addition); ok {
			additions = a
		}
	}
	if user, ok := auth.UserFromContext[string](ctx); ok {
		additions = slices.Clip(additions) // force the subsequent `append()` to copy the slice
		additions = append(additions, inbound.WithInUser(user))
	}
	return
}

func WithInAddr(ctx context.Context, inAddr net.Addr) context.Context {
	return context.WithValue(ctx, ctxKeyInAddr, inAddr)
}

func getInAddr(ctx context.Context) net.Addr {
	if v := ctx.Value(ctxKeyInAddr); v != nil {
		if a, ok := v.(net.Addr); ok {
			return a
		}
	}
	return nil
}

// WithHandshakeFinish returns a context carrying finish, usually the function
// returned by N.SetHandshakeDeadline. ListenerHandler calls it as soon as the
// protocol in front of it hands over an authenticated connection and before
// anything is relayed. It runs at most once per context, so streams multiplexed
// over the same connection do not touch its deadline again.
func WithHandshakeFinish(ctx context.Context, finish func()) context.Context {
	return context.WithValue(ctx, ctxKeyHandshakeFinish, sync.OnceFunc(finish))
}

// finishHandshake calls the function set by WithHandshakeFinish, if any.
func finishHandshake(ctx context.Context) {
	if finish, ok := ctx.Value(ctxKeyHandshakeFinish).(func()); ok {
		finish()
	}
}

func applyContextAdditions(ctx context.Context, metadata *C.Metadata) {
	if v := ctx.Value(ctxKeyAdditions); v != nil {
		if a, ok := v.([]inbound.Addition); ok {
			inbound.ApplyAdditions(metadata, a...)
		}
	}
	if user, ok := auth.UserFromContext[string](ctx); ok {
		metadata.InUser = user
	}
}
