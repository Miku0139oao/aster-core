package restls

import (
	"context"
	"net"
	"runtime/debug"

	N "github.com/Miku0139oao/aster-core/common/net"
	C "github.com/Miku0139oao/aster-core/constant"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/listener/inner"
	"github.com/Miku0139oao/aster-core/log"
	"github.com/Miku0139oao/aster-core/transport/restls"
)

type Builder struct {
	config *restls.ServerConfig
}

func New(config LC.ResTLS, tunnel C.Tunnel) *Builder {
	return &Builder{config: &restls.ServerConfig{
		ServerHostname: config.Dest,
		Password:       config.Password,
		RestlsScript:   config.RestlsScript,
		MinRecordLen:   config.MinRecordLen,
		RateLimit:      config.RateLimit,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			return inner.HandleTcp(tunnel, address, config.Proxy)
		},
	}}
}

const (
	versionSSL30 = 0x0300
	versionTLS13 = 0x0304
)

// clientHelloRule: the server reads one complete record of any type and relays the
// peer right away if the header is not valid.
var clientHelloRule = N.ClientHelloRule{HeaderEndsWait: isInvalidHeader}

// isInvalidHeader is the check that restls-client-go makes in readTLSRecord.
func isInvalidHeader(header N.TLSRecordHeader) bool {
	return header.Type() < N.TLSRecordChangeCipherSpec || header.Type() > N.TLSRecordApplicationData ||
		header.Version() < versionSSL30 || header.Version() > versionTLS13 ||
		header.PayloadLen() > N.TLSRecordMaxPayload
}

func (b Builder) NewListener(listener net.Listener) net.Listener {
	return N.NewHandleContextListener(context.Background(), listener, func(ctx context.Context, conn net.Conn) (net.Conn, error) {
		return restls.Server(ctx, conn, b.config)
	}, func(a any) {
		stack := debug.Stack()
		log.Errorln("restls server panic: %s\n%s", a, stack)
	}, N.WithClientHelloRule(clientHelloRule))
}
