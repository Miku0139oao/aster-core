package udp

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNewObfsUDPHopClientPacketConnRejectsNonPositiveHopInterval(t *testing.T) {
	for _, interval := range []time.Duration{0, -time.Second} {
		conn, err := NewObfsUDPHopClientPacketConn("127.0.0.1:1000", "443,8443", interval, nil, nil)
		require.Error(t, err)
		require.Nil(t, conn)
	}
}
