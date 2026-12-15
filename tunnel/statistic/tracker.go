package statistic

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/Miku0139oao/aster-core/common/atomic"
	"github.com/Miku0139oao/aster-core/common/buf"
	N "github.com/Miku0139oao/aster-core/common/net"
	"github.com/Miku0139oao/aster-core/common/utils"
	trafficControl "github.com/Miku0139oao/aster-core/component/trafficcontrol"
	C "github.com/Miku0139oao/aster-core/constant"

	"github.com/gofrs/uuid/v5"
)

type Tracker interface {
	ID() string
	Close() error
	Info() *TrackerInfo
	C.Connection
}

// Reporting every read and write to the traffic observer serialises the whole
// data path on state shared by the manager. Each connection instead accumulates
// its own bytes and reports once per threshold, plus a final report on close, so
// per-user totals stay exact while the shared state is touched rarely.
const principalReportThreshold = 64 << 10

type principal struct {
	inbound  string
	userID   string
	upload   atomic.Int64
	download atomic.Int64
}

func newPrincipal(metadata *C.Metadata) *principal {
	if metadata == nil || metadata.InName == "" || metadata.InUser == "" {
		return nil
	}
	return &principal{inbound: metadata.InName, userID: metadata.InUser}
}

// accumulate adds size to pending and returns the amount to report, which is
// zero until the threshold is reached.
func accumulate(pending *atomic.Int64, size int64) int64 {
	if size <= 0 {
		return 0
	}
	total := pending.Add(size)
	if total < principalReportThreshold {
		return 0
	}
	if pending.CompareAndSwap(total, 0) {
		return total
	}
	return 0
}

func (p *principal) reportUpload(manager *Manager, size int64) {
	if p == nil {
		return
	}
	if pending := accumulate(&p.upload, size); pending > 0 {
		manager.recordPrincipal(p.inbound, p.userID, pending, 0)
	}
}

func (p *principal) reportDownload(manager *Manager, size int64) {
	if p == nil {
		return
	}
	if pending := accumulate(&p.download, size); pending > 0 {
		manager.recordPrincipal(p.inbound, p.userID, 0, pending)
	}
}

// flush reports the bytes that never reached the threshold.
func (p *principal) flush(manager *Manager) {
	if p == nil {
		return
	}
	upload, download := p.upload.Swap(0), p.download.Swap(0)
	if upload > 0 || download > 0 {
		manager.recordPrincipal(p.inbound, p.userID, upload, download)
	}
}

type TrackerInfo struct {
	UUID          uuid.UUID    `json:"id"`
	Metadata      *C.Metadata  `json:"metadata"`
	UploadTotal   atomic.Int64 `json:"upload"`
	DownloadTotal atomic.Int64 `json:"download"`
	Start         time.Time    `json:"start"`
	Chain         C.Chain      `json:"chains"`
	ProviderChain C.Chain      `json:"providerChains"`
	Rule          string       `json:"rule"`
	RulePayload   string       `json:"rulePayload"`
}

// tcpControl holds traffic-control, quota-portal, and unwrap-limiter state.
// It is allocated only when a traffic session exists so the default path keeps
// a smaller live tcpTracker without a control object.
type tcpControl struct {
	session        *trafficControl.Session
	ctx            context.Context
	cancel         context.CancelFunc
	portalMu       sync.Mutex
	portalResponse []byte
	portalOffset   int
	limitedReader  io.Reader
	limitedWriter  io.Writer
}

type tcpTracker struct {
	C.Conn `json:"-"`
	*TrackerInfo
	manager   *Manager
	principal *principal
	control   *tcpControl

	pushToManager bool `json:"-"`

	// Cached UnwrapReader/UnwrapWriter results. Relay unwraps the counter layer
	// when starting a copy; a wrapper plus CountFunc slice used to be 3 allocs.
	unwrapOnce  sync.Once
	readCounts  [1]N.CountFunc
	writeCounts [1]N.CountFunc
}

func (tt *tcpTracker) ID() string {
	return tt.UUID.String()
}

func (tt *tcpTracker) Info() *TrackerInfo {
	return tt.TrackerInfo
}

func (tt *tcpTracker) pushDownloaded(download int64) {
	if download <= 0 {
		return
	}
	if tt.pushToManager {
		tt.manager.PushDownloaded(download)
		tt.principal.reportDownload(tt.manager, download)
	}
	tt.DownloadTotal.Add(download)
}

func (tt *tcpTracker) pushUploaded(upload int64) {
	if upload <= 0 {
		return
	}
	if tt.pushToManager {
		tt.manager.PushUploaded(upload)
		tt.principal.reportUpload(tt.manager, upload)
	}
	tt.UploadTotal.Add(upload)
}

