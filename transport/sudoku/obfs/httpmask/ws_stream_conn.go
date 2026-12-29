package httpmask

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
)

// wsCloseFrameTimeout bounds the best-effort close frame so a full send buffer cannot block Close.
const wsCloseFrameTimeout = time.Second

type wsStreamConn struct {
	net.Conn
	state          ws.State
	reader         *wsutil.Reader
	controlHandler wsutil.FrameHandlerFunc
	// writeMu serializes whole frames: wsutil emits a frame header and payload as separate writes, and
	// control replies (Pong/Close) are written from the Read goroutine.
	writeMu sync.Mutex
}

func newWSStreamConn(conn net.Conn, state ws.State) net.Conn {
	controlHandler := wsutil.ControlFrameHandler(conn, state)
	return &wsStreamConn{
		Conn:  conn,
		state: state,
		reader: &wsutil.Reader{
			Source: conn,
			State:  state,
		},
		controlHandler: controlHandler,
	}
}

func (c *wsStreamConn) Read(b []byte) (n int, err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("websocket error: %v", v)
		}
	}()

	for {
		n, err = c.reader.Read(b)
		if errors.Is(err, io.EOF) {
			err = nil
		}
		if !errors.Is(err, wsutil.ErrNoFrameAdvance) {
			return n, err
		}

		hdr, err2 := c.reader.NextFrame()
		if err2 != nil {
			return 0, err2
		}
		if hdr.OpCode.IsControl() {
			// Read the bounded control payload before taking writeMu: the control handler streams
			// payload from its source while replying, so reading it under the lock would let a peer
			// that withholds payload bytes stall writers and Close indefinitely.
			payload := make([]byte, hdr.Length)
			if _, err := io.ReadFull(c.reader, payload); err != nil {
				return 0, err
			}
			if err := c.handleControl(hdr, payload); err != nil {
				return 0, err
			}
			continue
		}
		if hdr.OpCode&(ws.OpBinary|ws.OpText) == 0 {
			if err := c.reader.Discard(); err != nil {
				return 0, err
			}
			continue
		}
	}
}

// handleControl writes the reply for a control frame whose already-unmasked payload was read into
// memory, so writeMu is held only for the reply write.
func (c *wsStreamConn) handleControl(hdr ws.Header, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.controlHandler(hdr, bytes.NewReader(payload))
}

func (c *wsStreamConn) Write(b []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := wsutil.WriteMessage(c.Conn, c.state, ws.OpBinary, b); err != nil {
		return 0, err
	}
	return len(b), nil
}

func (c *wsStreamConn) Close() error {
	// Bound the best-effort close frame: setting the deadline first also unblocks a write already
	// stuck on a full send buffer so the lock below is released promptly.
	_ = c.Conn.SetWriteDeadline(time.Now().Add(wsCloseFrameTimeout))
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = wsutil.WriteMessage(c.Conn, c.state, ws.OpClose, ws.NewCloseFrameBody(ws.StatusNormalClosure, ""))
	return c.Conn.Close()
}
