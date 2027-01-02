//go:build !no_tsubasa

// Package tsubasa implements the Tsubasa v2 client: UDP and fake-TCP wire
// transports, QUIC and TLS look handshakes, carried relay sessions (via), and
// multipath/also paths.
// Wire reference: https://github.com/AFK-in-RL/tsubasa/blob/v1.310.34/PROTOCOL.md
package tsubasa

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"sync"
	"time"
)

type Config struct {
	Password   string
	Paths, MTU int
	FEC, Obfs  bool
	ObfsPrefix string
	Look       string
	LookName   string
	Transport  string
	Via        string

	once    sync.Once
	psk     []byte
	viaOnce sync.Once
	viaPSK  []byte
}

// 每次 Argon2 派生需要 64 MiB，避免并行健康检查同时为整份订阅分配内存。
var deriving = make(chan struct{}, 1)

func (cfg *Config) Dial(ctx context.Context, dial func(context.Context) (net.Conn, error)) (*Client, error) {
	if cfg.Paths < 1 || cfg.Paths > 16 {
		return nil, errors.New("tsubasa: invalid client configuration")
	}
	return cfg.dialWith(ctx, cfg.Paths, nil, func(ctx context.Context, _ string) (net.Conn, error) { return dial(ctx) })
}

// DialTargets dials one or more server addresses (the primary server followed
// by any also= addresses). Every target gets at least one path from the start.
func (cfg *Config) DialTargets(ctx context.Context, targets []string, dial func(context.Context, string) (net.Conn, error)) (*Client, error) {
	if len(targets) == 0 || cfg.Paths < 1 || cfg.Paths > 16 {
		return nil, errors.New("tsubasa: invalid client configuration")
	}
	for _, t := range targets {
		if t == "" {
			return nil, errors.New("tsubasa: empty target address")
		}
	}
	npaths := cfg.Paths
	if len(targets) > npaths {
		npaths = len(targets)
	}
	if npaths > 16 {
		return nil, errors.New("tsubasa: too many paths")
	}
	return cfg.dialWith(ctx, npaths, targets, dial)
}

func (cfg *Config) cloneOptions() *Config {
	return &Config{
		Password: cfg.Password, Paths: cfg.Paths, MTU: cfg.MTU,
		FEC: cfg.FEC, Obfs: cfg.Obfs, ObfsPrefix: cfg.ObfsPrefix,
		Look: cfg.Look, LookName: cfg.LookName, Transport: cfg.Transport, Via: cfg.Via,
	}
}