func (tt *tcpTracker) countDownload(n int64) {
	if c := tt.control; c != nil {
		c.session.Record(trafficControl.Download, n)
	}
	tt.pushDownloaded(n)
}

func (tt *tcpTracker) countUpload(n int64) {
	if c := tt.control; c != nil {
		c.session.Record(trafficControl.Upload, n)
	}
	tt.pushUploaded(n)
}

func (tt *tcpTracker) ensureUnwrap() {
	tt.unwrapOnce.Do(func() {
		tt.readCounts[0] = tt.countDownload
		tt.writeCounts[0] = tt.countUpload
		c := tt.control
		if c == nil {
			return
		}
		reader := io.Reader(tt.Conn)
		writer := io.Writer(tt.Conn)
		if c.portalResponse != nil {
			reader = tt
			writer = io.Discard
		}
		c.limitedReader = &controlledReader{reader: reader, session: c.session, ctx: c.ctx}
		c.limitedWriter = &controlledWriter{writer: writer, session: c.session, ctx: c.ctx}
	})
}

func (tt *tcpTracker) Read(b []byte) (int, error) {
	c := tt.control
	if c != nil && c.portalResponse != nil {
		return tt.readPortal(b)
	}
	n, err := tt.Conn.Read(b)
	if c != nil {
		if waitErr := c.session.Wait(c.ctx, trafficControl.Download, n); waitErr != nil && err == nil {
			err = waitErr
		}
		c.session.Record(trafficControl.Download, int64(n))
	}
	tt.pushDownloaded(int64(n))
	return n, err
}

func (tt *tcpTracker) ReadBuffer(buffer *buf.Buffer) (err error) {
	c := tt.control
	if c != nil && c.portalResponse != nil {
		c.portalMu.Lock()
		defer c.portalMu.Unlock()
		if c.portalOffset >= len(c.portalResponse) {
			return io.EOF
		}
		_, err = buffer.Write(c.portalResponse[c.portalOffset:])
		c.portalOffset = len(c.portalResponse)
		return err
	}
	err = tt.Conn.ReadBuffer(buffer)
	if c != nil {
		if waitErr := c.session.Wait(c.ctx, trafficControl.Download, buffer.Len()); waitErr != nil && err == nil {
			err = waitErr
		}
		c.session.Record(trafficControl.Download, int64(buffer.Len()))
	}
	tt.pushDownloaded(int64(buffer.Len()))
	return
}

func (tt *tcpTracker) UnwrapReader() (io.Reader, []N.CountFunc) {
	tt.ensureUnwrap()
	if c := tt.control; c != nil && c.limitedReader != nil {
		return c.limitedReader, tt.readCounts[:]
	}
	return tt.Conn, tt.readCounts[:]
}

func (tt *tcpTracker) Write(b []byte) (int, error) {
	c := tt.control
	if c != nil && c.portalResponse != nil {
		return len(b), nil
	}
	if c != nil {
		if err := c.session.Wait(c.ctx, trafficControl.Upload, len(b)); err != nil {
			return 0, err
		}
		n, err := tt.Conn.Write(b)
		upload := int64(n)
		c.session.Record(trafficControl.Upload, upload)
		tt.pushUploaded(upload)
		return n, err
	}
	n, err := tt.Conn.Write(b)
	tt.pushUploaded(int64(n))
	return n, err
}

func (tt *tcpTracker) WriteBuffer(buffer *buf.Buffer) (err error) {
	c := tt.control
	if c != nil && c.portalResponse != nil {
		return nil
	}
	upload := int64(buffer.Len())
	if c != nil {
		if err = c.session.Wait(c.ctx, trafficControl.Upload, buffer.Len()); err != nil {
			return err
		}
	}
	err = tt.Conn.WriteBuffer(buffer)
	if err != nil {
		return err
	}
	if c != nil {
		c.session.Record(trafficControl.Upload, upload)
	}
	tt.pushUploaded(upload)
	return nil
}

func (tt *tcpTracker) UnwrapWriter() (io.Writer, []N.CountFunc) {
	tt.ensureUnwrap()
	if c := tt.control; c != nil && c.limitedWriter != nil {
		return c.limitedWriter, tt.writeCounts[:]
	}
	return tt.Conn, tt.writeCounts[:]
}

func (tt *tcpTracker) Close() error {
	if c := tt.control; c != nil {
		if c.cancel != nil {
			c.cancel()
		}
		c.session.Close()
	}
	tt.manager.Leave(tt)
	if tt.pushToManager {
		tt.principal.flush(tt.manager)
	}
	return tt.Conn.Close()
}

func (tt *tcpTracker) Upstream() any {
	return tt.Conn
}

