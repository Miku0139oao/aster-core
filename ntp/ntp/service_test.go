package ntp

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/component/proxydialer"
	mihomoNtp "github.com/Miku0139oao/aster-core/ntp"

	M "github.com/metacubex/sing/common/metadata"
	"github.com/stretchr/testify/require"
)

const ntpEpochOffset = 2208988800 // seconds between 1900-01-01 and 1970-01-01

func toNtpTimestamp(t time.Time) uint64 {
	t = t.UTC()
	seconds := uint64(t.Unix() + ntpEpochOffset)
	fraction := (uint64(t.Nanosecond()) << 32) / 1e9
	return seconds<<32 | fraction
}

type testNTPResponse struct {
	stratum   uint8
	leap      uint8
	time      time.Time
	refTime   time.Time
	replyWait time.Duration
}

type testNTPDialer struct {
	mutex     sync.Mutex
	responses []testNTPResponse
	calls     int
}

func (d *testNTPDialer) DialContext(context.Context, string, M.Socksaddr) (net.Conn, error) {
	d.mutex.Lock()
	index := min(d.calls, len(d.responses)-1)
	d.calls++
	response := d.responses[index]
	d.mutex.Unlock()

	client, server := net.Pipe()
	go serveTestNTPResponse(server, response)
	return client, nil
}

func (d *testNTPDialer) ListenPacket(context.Context, M.Socksaddr) (net.PacketConn, error) {
	return nil, errors.New("not supported")
}

func (d *testNTPDialer) Calls() int {
	d.mutex.Lock()
	defer d.mutex.Unlock()
	return d.calls
}

func serveTestNTPResponse(conn net.Conn, response testNTPResponse) {
	defer conn.Close()
	var request [48]byte
	if _, err := io.ReadFull(conn, request[:]); err != nil {
		return
	}
	if response.replyWait > 0 {
		time.Sleep(response.replyWait)
	}
	packet := make([]byte, 48)
	packet[0] = response.leap<<6 | 4<<3 | 4 // version 4, server mode
	packet[1] = response.stratum
	copy(packet[12:16], "LOCL")
	binary.BigEndian.PutUint64(packet[16:24], toNtpTimestamp(response.refTime))
	binary.BigEndian.PutUint64(packet[32:40], toNtpTimestamp(response.time))
	binary.BigEndian.PutUint64(packet[40:48], toNtpTimestamp(response.time))
	_, _ = conn.Write(packet)
}

func resetNTPGlobals(t *testing.T) {
	t.Helper()
	previousWrite := writeSystemTime
	t.Cleanup(func() {
		globalMu.Lock()
		if globalSrv != nil {
			globalSrv.Stop()
			globalSrv = nil
		}
		mihomoNtp.SetOffset(0)
		writeSystemTime = previousWrite
		globalMu.Unlock()
	})
}

func newTestService(dialer proxydialer.SingDialer, syncSystemTime bool) *Service {
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{
		server:         M.ParseSocksaddr("127.0.0.1:123"),
		dialer:         dialer,
		ctx:            ctx,
		cancel:         cancel,
		syncSystemTime: syncSystemTime,
	}
}

func validTestResponse(serverTime time.Time) testNTPResponse {
	return testNTPResponse{
		stratum: 1,
		time:    serverTime,
		refTime: serverTime.Add(-time.Minute),
	}
}

func TestUpdateClearsOffsetAfterWritingSystemTime(t *testing.T) {
	resetNTPGlobals(t)

	target := time.Now().Add(2 * time.Hour)
	var written time.Time
	writeSystemTime = func(now time.Time) error {
		written = now
		return nil
	}

	response := validTestResponse(target)
	response.replyWait = 80 * time.Millisecond
	srv := newTestService(&testNTPDialer{responses: []testNTPResponse{response}}, true)
	globalMu.Lock()
	globalSrv = srv
	globalMu.Unlock()

	require.NoError(t, srv.update())
	require.Equal(t, time.Duration(0), mihomoNtp.GetOffset(), "offset must not stay applied after the OS clock is corrected")
	require.False(t, written.IsZero())
	// The written time must be server-aligned now (response.Time plus half
	// the round trip here), not the raw server transmit timestamp.
	require.GreaterOrEqual(t, written.Sub(target), 25*time.Millisecond)
	require.Less(t, written.Sub(target), 30*time.Second)
}

func TestUpdateKeepsOffsetWhenSystemTimeWriteFails(t *testing.T) {
	resetNTPGlobals(t)

	target := time.Now().Add(2 * time.Hour)
	writeSystemTime = func(time.Time) error {
		return errors.New("access denied")
	}

	srv := newTestService(&testNTPDialer{responses: []testNTPResponse{validTestResponse(target)}}, true)
	globalMu.Lock()
	globalSrv = srv
	globalMu.Unlock()

	require.NoError(t, srv.update())
	require.False(t, srv.syncSystemTime)
	offset := mihomoNtp.GetOffset()
	require.InDelta(t, float64(2*time.Hour), float64(offset), float64(time.Minute))
}

func TestUpdateRejectsInvalidResponses(t *testing.T) {
	resetNTPGlobals(t)

	target := time.Now().Add(2 * time.Hour)
	writeSystemTime = func(time.Time) error {
		t.Error("system time must not be written for an invalid response")
		return nil
	}

	// Stratum 0 is a kiss-of-death reply; an unsynchronized leap indicator is
	// likewise not suitable for time synchronization.
	responses := []testNTPResponse{
		{stratum: 0, time: target, refTime: target.Add(-time.Minute)},
		{stratum: 1, leap: 3, time: target, refTime: target.Add(-time.Minute)},
		{stratum: 16, time: target, refTime: target.Add(-time.Minute)},
	}
	dialer := &testNTPDialer{responses: responses}
	srv := newTestService(dialer, true)
	globalMu.Lock()
	globalSrv = srv
	globalMu.Unlock()

	err := srv.update()
	require.Error(t, err)
	require.Equal(t, 3, dialer.Calls())
	require.Equal(t, time.Duration(0), mihomoNtp.GetOffset())
}

func TestUpdateIgnoresSupersededService(t *testing.T) {
	resetNTPGlobals(t)

	target := time.Now().Add(2 * time.Hour)
	oldSrv := newTestService(&testNTPDialer{responses: []testNTPResponse{validTestResponse(target)}}, false)
	defer oldSrv.cancel()
	newSrv := newTestService(&testNTPDialer{responses: []testNTPResponse{validTestResponse(target)}}, false)
	defer newSrv.cancel()

	globalMu.Lock()
	globalSrv = newSrv
	globalMu.Unlock()

	mihomoNtp.SetOffset(30 * time.Second)
	require.NoError(t, oldSrv.update())
	require.Equal(t, 30*time.Second, mihomoNtp.GetOffset(), "a superseded service must not overwrite the current offset")
}

func TestReCreateNTPServiceClearsOffsetWhenDisabled(t *testing.T) {
	resetNTPGlobals(t)

	mihomoNtp.SetOffset(5 * time.Minute)
	ReCreateNTPService("", 0, "", nil, false)
	require.Equal(t, time.Duration(0), mihomoNtp.GetOffset())

	globalMu.Lock()
	defer globalMu.Unlock()
	require.Nil(t, globalSrv)
}
