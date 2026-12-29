package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Miku0139oao/aster-core/config"
	"github.com/Miku0139oao/aster-core/hub/executor"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeCore records what run does. Every apply takes the next of results; the
// last one also requests the termination.
type fakeCore struct {
	results    []error
	controller string
	shellErr   error
	events     []string
}

func (f *fakeCore) run(opts *options) int {
	terminate := make(chan os.Signal, 1)
	reload := make(chan os.Signal, 1)
	c := &core{
		apply: func() error {
			f.events = append(f.events, "apply")
			err := f.results[0]
			f.results = f.results[1:]
			if len(f.results) == 0 {
				terminate <- os.Interrupt
			} else {
				reload <- os.Interrupt
			}
			return err
		},
		controller: func() string { return f.controller },
		shutdown:   func() { f.events = append(f.events, "shutdown") },
		execShell: func(script string) error {
			f.events = append(f.events, script)
			return f.shellErr
		},
		signals: func() (<-chan os.Signal, <-chan os.Signal) { return terminate, reload },
	}
	return c.run(opts)
}

// addressInUse returns the error of the system for an occupied port.
func addressInUse(t *testing.T) error {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	second, err := net.Listen("tcp", listener.Addr().String())
	if err == nil {
		_ = second.Close()
	}
	require.Error(t, err)
	return err
}

func TestApplyErrorMessage(t *testing.T) {
	const applyPrefix = "Configuration is valid but could not be applied: "
	parseErr := &executor.ParseError{Err: errors.New("proxy 3: missing type")}
	denied := fmt.Errorf("start TUN: %w", &fs.PathError{Op: "open", Path: "tun", Err: fs.ErrPermission})
	occupied := fmt.Errorf("update listeners: %w", addressInUse(t))

	t.Run("invalid configuration", func(t *testing.T) {
		for _, keepRunning := range []bool{false, true} {
			exit, message := startupFailure(parseErr, keepRunning)
			assert.True(t, exit)
			assert.Equal(t, "Parse config error: proxy 3: missing type", message)
		}
	})

	t.Run("no hint", func(t *testing.T) {
		assert.Equal(t, applyPrefix+"store is locked", failureMessage(errors.New("store is locked")))
	})

	t.Run("permission", func(t *testing.T) {
		message := failureMessage(denied)
		assert.Contains(t, message, applyPrefix+denied.Error()+". Run as ")
		assert.NotContains(t, message, "in use")
	})

	t.Run("address in use", func(t *testing.T) {
		message := failureMessage(occupied)
		assert.Contains(t, message, applyPrefix)
		assert.Contains(t, message, "The address is already in use")
		assert.NotContains(t, message, "Run as ")
	})

	t.Run("several failures", func(t *testing.T) {
		message := failureMessage(errors.Join(occupied, denied))
		assert.NotContains(t, message, "\n")
		assert.Contains(t, message, "The address is already in use")
		assert.Contains(t, message, "Run as ")
	})

	t.Run("Windows socket access", func(t *testing.T) {
		message := failureMessage(fmt.Errorf("listen: %w", windowsSocketAccessDenied))
		if runtime.GOOS == "windows" {
			assert.Contains(t, message, "reserved by Windows")
		} else {
			assert.NotContains(t, message, "reserved by Windows")
		}
	})

	t.Run("exit depends on the option", func(t *testing.T) {
		exit, message := startupFailure(denied, false)
		assert.True(t, exit)
		assert.Contains(t, message, "use -keep-running")

		exit, message = startupFailure(denied, true)
		assert.False(t, exit)
		assert.Equal(t, failureMessage(denied), message)
	})
}