func NewTCPTracker(conn C.Conn, manager *Manager, metadata *C.Metadata, rule C.Rule, uploadTotal int64, downloadTotal int64, pushToManager bool) *tcpTracker {
	metadata.RemoteDst = conn.RemoteDestination()
	// RawSrcAddr/RawDstAddr are write-only for listeners and excluded from JSON;
	// drop them so the tracker does not pin their pointees for its lifetime.
	metadata.RawSrcAddr = nil
	metadata.RawDstAddr = nil
	traffic := openTrafficSession(metadata, rule, conn.Chains())
	var control *tcpControl
	if traffic != nil {
		ctx, cancel := context.WithCancel(context.Background())
		control = &tcpControl{
			session:        traffic,
			ctx:            ctx,
			cancel:         cancel,
			portalResponse: trafficControlPortalResponse(traffic, metadata),
		}
	}

	t := &tcpTracker{
		Conn:      conn,
		manager:   manager,
		principal: newPrincipal(metadata),
		control:   control,
		TrackerInfo: &TrackerInfo{
			UUID:          utils.NewUUIDV4(),
			Start:         time.Now(),
			Metadata:      metadata,
			Chain:         conn.Chains(),
			ProviderChain: conn.ProviderChains(),
			Rule:          "",
			UploadTotal:   atomic.NewInt64(uploadTotal),
			DownloadTotal: atomic.NewInt64(downloadTotal),
		},
		pushToManager: pushToManager,
	}

	if pushToManager {
		if uploadTotal > 0 {
			manager.PushUploaded(uploadTotal)
			t.principal.reportUpload(manager, uploadTotal)
		}
		if downloadTotal > 0 {
			manager.PushDownloaded(downloadTotal)
			t.principal.reportDownload(manager, downloadTotal)
		}
	}
	traffic.Record(trafficControl.Upload, uploadTotal)
	traffic.Record(trafficControl.Download, downloadTotal)

	if rule != nil {
		t.TrackerInfo.Rule = rule.RuleType().String()
		t.TrackerInfo.RulePayload = rule.Payload()
	}

	manager.Join(t)
	return t
}

func (tt *tcpTracker) readPortal(buffer []byte) (int, error) {
	c := tt.control
	c.portalMu.Lock()
	defer c.portalMu.Unlock()
	if c.portalOffset >= len(c.portalResponse) {
		return 0, io.EOF
	}
	n := copy(buffer, c.portalResponse[c.portalOffset:])
	c.portalOffset += n
	return n, nil
}

func trafficControlPortalResponse(session *trafficControl.Session, metadata *C.Metadata) []byte {
	if metadata == nil || metadata.DstPort != 80 {
		return nil
	}
	location := session.PortalURL()
	if location == "" {
		return nil
	}
	body := "Traffic quota exceeded. Open " + location + "\n"
	return []byte(fmt.Sprintf("HTTP/1.1 302 Found\r\nLocation: %s\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\nCache-Control: no-store\r\nConnection: close\r\n\r\n%s", location, len(body), body))
}

type udpTracker struct {
	C.PacketConn `json:"-"`
	*TrackerInfo
	manager   *Manager
	principal *principal
	traffic   *trafficControl.Session

	pushToManager bool `json:"-"`
}

func (ut *udpTracker) ID() string {
	return ut.UUID.String()
}

func (ut *udpTracker) Info() *TrackerInfo {
	return ut.TrackerInfo
}

func (ut *udpTracker) pushDownloaded(download int64) {
	if download <= 0 {
		return
	}
	if ut.pushToManager {
		ut.manager.PushDownloaded(download)
		ut.principal.reportDownload(ut.manager, download)
	}
	ut.DownloadTotal.Add(download)
}

func (ut *udpTracker) pushUploaded(upload int64) {
	if upload <= 0 {
		return
	}
	if ut.pushToManager {
		ut.manager.PushUploaded(upload)
		ut.principal.reportUpload(ut.manager, upload)
	}
	ut.UploadTotal.Add(upload)
}

func (ut *udpTracker) ReadFrom(b []byte) (int, net.Addr, error) {
	if ut.traffic == nil {
		n, addr, err := ut.PacketConn.ReadFrom(b)
		ut.pushDownloaded(int64(n))
		return n, addr, err
	}
	for {
		n, addr, err := ut.PacketConn.ReadFrom(b)
		if n > 0 && !ut.traffic.AllowPacket(trafficControl.Download, n) {
			if err != nil {
				return n, addr, err
			}
			continue
		}
		download := int64(n)
		ut.traffic.Record(trafficControl.Download, download)
		ut.pushDownloaded(download)
		return n, addr, err
	}
}

