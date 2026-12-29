package ntp

import (
	"context"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/component/dialer"
	"github.com/Miku0139oao/aster-core/component/proxydialer"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/log"
	mihomoNtp "github.com/Miku0139oao/aster-core/ntp"

	M "github.com/metacubex/sing/common/metadata"
	"github.com/metacubex/sing/common/ntp"
)

var (
	globalSrv *Service
	globalMu  sync.Mutex
)

// writeSystemTime is a seam for tests to avoid changing the real OS clock.
var writeSystemTime = setSystemTime

type Service struct {
	server         M.Socksaddr
	dialer         proxydialer.SingDialer
	ticker         *time.Ticker
	ctx            context.Context
	cancel         context.CancelFunc
	syncSystemTime bool
}

func ReCreateNTPService(server string, interval time.Duration, dialerProxy string, tunnel C.Tunnel, syncSystemTime bool) {
	globalMu.Lock()
	defer globalMu.Unlock()
	if globalSrv != nil {
		globalSrv.Stop()
		globalSrv = nil
	}
	// Clear the offset left by the previous service synchronously. The old
	// loopUpdate goroutine may still be blocked in an in-flight poll for a
	// few seconds after Stop; it must not clear the offset of a new service.
	mihomoNtp.SetOffset(0)
	if server == "" || interval <= 0 {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	var cDialer C.Dialer = dialer.NewDialer()
	if dialerProxy != "" {
		cDialer = proxydialer.NewByName(dialerProxy, tunnel)
	}
	globalSrv = &Service{
		server:         M.ParseSocksaddr(server),
		dialer:         proxydialer.NewSingDialer(cDialer),
		ticker:         time.NewTicker(interval * time.Minute),
		ctx:            ctx,
		cancel:         cancel,
		syncSystemTime: syncSystemTime,
	}
	globalSrv.Start()
}

func (srv *Service) Start() {
	log.Infoln("NTP service start, sync system time is %t", srv.syncSystemTime)
	go srv.loopUpdate()
}

func (srv *Service) Stop() {
	log.Infoln("NTP service stop")
	srv.cancel()
}

func (srv *Service) update() error {
	var err error
	for i := 0; i < 3; i++ {
		if srv.ctx.Err() != nil {
			return nil
		}
		var response *ntp.Response
		response, err = ntp.Exchange(srv.ctx, srv.dialer, srv.server)
		if err != nil {
			if srv.ctx.Err() != nil {
				return nil
			}
			continue
		}
		if srv.ctx.Err() != nil {
			return nil
		}
		if err = response.Validate(); err != nil {
			log.Warnln("Invalid NTP response from %s: %s", srv.server, err)
			continue
		}
		offset := response.ClockOffset
		if offset > time.Duration(0) {
			log.Infoln("System clock is behind NTP time by %s", offset)
		} else if offset < time.Duration(0) {
			log.Infoln("System clock is ahead of NTP time by %s", -offset)
		}
		srv.applyOffset(offset)
		return nil
	}
	return err
}

// applyOffset installs the measured clock offset and, when configured, writes
// the corrected time to the system clock. The OS clock write and the offset
// update are serialized with ReCreateNTPService so a superseded service
// cannot overwrite the state of a newer one.
func (srv *Service) applyOffset(offset time.Duration) {
	globalMu.Lock()
	defer globalMu.Unlock()
	if globalSrv != srv || srv.ctx.Err() != nil {
		return
	}
	if srv.syncSystemTime {
		timeNow := time.Now().Add(offset)
		if syncErr := writeSystemTime(timeNow); syncErr != nil {
			log.Errorln("Write time to system: %s", syncErr)
			srv.syncSystemTime = false
		} else {
			log.Infoln("Sync system time success: %s", timeNow.Local().Format(ntp.TimeLayout))
			// The OS clock is now corrected, so ntp.Now must not add the
			// measured offset a second time.
			mihomoNtp.SetOffset(0)
			return
		}
	}
	mihomoNtp.SetOffset(offset)
}

func (srv *Service) loopUpdate() {
	defer srv.ticker.Stop()
	for {
		err := srv.update()
		if err != nil {
			log.Warnln("Sync time failed: %s", err)
		}
		select {
		case <-srv.ctx.Done():
			return
		case <-srv.ticker.C:
		}
	}
}