func TestKeepRunning(t *testing.T) {
	applyErr := errors.New("start TUN: failed")
	parseErr := &executor.ParseError{Err: errors.New("invalid YAML")}

	t.Run("exits by default", func(t *testing.T) {
		logs := captureLogs(t)
		// The reason has to be visible even when the configuration mutes the log.
		level := log.Level()
		log.SetLevel(log.SILENT)
		t.Cleanup(func() { log.SetLevel(level) })

		f := &fakeCore{results: []error{applyErr}, controller: "127.0.0.1:9090"}
		assert.Equal(t, exitFailure, f.run(&options{postUp: "up", postDown: "down"}))
		assert.Equal(t, []string{"apply", "shutdown"}, f.events)
		assert.Contains(t, logs.String(), "level=fatal")
		assert.Contains(t, logs.String(), "could not be applied: start TUN: failed")
	})

	t.Run("stays up", func(t *testing.T) {
		logs := captureLogs(t)
		f := &fakeCore{results: []error{applyErr}, controller: "127.0.0.1:9090"}
		assert.Equal(t, exitOK, f.run(&options{keepRunning: true, postUp: "up", postDown: "down"}))
		assert.Equal(t, []string{"apply", "up", "shutdown", "down"}, f.events)
		assert.Contains(t, logs.String(), "could not be applied: start TUN: failed")
		assert.Contains(t, logs.String(), "controller is configured at 127.0.0.1:9090")
	})

	t.Run("without controller", func(t *testing.T) {
		logs := captureLogs(t)
		f := &fakeCore{results: []error{applyErr}}
		assert.Equal(t, exitOK, f.run(&options{keepRunning: true}))
		assert.Contains(t, logs.String(), "Running in degraded state")
		assert.NotContains(t, logs.String(), "configured at")
	})

	t.Run("invalid configuration still exits", func(t *testing.T) {
		logs := captureLogs(t)
		f := &fakeCore{results: []error{parseErr}}
		assert.Equal(t, exitFailure, f.run(&options{keepRunning: true}))
		assert.Equal(t, []string{"apply"}, f.events)
		assert.Contains(t, logs.String(), "Parse config error: invalid YAML")
	})
}

func TestFailedReloadKeepsRunning(t *testing.T) {
	logs := captureLogs(t)
	f := &fakeCore{results: []error{
		nil,
		&executor.ParseError{Err: errors.New("invalid YAML")},
		errors.New("start TUN: failed"),
		nil,
	}}
	assert.Equal(t, exitOK, f.run(&options{}))
	assert.Equal(t, []string{"apply", "apply", "apply", "apply", "shutdown"}, f.events)
	assert.Contains(t, logs.String(), "Parse config error: invalid YAML")
	assert.Contains(t, logs.String(), "could not be applied: start TUN: failed")
	assert.NotContains(t, logs.String(), "-keep-running")
}

func TestPostUpFailureCleansUp(t *testing.T) {
	logs := captureLogs(t)
	f := &fakeCore{results: []error{nil}, shellErr: errors.New("exit status 1")}
	assert.Equal(t, exitFailure, f.run(&options{postUp: "up", postDown: "down"}))
	assert.Equal(t, []string{"apply", "up", "shutdown"}, f.events)
	assert.Contains(t, logs.String(), "post-up script error: exit status 1")
}

// steppedCore lets a test hold the steps of run and send signals meanwhile. It
// has to be created in the bubble of the test.
type steppedCore struct {
	terminate chan os.Signal
	reload    chan os.Signal
	// onApply runs within the apply with the given number, counted from 1.
	onApply func(number int)
	// onShell runs within every script.
	onShell func()

	mu      sync.Mutex
	applies int
	events  []string
}

func newSteppedCore() *steppedCore {
	return &steppedCore{
		terminate: make(chan os.Signal, 1),
		reload:    make(chan os.Signal, 1),
		onApply:   func(int) {},
		onShell:   func() {},
	}
}

func (s *steppedCore) record(event string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, event)
}

func (s *steppedCore) recorded() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.events...)
}

func (s *steppedCore) apply() error {
	s.mu.Lock()
	s.applies++
	number := s.applies
	s.events = append(s.events, "apply")
	s.mu.Unlock()

	s.onApply(number)
	s.record("applied")
	return nil
}

// start calls run in the background and returns the channel of its exit code.
func (s *steppedCore) start(opts *options) <-chan int {
	c := &core{
		apply:      s.apply,
		controller: func() string { return "" },
		shutdown:   func() { s.record("shutdown") },
		execShell: func(script string) error {
			s.record(script)
			s.onShell()
			return nil
		},
		signals: func() (<-chan os.Signal, <-chan os.Signal) {
			s.record("signals")
			return s.terminate, s.reload
		},
	}
	exit := make(chan int, 1)
	go func() { exit <- c.run(opts) }()
	return exit
}

func TestSignalsStartBeforeApply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSteppedCore()
		exit := s.start(&options{postUp: "up", postDown: "down"})
		synctest.Wait()
		assert.Equal(t, []string{"signals", "apply", "applied", "up"}, s.recorded())

		// Nothing is in progress, so that the end does not wait.
		requested := time.Now()
		s.terminate <- os.Interrupt
		assert.Equal(t, exitOK, <-exit)
		assert.Zero(t, time.Since(requested))
		assert.Equal(t, []string{"signals", "apply", "applied", "up", "shutdown", "down"}, s.recorded())
	})
}