func (ut *udpTracker) WaitReadFrom() (data []byte, put func(), addr net.Addr, err error) {
	if ut.traffic == nil {
		data, put, addr, err = ut.PacketConn.WaitReadFrom()
		ut.pushDownloaded(int64(len(data)))
		return
	}
	for {
		data, put, addr, err = ut.PacketConn.WaitReadFrom()
		if len(data) > 0 && !ut.traffic.AllowPacket(trafficControl.Download, len(data)) {
			if put != nil {
				put()
			}
			if err != nil {
				return nil, nil, addr, err
			}
			continue
		}
		download := int64(len(data))
		ut.traffic.Record(trafficControl.Download, download)
		ut.pushDownloaded(download)
		return
	}
}

func (ut *udpTracker) WriteTo(b []byte, addr net.Addr) (int, error) {
	if ut.traffic != nil && !ut.traffic.AllowPacket(trafficControl.Upload, len(b)) {
		return len(b), nil
	}
	n, err := ut.PacketConn.WriteTo(b, addr)
	upload := int64(n)
	if ut.traffic != nil {
		ut.traffic.Record(trafficControl.Upload, upload)
	}
	ut.pushUploaded(upload)
	return n, err
}

func (ut *udpTracker) Close() error {
	ut.traffic.Close()
	ut.manager.Leave(ut)
	if ut.pushToManager {
		ut.principal.flush(ut.manager)
	}
	return ut.PacketConn.Close()
}

func (ut *udpTracker) Upstream() any {
	return ut.PacketConn
}

func NewUDPTracker(conn C.PacketConn, manager *Manager, metadata *C.Metadata, rule C.Rule, uploadTotal int64, downloadTotal int64, pushToManager bool) *udpTracker {
	metadata.RemoteDst = conn.RemoteDestination()
	metadata.RawSrcAddr = nil
	metadata.RawDstAddr = nil
	traffic := openTrafficSession(metadata, rule, conn.Chains())

	ut := &udpTracker{
		PacketConn: conn,
		manager:    manager,
		principal:  newPrincipal(metadata),
		traffic:    traffic,
		TrackerInfo: &TrackerInfo{
			UUID:          utils.NewUUIDV4(),
			Start:         time.Now(),
			Metadata:      metadata,
			Chain:         conn.Chains(),
			ProviderChain: conn.ProviderChains(),
			Rule:          "",
			UploadTotal:   atomic.NewInt64(uploadTotal),
			DownloadTotal: atomic.NewInt64(downloadTotal),
		},
		pushToManager: pushToManager,
	}

	if pushToManager {
		if uploadTotal > 0 {
			manager.PushUploaded(uploadTotal)
			ut.principal.reportUpload(manager, uploadTotal)
		}
		if downloadTotal > 0 {
			manager.PushDownloaded(downloadTotal)
			ut.principal.reportDownload(manager, downloadTotal)
		}
	}
	traffic.Record(trafficControl.Upload, uploadTotal)
	traffic.Record(trafficControl.Download, downloadTotal)

	if rule != nil {
		ut.TrackerInfo.Rule = rule.RuleType().String()
		ut.TrackerInfo.RulePayload = rule.Payload()
	}

	manager.Join(ut)
	return ut
}

func openTrafficSession(metadata *C.Metadata, rule C.Rule, chains C.Chain) *trafficControl.Session {
	if !trafficControl.Default.Enabled() {
		return nil
	}
	return trafficControl.Default.Open(trafficFlow(metadata, rule, chains))
}

func trafficFlow(metadata *C.Metadata, rule C.Rule, chains C.Chain) trafficControl.Flow {
	// Open clones Chains if it keeps a session. Matching only reads the slice.
	flow := trafficControl.Flow{SourceIP: metadata.SrcIP, Chains: chains}
	if rule != nil {
		flow.RuleType = rule.RuleType().String()
		flow.RulePayload = rule.Payload()
		flow.RuleTarget = rule.Adapter()
	}
	return flow
}

type controlledReader struct {
	reader  io.Reader
	session *trafficControl.Session
	ctx     context.Context
}

func (r *controlledReader) Read(buffer []byte) (int, error) {
	n, err := r.reader.Read(buffer)
	if waitErr := r.session.Wait(r.ctx, trafficControl.Download, n); waitErr != nil && err == nil {
		err = waitErr
	}
	return n, err
}

type controlledWriter struct {
	writer  io.Writer
	session *trafficControl.Session
	ctx     context.Context
}

func (w *controlledWriter) Write(buffer []byte) (int, error) {
	if err := w.session.Wait(w.ctx, trafficControl.Upload, len(buffer)); err != nil {
		return 0, err
	}
	return w.writer.Write(buffer)
}
