package session

import (
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/aster-core/transport/anytls/pipe"
)

// Stream implements net.Conn
type Stream struct {
	id uint32

	sess *Session

	pipeR         *pipe.PipeReader
	pipeW         *pipe.PipeWriter
	writeDeadline pipe.PipeDeadline

	dieOnce     sync.Once
	dieHook     func()
	died        bool
	dieHookLock sync.Mutex
	// dieErr is set once the stream dies, and is read by Read and Write from
	// whichever goroutine is using that direction.
	dieErr atomic.Pointer[error]

	reportOnce sync.Once
}

// newStream initiates a Stream struct
func newStream(id uint32, sess *Session) *Stream {
	s := new(Stream)
	s.id = id
	s.sess = sess
	s.pipeR, s.pipeW = pipe.Pipe()
	s.writeDeadline = pipe.MakePipeDeadline()
	return s
}

func (s *Stream) dieError() error {
	if err := s.dieErr.Load(); err != nil {
		return *err
	}
	return nil
}

func (s *Stream) setDieError(err error) {
	s.dieErr.Store(&err)
}

// Read implements net.Conn
func (s *Stream) Read(b []byte) (n int, err error) {
	n, err = s.pipeR.Read(b)
	if n == 0 {
		if dieErr := s.dieError(); dieErr != nil {
			err = dieErr
		}
	}
	return
}

// Write implements net.Conn
func (s *Stream) Write(b []byte) (n int, err error) {
	select {
	case <-s.writeDeadline.Wait():
		return 0, os.ErrDeadlineExceeded
	default:
	}
	if dieErr := s.dieError(); dieErr != nil {
		return 0, dieErr
	}
	n, err = s.sess.writeDataFrame(s.id, b)
	return
}

// Close implements net.Conn
func (s *Stream) Close() error {
	return s.closeWithError(io.ErrClosedPipe)
}

// setDieHook registers the hook to run once the stream dies. The hook is run
// immediately if the stream has already died, so a close racing with setup can
// never drop it. Safe to call concurrently with closeLocally/closeWithError.
func (s *Stream) setDieHook(hook func()) {
	s.dieHookLock.Lock()
	if s.died {
		s.dieHookLock.Unlock()
		hook()
		return
	}
	s.dieHook = hook
	s.dieHookLock.Unlock()
}

func (s *Stream) runDieHook() {
	s.dieHookLock.Lock()
	s.died = true
	hook := s.dieHook
	s.dieHook = nil
	s.dieHookLock.Unlock()
	if hook != nil {
		hook()
	}
}

// closeLocally only closes Stream and don't notify remote peer
func (s *Stream) closeLocally() {
	var once bool
	s.dieOnce.Do(func() {
		// A stream that dies before its SYNACK will never receive one; its
		// watcher must not later close the still-healthy session.
		s.sess.cancelSynDone(s.id)
		s.setDieError(net.ErrClosed)
		s.pipeR.Close()
		once = true
	})
	if once {
		s.runDieHook()
	}
}

func (s *Stream) closeWithError(err error) error {
	var once bool
	s.dieOnce.Do(func() {
		s.sess.cancelSynDone(s.id)
		s.setDieError(err)
		s.pipeR.Close()
		once = true
	})
	if once {
		err := s.sess.streamClosed(s.id)
		s.runDieHook()
		return err
	} else {
		return s.dieError()
	}
}

func (s *Stream) SetReadDeadline(t time.Time) error {
	return s.pipeR.SetReadDeadline(t)
}

func (s *Stream) SetWriteDeadline(t time.Time) error {
	s.writeDeadline.Set(t)
	return nil
}

func (s *Stream) SetDeadline(t time.Time) error {
	s.SetWriteDeadline(t)
	return s.SetReadDeadline(t)
}

// LocalAddr satisfies net.Conn interface
func (s *Stream) LocalAddr() net.Addr {
	if ts, ok := s.sess.conn.(interface {
		LocalAddr() net.Addr
	}); ok {
		return ts.LocalAddr()
	}
	return nil
}

// RemoteAddr satisfies net.Conn interface
func (s *Stream) RemoteAddr() net.Addr {
	if ts, ok := s.sess.conn.(interface {
		RemoteAddr() net.Addr
	}); ok {
		return ts.RemoteAddr()
	}
	return nil
}

// HandshakeFailure should be called when Server fail to create outbound proxy
func (s *Stream) HandshakeFailure(err error) error {
	var once bool
	s.reportOnce.Do(func() {
		once = true
	})
	if once && err != nil && s.sess.peerVersion.Load() >= 2 {
		f := newFrame(cmdSYNACK, s.id)
		f.data = []byte(err.Error())
		if _, err := s.sess.writeControlFrame(f); err != nil {
			return err
		}
	}
	return nil
}

// HandshakeSuccess should be called when Server success to create outbound proxy
func (s *Stream) HandshakeSuccess() error {
	var once bool
	s.reportOnce.Do(func() {
		once = true
	})
	if once && s.sess.peerVersion.Load() >= 2 {
		if _, err := s.sess.writeControlFrame(newFrame(cmdSYNACK, s.id)); err != nil {
			return err
		}
	}
	return nil
}
