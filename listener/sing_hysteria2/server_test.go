package sing_hysteria2

import (
	"testing"
	"time"

	LC "github.com/Miku0139oao/aster-core/listener/config"

	"github.com/stretchr/testify/require"
)

func TestNewQUICConfigMaxIdleTimeout(t *testing.T) {
	quicConfig := newQUICConfig(LC.Hysteria2Server{})
	require.Zero(t, quicConfig.MaxIdleTimeout)

	quicConfig = newQUICConfig(LC.Hysteria2Server{MaxIdleTime: 15000})
	require.Equal(t, 15*time.Second, quicConfig.MaxIdleTimeout)

	quicConfig = newQUICConfig(LC.Hysteria2Server{MaxIdleTime: 300000})
	require.Equal(t, 5*time.Minute, quicConfig.MaxIdleTimeout)
}