func (cfg *Config) dialWith(ctx context.Context, npaths int, targets []string, dial func(context.Context, string) (net.Conn, error)) (*Client, error) {
	if cfg.MTU < 1200 || cfg.MTU > 65507 || cfg.Password == "" {
		return nil, errors.New("tsubasa: invalid client configuration")
	}
	transport := cfg.Transport
	if transport == "" {
		transport = "udp"
	}
	switch transport {
	case "udp", "faketcp", "auto", "faketcp-auto":
	default:
		return nil, errors.New("tsubasa: invalid transport")
	}
	switch cfg.Look {
	case "":
		if cfg.LookName != "" {
			return nil, errors.New("tsubasa: look-name requires look")
		}
	case "quic":
		if cfg.Obfs {
			return nil, errors.New("tsubasa: look and obfs are mutually exclusive")
		}
		if cfg.LookName == "" {
			return nil, errors.New("tsubasa: look quic requires look-name")
		}
		if transport == "faketcp" {
			return nil, errors.New("tsubasa: look quic is for UDP")
		}
	case "tls":
		if cfg.Obfs {
			return nil, errors.New("tsubasa: look and obfs are mutually exclusive")
		}
		if cfg.LookName == "" {
			return nil, errors.New("tsubasa: look tls requires look-name")
		}
		if transport != "faketcp" && transport != "auto" && transport != "faketcp-auto" {
			return nil, errors.New("tsubasa: look tls requires fake-TCP transport")
		}
	default:
		return nil, errors.New("tsubasa: invalid look")
	}
	if (transport == "auto" || transport == "faketcp-auto") && cfg.Look != "tls" {
		// Auto is UDP first, falling back to fake-TCP when UDP does not answer.
		// Under TCP headers the QUIC look becomes the TLS look.
		udpCfg := cfg.cloneOptions()
		udpCfg.Transport = "udp"
		udpCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		c, udpErr := udpCfg.dialWith(udpCtx, npaths, targets, dial)
		cancel()
		if udpErr == nil {
			return c, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		fakeCfg := cfg.cloneOptions()
		fakeCfg.Transport = "faketcp"
		if fakeCfg.Look == "quic" {
			fakeCfg.Look = "tls"
		}
		return fakeCfg.dialWith(ctx, npaths, targets, dial)
	}
	select {
	case deriving <- struct{}{}:
		cfg.once.Do(func() { cfg.psk = derivePSK(cfg.Password) })
		<-deriving
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if cfg.Via != "" {
		select {
		case deriving <- struct{}{}:
			cfg.viaOnce.Do(func() { cfg.viaPSK = derivePSK(cfg.Via) })
			<-deriving
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	var token [4]byte
	if _, err := rand.Read(token[:]); err != nil {
		return nil, err
	}
	useFakeTCP := transport == "faketcp" || cfg.Look == "tls"
	paths := make([]net.Conn, 0, npaths)
	defer func() {
		for _, conn := range paths {
			conn.Close()
		}
	}()
	openPath := func(target string) (net.Conn, error) {
		var conn net.Conn
		var err error
		if useFakeTCP {
			if len(targets) == 0 {
				return nil, errors.New("tsubasa: fake-TCP requires a target address")
			}
			synPSK := cfg.psk
			if cfg.Via != "" {
				synPSK = cfg.viaPSK
			}
			conn, err = dialFakeTCP(ctx, target, synPSK, 8*time.Second)
		} else {
			conn, err = dial(ctx, target)
		}
		if err != nil {
			return nil, err
		}
		// 多条流共用一个套接字，尽量为突发流量留出收发空间。
		if udp, ok := conn.(interface{ SetReadBuffer(int) error }); ok {
			for size := 16 << 20; size >= 256<<10; size /= 2 {
				if udp.SetReadBuffer(size) == nil {
					break
				}
			}
		}
		// 可靠数据的在途量受 sendWindow 限制，写缓冲过大只会让数据报在慢速上行排队。
		if udp, ok := conn.(interface{ SetWriteBuffer(int) error }); ok {
			for size := 2 << 20; size >= 256<<10; size /= 2 {
				if udp.SetWriteBuffer(size) == nil {
					break
				}
			}
		}
		return conn, nil
	}
	if len(targets) <= 1 {
		target := ""
		if len(targets) == 1 {
			target = targets[0]
		}
		for len(paths) < npaths {
			conn, err := openPath(target)
			if err != nil {
				return nil, err
			}
			paths = append(paths, conn)
		}
	} else {
		// Open one path to every address first; an unreachable also= address
		// (for example IPv6 on an IPv4-only host) is skipped while the others
		// remain usable.
		var used []string
		var lastErr error
		for _, target := range targets {
			if len(paths) >= npaths {
				break
			}
			conn, err := openPath(target)
			if err != nil {
				lastErr = err
				continue
			}
			paths = append(paths, conn)
			used = append(used, target)
		}
		if len(paths) == 0 {
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, errors.New("tsubasa: no reachable server address")
		}
		for len(paths) < npaths {
			target := used[len(paths)%len(used)]
			conn, err := openPath(target)
			if err != nil {
				return nil, err
			}
			paths = append(paths, conn)
		}
	}
	if cfg.Via != "" {
		c, err := dialVia(ctx, cfg, paths, cfg.psk, cfg.viaPSK)
		if err != nil {
			return nil, err
		}
		paths = nil // dialVia now owns the outer sockets
		return c, nil
	}
	var keys *sessionKeys
	var look lookShaper
	var first, joined []net.Conn
	var err error
	if cfg.Look == "quic" {
		first, keys, err = handshakeFirstPath(ctx, paths, func(actx context.Context, conn net.Conn) (*sessionKeys, error) {
			return lookQuicHandshakeCaps(actx, conn, cfg.psk, cfg.LookName, nil, clientCaps)
		})
		if err != nil {
			return nil, err
		}
		paths = first
		joined, err = joinQuicLookPaths(ctx, paths, cfg.psk, cfg.LookName, keys.id, clientCaps)
		if err != nil {
			return nil, err
		}
		paths = joined
		look, err = newLookQuicShaper(cfg.psk, keys.id)
		if err != nil {
			return nil, err
		}
	} else if cfg.Look == "tls" {
		var tlsLook *lookTLSState
		first, keys, err = handshakeFirstPath(ctx, paths, func(actx context.Context, conn net.Conn) (k *sessionKeys, e error) {
			k, tlsLook, e = lookTLSHandshakeCaps(actx, conn, cfg.psk, cfg.LookName, nil, clientCaps)
			return k, e
		})
		if err != nil {
			return nil, err
		}
		paths = first
		joined, err = joinTLSLookPaths(ctx, paths, cfg.psk, cfg.LookName, keys.id, clientCaps)
		if err != nil {
			return nil, err
		}
		paths = joined
		look = tlsLook
	} else {
		first, keys, err = handshakeFirstPath(ctx, paths, func(actx context.Context, conn net.Conn) (*sessionKeys, error) {
			return handshake(actx, conn, cfg.psk, cfg.Obfs, cfg.ObfsPrefix)
		})
		if err != nil {
			return nil, err
		}
		paths = first
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// 会话头 12 字节、AEAD 标签 16 字节、STREAM 头 7 字节。
	c := &Client{
		paths: paths, keys: keys, look: look, token: binary.BigEndian.Uint32(token[:]),
		budget: cfg.MTU - 28 - 7, fec: cfg.FEC,
		done: make(chan struct{}), wake: make(chan struct{}), out: make(chan outgoing, 1024),
		flows: make(map[uint64]*stream), initialMax: streamWindow, connMax: connWindow,
		lastRecv: time.Now(), ackEvery: defaultAckEvery, ackDelay: defaultAckDelay,
	}
	if cfg.Obfs {
		c.budget -= 17
	}
	if look != nil {
		if cfg.Look == "tls" {
			c.budget -= 5 // TLS record header
		} else {
			c.budget -= quicDataOverheadClient
		}
	}
	if useFakeTCP {
		c.budget -= 12 // TCP+IP headers cost 12 bytes more than UDP+IP
	}
	paths = nil // 成功后由 Client 负责关闭每条路径。
	c.sender.init()
	for i := range c.paths {
		c.queue(byte(i), []byte{0x43})
	}
	go c.writeLoop()
	go c.maintenance()
	for _, conn := range c.paths {
		go c.readLoop(conn)
	}
	return c, nil
}

// lookJoinBudget bounds how long extra look paths may spend joining a session
// so a few silent addresses cannot consume the whole dial deadline.
const lookJoinBudget = 8 * time.Second

// handshakeFirstPath tries the initial handshake on each opened path until one
// answers, closing failed paths and returning only the winner and later paths.
func handshakeFirstPath(ctx context.Context, paths []net.Conn, attempt func(context.Context, net.Conn) (*sessionKeys, error)) ([]net.Conn, *sessionKeys, error) {
	var lastErr error
	for i, conn := range paths {
		keys, err := attempt(ctx, conn)
		if err == nil {
			if i == 0 {
				return paths, keys, nil
			}
			return append([]net.Conn{conn}, paths[i+1:]...), keys, nil
		}
		lastErr = err
		_ = conn.Close()
		if ctx.Err() != nil {
			for _, rest := range paths[i+1:] {
				_ = rest.Close()
			}
			return nil, nil, ctx.Err()
		}
	}
	if lastErr == nil {
		lastErr = errors.New("tsubasa: no path to handshake")
	}
	return nil, nil, lastErr
}

func joinQuicLookPaths(ctx context.Context, paths []net.Conn, psk []byte, name string, sid uint32, caps uint64) ([]net.Conn, error) {
	kept := paths[:1]
	joinCtx, cancel := context.WithTimeout(ctx, lookJoinBudget)
	defer cancel()
	for i := 1; i < len(paths); i++ {
		if joinCtx.Err() != nil {
			for _, conn := range paths[i:] {
				_ = conn.Close()
			}
			break
		}
		conn := paths[i]
		if _, err := lookQuicHandshakeCaps(joinCtx, conn, psk, name, &pathJoin{session: sid, channel: byte(len(kept))}, caps); err != nil {
			_ = conn.Close()
			if ctx.Err() != nil {
				for _, rest := range paths[i+1:] {
					_ = rest.Close()
				}
				for _, prev := range kept {
					_ = prev.Close()
				}
				return nil, ctx.Err()
			}
			continue
		}
		kept = append(kept, conn)
	}
	return kept, nil
}

func joinTLSLookPaths(ctx context.Context, paths []net.Conn, psk []byte, name string, sid uint32, caps uint64) ([]net.Conn, error) {
	kept := paths[:1]
	joinCtx, cancel := context.WithTimeout(ctx, lookJoinBudget)
	defer cancel()
	for i := 1; i < len(paths); i++ {
		if joinCtx.Err() != nil {
			for _, conn := range paths[i:] {
				_ = conn.Close()
			}
			break
		}
		conn := paths[i]
		if _, _, err := lookTLSHandshakeCaps(joinCtx, conn, psk, name, &pathJoin{session: sid, channel: byte(len(kept))}, caps); err != nil {
			_ = conn.Close()
			if ctx.Err() != nil {
				for _, rest := range paths[i+1:] {
					_ = rest.Close()
				}
				for _, prev := range kept {
					_ = prev.Close()
				}
				return nil, ctx.Err()
			}
			continue
		}
		kept = append(kept, conn)
	}
	return kept, nil
}

type outgoing struct {
	path  byte
	frame []byte
}

type lookShaper interface {
	wrapClient([]byte) ([]byte, error)
	unwrapServer([]byte) ([]byte, error)
}

type Client struct {
	paths  []net.Conn
	keys   *sessionKeys
	look   lookShaper
	token  uint32
	budget int
	fec    bool
	done   chan struct{}
	out    chan outgoing

	// 逻辑流、窗口和收发包号共享这把锁。读写套接字时不持锁。
	mu      sync.Mutex
	err     error
	wake    chan struct{}
	waiters int

	flows                          map[uint64]*stream
	retired                        map[uint64]retiredStream
	retiredOrder                   []uint64 // 按关闭先后排列，可能含已移除的流号
	lastID                         uint64
	initialMax, connMax, sent      uint64
	consumed, buffered, lastCredit uint64
	connLimitSet                   bool

	sender        sender
	receiver      receiver
	pendingAck    int
	ackSince      time.Time
	ackEvery      int
	ackDelay      time.Duration
	ackSeq        uint64
	settleAgain   int       // 到期报告剩余重发次数
	settleAt      time.Time // 下次重发时刻
	lastRecv      time.Time
	stats         [16]pathStats
	reportEvery   time.Duration
	reportVersion uint16
}

func (c *Client) Closed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

func (c *Client) Close() { c.shutdown(net.ErrClosed) }

func (c *Client) shutdown(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fail(err)
}

func (c *Client) fail(err error) {
	if c.err != nil {
		return
	}
	c.err = err
	close(c.done)
	c.notify()
	for _, conn := range c.paths {
		conn.Close()
	}
}

func (c *Client) notify() {
	if c.waiters > 0 {
		close(c.wake)
		c.wake = make(chan struct{})
	}
}

func (c *Client) wait(timeout <-chan struct{}) error {
	wake := c.wake
	c.waiters++
	c.mu.Unlock()
	var err error
	select {
	case <-wake:
	case <-timeout:
		err = os.ErrDeadlineExceeded
	case <-c.done:
	}
	c.mu.Lock()
	c.waiters--
	if c.err != nil {
		return c.err
	}
	return err
}

// waitPace 为发送节流等待 d；与 wait 相同，调用与返回时都持有 c.mu。
func (c *Client) waitPace(d time.Duration, timeout <-chan struct{}) error {
	t := time.NewTimer(d)
	defer t.Stop()
	wake := c.wake
	c.waiters++
	c.mu.Unlock()
	var err error
	select {
	case <-wake:
	case <-t.C:
	case <-timeout:
		err = os.ErrDeadlineExceeded
	case <-c.done:
	}
	c.mu.Lock()
	c.waiters--
	if c.err != nil {
		return c.err
	}
	return err
}

func (c *Client) queue(path byte, frame []byte) error {
	if c.err != nil {
		return c.err
	}
	select {
	case c.out <- outgoing{path, frame}:
	default:
		// 数据写入有背压。控制报文突发时按 UDP 丢包处理，可靠帧由发送端补发。
	}
	return c.err
}

func (c *Client) blocked() bool {
	return c.sender.full() || len(c.out) >= cap(c.out)*3/4
}

func (c *Client) emit(own []byte) error {
	if len(own) == 0 || len(own) > c.budget {
		return errors.New("tsubasa: stream packet too large")
	}
	// 只有携带流数据的包（pn 开头，首字节非 0）才计入流写节流额度；sendAck 的
	// 纯报告/回执包不经过 stream.Write 节流，计入会单方向推高 paceNext，
	// 下载时把 TLS/请求等少量写入挡在后面。
	if own[0] != 0 {
		c.sender.paceAccount(time.Now())
	}
	frame := make([]byte, 7+len(own))
	frame[0] = 0x0f
	binary.BigEndian.PutUint16(frame[1:], uint16(len(own)))
	binary.BigEndian.PutUint32(frame[3:], c.token)
	copy(frame[7:], own)
	// 流 ACK 同时带上到达进度，供服务端及时更新各条路径的拥塞窗口和发送速率。
	if own[0] == 0 && c.reportEvery > 0 {
		now := time.Now()
		sent := false
		for i := range c.paths {
			if !c.stats[i].dirty {
				continue
			}
			if !sent {
				c.queue(byte(i), c.appendReport(frame, byte(i), now))
				sent = true
			} else {
				c.tryReport(byte(i), now, true)
			}
		}
		if sent {
			return c.err
		}
	}
	return c.queue(c.sender.path(len(c.paths)), frame)
}

func (c *Client) writeLoop() {
	for {
		select {
		case <-c.done:
			return
		case p := <-c.out:
			if len(c.out) == cap(c.out)*3/4-1 {
				c.mu.Lock()
				c.notify()
				c.mu.Unlock()
			}
			packet, err := c.keys.seal(p.path, p.frame)
			if err == nil && c.look != nil {
				packet, err = c.look.wrapClient(packet)
			}
			if err == nil {
				_, err = c.paths[p.path].Write(packet)
			}
			if err != nil {
				c.shutdown(err)
				return
			}
		}
	}
}

func (c *Client) readLoop(conn net.Conn) {
	buf := make([]byte, 65535)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			c.shutdown(err)
			return
		}
		packet := buf[:n]
		if c.look != nil {
			packet, err = c.look.unwrapServer(packet)
			if err != nil {
				continue
			}
		}
		path, counter, frame, err := c.keys.open(packet)
		if err != nil || int(path) >= len(c.paths) {
			continue
		}
		c.mu.Lock()
		if c.err == nil {
			c.handle(path, counter, frame, time.Now())
		}
		c.mu.Unlock()
	}
}

// 对端可经 frameAckFrequency 指定每 1..8 个流封包、至多 5ms 内回一次 tally。
const (
	defaultAckEvery = 8
	maxAckEvery     = 8
	defaultAckDelay = 5 * time.Millisecond
	maxAckDelay     = 5 * time.Millisecond
	ackTick         = 5 * time.Millisecond
	// settleRepeats 是 settleAgain 的起始值：送出到期報告後把 settleAgain
	// 設成它，maintenance 每經過 reportGap() 補送一份並遞減到 0。
	settleRepeats = 2
)

// roundTrip 給出目前最佳的往返估計；沒有樣本時退回初始值。
func (c *Client) roundTrip() time.Duration {
	rtt := c.sender.rtt
	if rtt <= 0 {
		rtt = initialRTT
	}
	return rtt
}

// reportGap 以 roundTrip()/16 為基準回傳補送間隔，並限制在 2ms 到 20ms 之間。
func (c *Client) reportGap() time.Duration {
	gap := c.roundTrip() / 16
	switch {
	case gap < 2*time.Millisecond:
		return 2 * time.Millisecond
	case gap > 20*time.Millisecond:
		return 20 * time.Millisecond
	}
	return gap
}

func (c *Client) ackThreshold() int {
	if c.ackEvery <= 0 {
		return defaultAckEvery
	}
	return c.ackEvery
}

func (c *Client) maintenance() {
	t := time.NewTicker(ackTick)
	defer t.Stop()
	lastPing := time.Now()
	for {
		select {
		case <-c.done:
			return
		case now := <-t.C:
			c.mu.Lock()
			if c.err == nil {
				if now.Sub(c.lastRecv) > 50*time.Second || !c.retry(now) {
					c.fail(os.ErrDeadlineExceeded)
				} else {
					if c.pendingAck > 0 && now.Sub(c.ackSince) >= c.ackDelay {
						c.sendAck()
					} else if c.settleAgain > 0 && !now.Before(c.settleAt) {
						// settleAgain > 0 且已到 settleAt：再送一份回執、
						// 遞減 settleAgain，並把下次時間排到 now+reportGap()。
						c.sendAck()
						c.settleAgain--
						c.settleAt = now.Add(c.reportGap())
					} else if c.receiver.settleTick(now, c.roundTrip()) {
						// settleTick 回報有號碼被寫入 settled：主動送出一份
						// 回執，並用 settleRepeats 安排後續補送。
						c.sendAck()
						c.settleAgain, c.settleAt = settleRepeats, now.Add(c.reportGap())
					}
					for i := range c.paths {
						c.tryReport(byte(i), now, false)
					}
					if now.Sub(lastPing) >= 15*time.Second {
						for i := range c.paths {
							c.queue(byte(i), []byte{0x43})
						}
						c.send(streamFrame{kind: framePing})
						lastPing = now
					}
				}
			}
			c.mu.Unlock()
		}
	}
}

func (c *Client) sendAck() {
	report := appendStreamFrame(nil, streamFrame{kind: frameTally, tally: c.receiver.report(time.Now(), c.roundTrip())})
	c.emit(append(binary.AppendUvarint([]byte{0}, uint64(len(report))), report...))
	c.pendingAck = 0
	c.ackSince = time.Time{}
}

func (c *Client) handle(path byte, counter uint64, frame []byte, now time.Time) {
	c.lastRecv = now
	st := &c.stats[path]
	if st.packets == 0 || counter > st.highest {
		st.highest, st.arrived = counter, now
	}
	st.packets++
	st.bytes += uint64(len(frame) + 28)
	kind := frame[0] & 0x3f
	if frame[0]&0x80 != 0 {
		end := len(frame) - 2
		if end < 1 {
			return
		}
		start := end - int(binary.BigEndian.Uint16(frame[end:]))
		if start < 1 {
			return
		}
		c.fields(path, frame[start:end])
		frame = frame[:start]
	}
	if kind != 0 {
		st.dirty = true
	}
	c.tryReport(path, now, frame[0]&0x40 != 0)
	if kind != 0x0f || len(frame) < 7 || binary.BigEndian.Uint32(frame[3:]) != c.token {
		return
	}
	n := int(binary.BigEndian.Uint16(frame[1:]))
	if n > len(frame)-7 {
		return
	}
	// 分离接收缓冲区，乱序帧和待修复的条带可能跨越多次读取。
	pn, back, frames, own, err := parseStreamPacket(append([]byte(nil), frame[7:7+n]...))
	if err != nil {
		return
	}
	for len(frames) > 0 {
		switch frames[0].kind {
		case frameGone:
			c.fail(net.ErrClosed)
			return
		case frameTally:
			if c.sender.ack(frames[0].tally, now) {
				c.notify()
			}
			frames = frames[1:]
			continue
		}
		break
	}
	if pn == 0 {
		return
	}
	// 剛到的這包會觸發自己的回執，裡面已是最新結算，先前的重送排程可以取消。
	c.settleAgain = 0
	c.receiver.accept(path, pn, back, frames, own, now, c.deliver)
	if c.pendingAck == 0 {
		c.ackSince = now
	}
	c.pendingAck++
	if c.pendingAck >= c.ackThreshold() {
		c.sendAck()
	}
}

type pathStats struct {
	highest, packets, bytes uint64
	arrived, reported       time.Time
	dirty                   bool
}

// §5.2 仅回执服务端声明，不对对端改变路径、端口或地址的建议做本地配置变更。
func (c *Client) fields(path byte, b []byte) {
	var seen []byte
	for len(b) >= 2 {
		tag, n := b[0], int(b[1])
		b = b[2:]
		if n > len(b) {
			return
		}
		v := b[:n]
		b = b[n:]
		if tag < 0x10 || tag > 0x17 || n < 2 {
			continue
		}
		version := binary.BigEndian.Uint16(v)
		if tag == 0x17 && n == 6 && int16(version-c.reportVersion) > 0 {
			c.reportVersion = version
			c.reportEvery = time.Duration(binary.BigEndian.Uint32(v[2:])) * time.Microsecond
		}
		if len(seen) < 255 {
			seen = append(seen, tag, v[0], v[1])
		}
	}
	if len(seen) > 0 {
		reply := append([]byte{0x80, 2, byte(len(seen))}, seen...)
		c.queue(path, binary.BigEndian.AppendUint16(reply, uint16(len(seen)+2)))
	}
}

func (c *Client) tryReport(path byte, now time.Time, force bool) {
	s := &c.stats[path]
	if !force && (!s.dirty || c.reportEvery == 0 || now.Sub(s.reported) < c.reportEvery) {
		return
	}
	c.queue(path, c.appendReport([]byte{0}, path, now))
}

func (c *Client) appendReport(b []byte, path byte, now time.Time) []byte {
	s := &c.stats[path]
	b[0] |= 0x80
	b = append(b, 1, 37, path)
	for _, v := range []uint64{s.highest, s.packets, s.bytes, uint64(s.arrived.UnixMicro())} {
		b = binary.BigEndian.AppendUint64(b, v)
	}
	held := now.Sub(s.arrived).Microseconds()
	if held < 0 {
		held = 0
	}
	b = binary.BigEndian.AppendUint32(b, uint32(held))
	s.dirty, s.reported = false, now
	return binary.BigEndian.AppendUint16(b, 39)
}
