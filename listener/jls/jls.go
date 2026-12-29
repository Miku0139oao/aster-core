package jls

import (
	"context"
	"net"

	N "github.com/Miku0139oao/aster-core/common/net"
	C "github.com/Miku0139oao/aster-core/constant"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/listener/inner"
	"github.com/Miku0139oao/aster-core/transport/jls"
)

type Builder struct {
	config *jls.ServerConfig
}

func New(config LC.JLSConfig, tunnel C.Tunnel) (*Builder, error) {
	users := make([]jls.User, len(config.Users))
	for i, user := range config.Users {
		users[i] = jls.User{Username: user.Username, Password: user.Password}
	}
	serverConfig, err := jls.NewServerConfig(
		config.SNI,
		config.Dest,
		users,
		config.ALPN,
		config.RateLimit,
		func(ctx context.Context, network, address string) (net.Conn, error) {
			return inner.HandleTcp(tunnel, address, config.Proxy)
		},
	)
	if err != nil {
		return nil, err
	}
	return &Builder{config: serverConfig}, nil
}

// implausibleVersion is the lowest record version that jls-tls does not take for a
// TLS client.
const implausibleVersion = 0x1000

// clientHelloRule: the server is an ordinary TLS server until it has received the
// whole ClientHello. It only relays the peer once that handshake has failed.
var clientHelloRule = N.ClientHelloRule{HeaderEndsWait: isRejectedHeader, WholeMessage: true}

// isRejectedHeader is the check that jls-tls makes in readRecordOrCCS as long as no
// TLS version has been negotiated.
func isRejectedHeader(header N.TLSRecordHeader) bool {
	return header.Type() != N.TLSRecordAlert && header.Type() != N.TLSRecordHandshake ||
		header.Version() >= implausibleVersion ||
		header.PayloadLen() > N.TLSRecordMaxPayload
}

func (b Builder) NewListener(listener net.Listener) net.Listener {
	return N.NewHandleContextListener(context.Background(), listener, func(ctx context.Context, conn net.Conn) (net.Conn, error) {
		return jls.Server(ctx, conn, b.config)
	}, nil, N.WithClientHelloRule(clientHelloRule))
}

func UserFromConn(conn net.Conn) (string, bool) {
	return jls.UserFromConn(conn)
}
