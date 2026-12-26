//go:build !linux && !no_tsubasa

package tsubasa

import (
	"context"
	"errors"
	"net"
	"time"
)

type fakeTCPConn struct{ net.Conn }

func dialFakeTCP(context.Context, string, []byte, time.Duration) (*fakeTCPConn, error) {
	return nil, errors.New("tsubasa: fake-TCP is supported on Linux only")
}