func TestTerminateDuringFirstApply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		s := newSteppedCore()
		s.onApply = func(int) { <-release }
		exit := s.start(&options{postUp: "up", postDown: "down"})
		synctest.Wait()

		requested := time.Now()
		s.terminate <- os.Interrupt
		synctest.Wait()
		assert.Equal(t, []string{"signals", "apply"}, s.recorded())

		assert.Equal(t, exitOK, <-exit)
		assert.Equal(t, terminateGrace, time.Since(requested))
		assert.Equal(t, []string{"signals", "apply", "shutdown"}, s.recorded())
	})
}

func TestReloadDuringFirstApply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		s := newSteppedCore()
		s.onApply = func(number int) {
			if number == 1 {
				<-release
			}
		}
		exit := s.start(&options{})
		synctest.Wait()

		s.reload <- os.Interrupt
		synctest.Wait()
		assert.Equal(t, []string{"signals", "apply"}, s.recorded())

		close(release)
		synctest.Wait()
		assert.Equal(t, []string{"signals", "apply", "applied", "apply", "applied"}, s.recorded())

		s.terminate <- os.Interrupt
		assert.Equal(t, exitOK, <-exit)
		assert.Equal(t, []string{"signals", "apply", "applied", "apply", "applied", "shutdown"}, s.recorded())
	})
}

func TestTerminateDuringReload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		s := newSteppedCore()
		s.onApply = func(number int) {
			if number > 1 {
				<-release
			}
		}
		exit := s.start(&options{postDown: "down"})
		synctest.Wait()
		s.reload <- os.Interrupt
		synctest.Wait()
		assert.Equal(t, []string{"signals", "apply", "applied", "apply"}, s.recorded())

		requested := time.Now()
		s.terminate <- os.Interrupt
		assert.Equal(t, exitOK, <-exit)
		assert.Equal(t, terminateGrace, time.Since(requested))
		assert.Equal(t, []string{"signals", "apply", "applied", "apply", "shutdown", "down"}, s.recorded())
	})
}

func TestTerminateDuringPostUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		s := newSteppedCore()
		s.onShell = func() { <-release }
		exit := s.start(&options{postUp: "up", postDown: "down"})
		synctest.Wait()
		assert.Equal(t, []string{"signals", "apply", "applied", "up"}, s.recorded())

		requested := time.Now()
		s.terminate <- os.Interrupt
		assert.Equal(t, exitOK, <-exit)
		assert.Equal(t, terminateGrace, time.Since(requested))
		assert.Equal(t, []string{"signals", "apply", "applied", "up", "shutdown"}, s.recorded())
	})
}

// A request received during one step also limits the next one, which gets the
// whole grace period again.
func TestTerminateIsKeptForNextStep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		releaseApply := make(chan struct{})
		releaseShell := make(chan struct{})
		defer close(releaseShell)
		s := newSteppedCore()
		s.onApply = func(int) { <-releaseApply }
		s.onShell = func() { <-releaseShell }
		exit := s.start(&options{postUp: "up", postDown: "down"})
		synctest.Wait()

		s.terminate <- os.Interrupt
		time.Sleep(terminateGrace / 2) // the clock of the bubble
		applied := time.Now()
		close(releaseApply)

		assert.Equal(t, exitOK, <-exit)
		assert.Equal(t, terminateGrace, time.Since(applied))
		assert.Equal(t, []string{"signals", "apply", "applied", "up", "shutdown"}, s.recorded())
	})
}

// A request received during the first apply ends the program right after the
// startup, without the reload that is waiting as well.
func TestTerminateGoesBeforeReload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		s := newSteppedCore()
		s.onApply = func(int) { <-release }
		exit := s.start(&options{postUp: "up", postDown: "down"})
		synctest.Wait()

		s.reload <- os.Interrupt
		s.terminate <- os.Interrupt
		synctest.Wait()
		close(release)

		assert.Equal(t, exitOK, <-exit)
		assert.Equal(t, []string{"signals", "apply", "applied", "up", "shutdown", "down"}, s.recorded())
	})
}

func TestControllerAddresses(t *testing.T) {
	assert.Empty(t, controllerAddresses(&config.Controller{}))
	assert.Equal(t, "127.0.0.1:9090, aster.sock", controllerAddresses(&config.Controller{
		ExternalController:     "127.0.0.1:9090",
		ExternalControllerUnix: "aster.sock",
	}))
}
