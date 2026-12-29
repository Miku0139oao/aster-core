package hub

import (
	"sync/atomic"

	"github.com/Miku0139oao/aster-core/config"
	"github.com/Miku0139oao/aster-core/hub/executor"
	"github.com/Miku0139oao/aster-core/hub/route"
	"github.com/Miku0139oao/aster-core/log"
)

type Option func(*config.Config)

func WithExternalUI(externalUI string) Option {
	return func(cfg *config.Config) {
		cfg.Controller.ExternalUI = externalUI
	}
}

func WithExternalController(externalController string) Option {
	return func(cfg *config.Config) {
		cfg.Controller.ExternalController = externalController
	}
}

func WithExternalControllerTLS(externalControllerTLS string) Option {
	return func(cfg *config.Config) {
		cfg.Controller.ExternalControllerTLS = externalControllerTLS
	}
}

func WithExternalControllerUnix(externalControllerUnix string) Option {
	return func(cfg *config.Config) {
		cfg.Controller.ExternalControllerUnix = externalControllerUnix
	}
}

func WithExternalControllerPipe(externalControllerPipe string) Option {
	return func(cfg *config.Config) {
		cfg.Controller.ExternalControllerPipe = externalControllerPipe
	}
}

func WithExternalControllerRoutingMark(externalControllerRoutingMark int) Option {
	return func(cfg *config.Config) {
		cfg.Controller.ExternalControllerRoutingMark = externalControllerRoutingMark
	}
}

func WithSecret(secret string) Option {
	return func(cfg *config.Config) {
		cfg.Controller.Secret = secret
	}
}

// applied is set by the first ApplyConfig call of the program.
var applied atomic.Bool

// ApplyConfig dispatch configure to all parts include ExternalController
func ApplyConfig(cfg *config.Config) error {
	if applied.CompareAndSwap(false, true) {
		// Loading the providers can take minutes when a download is slow, and the
		// API is what shows the progress. The controller is not created again
		// afterwards, because that would disconnect its clients.
		log.SetLevel(cfg.General.LogLevel)
		executor.UpdateSocketOptions(cfg.General)
		applyRoute(cfg)
		return executor.ApplyConfig(cfg, true)
	}
	// The controller has to come up even when inbound management failed, otherwise
	// the failure cannot be inspected or repaired through the API.
	err := executor.ApplyConfig(cfg, true)
	applyRoute(cfg)
	return err
}

func applyRoute(cfg *config.Config) {
	route.SetUIPath(cfg.Controller.ExternalUI)
	route.ReCreateServer(&route.Config{
		Addr:           cfg.Controller.ExternalController,
		TLSAddr:        cfg.Controller.ExternalControllerTLS,
		UnixAddr:       cfg.Controller.ExternalControllerUnix,
		PipeAddr:       cfg.Controller.ExternalControllerPipe,
		RoutingMark:    cfg.Controller.ExternalControllerRoutingMark,
		Secret:         cfg.Controller.Secret,
		Certificate:    cfg.TLS.Certificate,
		PrivateKey:     cfg.TLS.PrivateKey,
		ClientAuthType: cfg.TLS.ClientAuthType,
		ClientAuthCert: cfg.TLS.ClientAuthCert,
		EchKey:         cfg.TLS.EchKey,
		DohServer:      cfg.Controller.ExternalDohServer,
		IsDebug:        cfg.General.LogLevel == log.DEBUG,
		Cors: route.Cors{
			AllowOrigins:        cfg.Controller.Cors.AllowOrigins,
			AllowPrivateNetwork: cfg.Controller.Cors.AllowPrivateNetwork,
		},
		AsterConfigured: cfg.Aster != nil,
	})
}

// Parse call at the beginning of mihomo. A configuration that could not be read
// or parsed is reported as *executor.ParseError; nothing was changed then.
func Parse(configBytes []byte, options ...Option) error {
	var cfg *config.Config
	var err error

	if len(configBytes) != 0 {
		cfg, err = executor.ParseWithBytes(configBytes)
	} else {
		cfg, err = executor.Parse()
	}

	if err != nil {
		err = &executor.ParseError{Err: err}
		executor.RecordApply(err)
		return err
	}

	// Reloads through the API do not get the options, so they are compared with
	// what the configuration itself says.
	executor.SetControllerBaseline(cfg)
	for _, option := range options {
		option(cfg)
	}

	return ApplyConfig(cfg)
}
