package executor

import (
	"slices"
	"strings"
	"sync"

	"github.com/Miku0139oao/aster-core/config"
	"github.com/Miku0139oao/aster-core/log"
)

// controllerSettings are the options the running controller was started with.
// They only change on startup and SIGHUP, never through the API.
type controllerSettings struct {
	controller config.Controller
	tls        config.TLS
}

var (
	controllerMu       sync.Mutex
	controllerBaseline *controllerSettings
	controllerPending  []string
)

func newControllerSettings(cfg *config.Config) *controllerSettings {
	settings := &controllerSettings{controller: *cfg.Controller, tls: *cfg.TLS}
	settings.controller.Cors.AllowOrigins = slices.Clone(cfg.Controller.Cors.AllowOrigins)
	return settings
}

// SetControllerBaseline remembers the controller settings of cfg. Call it before
// command line overrides are applied to cfg, otherwise every later reload would
// be reported as a change.
func SetControllerBaseline(cfg *config.Config) {
	settings := newControllerSettings(cfg)
	controllerMu.Lock()
	controllerBaseline = settings
	controllerPending = nil
	controllerMu.Unlock()
}

// noteControllerSettings compares cfg with the baseline and returns the names
// of the settings that differ.
func noteControllerSettings(cfg *config.Config) []string {
	settings := newControllerSettings(cfg)
	controllerMu.Lock()
	defer controllerMu.Unlock()
	if controllerBaseline == nil {
		return nil
	}
	controllerPending = controllerBaseline.diff(settings)
	return slices.Clone(controllerPending)
}

// warnControllerSettings logs which controller settings of cfg wait for a restart
// because cfg was applied through the API.
func warnControllerSettings(cfg *config.Config) {
	if names := noteControllerSettings(cfg); len(names) > 0 {
		log.Warnln("Controller settings changed but not applied, restart or send SIGHUP to use them: %s", strings.Join(names, ", "))
	}
}

// PendingControllerChanges returns the names of controller settings that the
// configuration applied last changed but that need a restart or SIGHUP to take
// effect. Values are never included.
func PendingControllerChanges() []string {
	controllerMu.Lock()
	defer controllerMu.Unlock()
	return slices.Clone(controllerPending)
}

func (s *controllerSettings) diff(other *controllerSettings) []string {
	a, b := &s.controller, &other.controller
	var names []string
	add := func(name string, changed bool) {
		if changed {
			names = append(names, name)
		}
	}
	add("secret", a.Secret != b.Secret)
	add("external-controller", a.ExternalController != b.ExternalController)
	add("external-controller-tls", a.ExternalControllerTLS != b.ExternalControllerTLS)
	add("external-controller-unix", a.ExternalControllerUnix != b.ExternalControllerUnix)
	add("external-controller-pipe", a.ExternalControllerPipe != b.ExternalControllerPipe)
	add("external-controller-routing-mark", a.ExternalControllerRoutingMark != b.ExternalControllerRoutingMark)
	// A missing origin list allows every origin, an empty one only that of the
	// controller itself. slices.Equal does not tell them apart.
	add("external-controller-cors", a.Cors.AllowPrivateNetwork != b.Cors.AllowPrivateNetwork ||
		(a.Cors.AllowOrigins == nil) != (b.Cors.AllowOrigins == nil) ||
		!slices.Equal(a.Cors.AllowOrigins, b.Cors.AllowOrigins))
	add("external-doh-server", a.ExternalDohServer != b.ExternalDohServer)
	add("external-ui", a.ExternalUI != b.ExternalUI)
	add("tls", s.tls.Certificate != other.tls.Certificate ||
		s.tls.PrivateKey != other.tls.PrivateKey ||
		s.tls.ClientAuthType != other.tls.ClientAuthType ||
		s.tls.ClientAuthCert != other.tls.ClientAuthCert ||
		s.tls.EchKey != other.tls.EchKey)
	return names
}
