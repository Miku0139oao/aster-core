package cli

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/Miku0139oao/aster-core/common/cmd"
	"github.com/Miku0139oao/aster-core/config"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/hub"
	"github.com/Miku0139oao/aster-core/hub/executor"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/sirupsen/logrus"
)

// Winsock reports these instead of the values the syscall package compares with.
const (
	windowsSocketAccessDenied = syscall.Errno(10013) // WSAEACCES
	windowsAddressInUse       = syscall.Errno(10048) // WSAEADDRINUSE
)

// terminateGrace is how long a step in progress may still take after the request
// to terminate. A step that ends in time is handled as usual.
const terminateGrace = 2 * time.Second

// core is the running proxy core as the command line sees it.
type core struct {
	// apply reads the configuration and applies it.
	apply func() error
	// controller returns the configured addresses of the controller. It is empty
	// when there is none.
	controller func() string
	shutdown   func()
	execShell  func(script string) error
	// signals starts to deliver the requests to terminate and to reload.
	signals func() (terminate, reload <-chan os.Signal)
}

// start runs the proxy core until it is told to terminate.
func start(opts *options, stdin io.Reader) int {
	src, err := loadSource(opts, stdin)
	if err != nil {
		logFatal("Initial configuration error: " + err.Error())
		return exitFailure
	}
	if src.isFile {
		if err := config.Init(C.Path.HomeDir()); err != nil {
			logFatal("Initial configuration directory error: " + err.Error())
			return exitFailure
		}
	}

	executor.EnableGeoUpdater()

	var controller string
	overrides := append(opts.overrides(), func(cfg *config.Config) {
		controller = controllerAddresses(cfg.Controller)
	})
	c := &core{
		apply:      func() error { return hub.Parse(src.content, overrides...) },
		controller: func() string { return controller },
		shutdown:   executor.Shutdown,
		execShell: func(script string) error {
			_, err := cmd.ExecShell(script)
			return err
		},
		signals: func() (<-chan os.Signal, <-chan os.Signal) {
			terminate := make(chan os.Signal, 1)
			reload := make(chan os.Signal, 1)
			signal.Notify(terminate, syscall.SIGINT, syscall.SIGTERM)
			signal.Notify(reload, syscall.SIGHUP)
			return terminate, reload
		},
	}
	return c.run(opts)
}

// steps runs the steps of the program that may take long, one at a time, and
// watches for the request to terminate meanwhile.
type steps struct {
	terminate <-chan os.Signal
	// terminating is set once the request to terminate was received.
	terminating bool
}

// do runs step and waits until it ends. After a request to terminate it waits
// for terminateGrace at most and then leaves step behind; finished is false in
// that case.
func (s *steps) do(step func() error) (finished bool, err error) {
	done := make(chan error, 1) // step can end after do has returned
	go func() { done <- step() }()

	terminate := s.terminate
	var expired <-chan time.Time
	if s.terminating {
		terminate = nil
		expired = time.After(terminateGrace)
	}
	for {
		select {
		case err := <-done:
			return true, err
		case <-terminate:
			s.terminating = true
			terminate = nil
			expired = time.After(terminateGrace)
		case <-expired:
			return false, nil
		}
	}
}

// terminated reports whether the request to terminate was received by now.
func (s *steps) terminated() bool {
	if !s.terminating {
		select {
		case <-s.terminate:
			s.terminating = true
		default:
		}
	}
	return s.terminating
}

func (c *core) run(opts *options) int {
	// The first apply can take minutes when it has to download files. A signal
	// that arrives meanwhile must not end the program without the cleanup.
	terminate, reload := c.signals()
	s := &steps{terminate: terminate}

	finished, err := s.do(c.apply)
	if !finished {
		c.shutdown() // parts of the configuration may be in effect
		return exitOK
	}
	if err != nil {
		exit, message := startupFailure(err, opts.keepRunning)
		if exit {
			logFatal(message)
			if !isParseError(err) {
				c.shutdown() // parts of the configuration are in effect
			}
			return exitFailure
		}
		log.Errorln("%s", message)
		if address := c.controller(); address != "" {
			log.Warnln("Running in degraded state; controller is configured at %s", address)
		} else {
			log.Warnln("Running in degraded state")
		}
	}

	if opts.postUp != "" {
		finished, err := s.do(func() error { return c.execShell(opts.postUp) })
		if !finished {
			c.shutdown()
			return exitOK
		}
		if err != nil {
			logFatal("post-up script error: " + err.Error())
			c.shutdown()
			return exitFailure
		}
	}
	if opts.postDown != "" {
		defer func() {
			if err := c.execShell(opts.postDown); err != nil {
				log.Errorln("post-down script error: %s", err.Error())
			}
		}()
	}
	defer c.shutdown()

	// A request to terminate goes before a reload that is waiting as well.
	for !s.terminated() {
		select {
		case <-terminate:
			return exitOK
		case <-reload:
			finished, err := s.do(c.apply)
			if !finished {
				return exitOK
			}
			if err != nil {
				log.Errorln("%s", failureMessage(err))
			}
		}
	}
	return exitOK
}

// overrides returns the settings of the command line that replace those of the
// configuration.
func (o *options) overrides() []hub.Option {
	var overrides []hub.Option
	if o.externalUI != "" {
		overrides = append(overrides, hub.WithExternalUI(o.externalUI))
	}
	if o.externalController != "" {
		overrides = append(overrides, hub.WithExternalController(o.externalController))
	}
	if o.externalControllerTLS != "" {
		overrides = append(overrides, hub.WithExternalControllerTLS(o.externalControllerTLS))
	}
	if o.externalControllerUnix != "" {
		overrides = append(overrides, hub.WithExternalControllerUnix(o.externalControllerUnix))
	}
	if o.externalControllerPipe != "" {
		overrides = append(overrides, hub.WithExternalControllerPipe(o.externalControllerPipe))
	}
	if o.externalControllerRoutingMark != 0 {
		overrides = append(overrides, hub.WithExternalControllerRoutingMark(o.externalControllerRoutingMark))
	}
	if o.secret != "" {
		overrides = append(overrides, hub.WithSecret(o.secret))
	}
	return overrides
}

func controllerAddresses(controller *config.Controller) string {
	var addresses []string
	for _, address := range []string{
		controller.ExternalController,
		controller.ExternalControllerTLS,
		controller.ExternalControllerUnix,
		controller.ExternalControllerPipe,
	} {
		if address != "" {
			addresses = append(addresses, address)
		}
	}
	return strings.Join(addresses, ", ")
}

// startupFailure decides whether the first configuration error ends the program
// and returns the message for it. An invalid configuration always does.
func startupFailure(err error, keepRunning bool) (exit bool, message string) {
	message = failureMessage(err)
	if isParseError(err) {
		return true, message
	}
	if keepRunning {
		return false, message
	}
	return true, message + " (use -keep-running to stay up and fix it through the controller)"
}

// failureMessage describes an error of hub.Parse.
func failureMessage(err error) string {
	if isParseError(err) {
		return "Parse config error: " + err.Error()
	}
	// Independent failures are joined with line breaks.
	message := "Configuration is valid but could not be applied: " + strings.ReplaceAll(err.Error(), "\n", "; ")
	for _, hint := range applyHints(err) {
		message = strings.TrimSuffix(message, ".") + ". " + hint
	}
	return message
}

func isParseError(err error) bool {
	var parseErr *executor.ParseError
	return errors.As(err, &parseErr)
}

func applyHints(err error) []string {
	var hints []string
	if errors.Is(err, fs.ErrPermission) {
		if runtime.GOOS == "windows" {
			hints = append(hints, "Run as administrator, or disable the feature that needs it.")
		} else {
			hints = append(hints, "Run as root or grant the missing permission, or disable the feature that needs it.")
		}
	}
	if isWindowsError(err, windowsSocketAccessDenied) {
		hints = append(hints, "The port may be reserved by Windows or used by another program; run as administrator or choose another port.")
	}
	if errors.Is(err, syscall.EADDRINUSE) || isWindowsError(err, windowsAddressInUse) {
		hints = append(hints, "The address is already in use; stop the other program or choose another port.")
	}
	if errors.Is(err, syscall.EBUSY) {
		hints = append(hints, "The device is already in use; stop the other program that uses it.")
	}
	return hints
}

// isWindowsError compares with a code that has another meaning on other systems.
func isWindowsError(err error, code syscall.Errno) bool {
	return runtime.GOOS == "windows" && errors.Is(err, code)
}

// logFatal prints the reason why the program ends. Unlike log.Errorln it does
// not depend on the configured log level, and unlike log.Fatalln it returns, so
// that the caller can still clean up.
func logFatal(message string) {
	logrus.StandardLogger().Logf(logrus.FatalLevel, "%s", message)
}
