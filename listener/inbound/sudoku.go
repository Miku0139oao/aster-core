package inbound

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	C "github.com/Miku0139oao/aster-core/constant"
	LC "github.com/Miku0139oao/aster-core/listener/config"
	"github.com/Miku0139oao/aster-core/listener/sudoku"
	"github.com/Miku0139oao/aster-core/log"
	TS "github.com/Miku0139oao/aster-core/transport/sudoku"
)

type SudokuOption struct {
	BaseOption
	Key                    string                 `inbound:"key"`
	AEADMethod             string                 `inbound:"aead-method,omitempty"`
	PaddingMin             *int                   `inbound:"padding-min,omitempty"`
	PaddingMax             *int                   `inbound:"padding-max,omitempty"`
	TableType              string                 `inbound:"table-type,omitempty"` // "prefer_ascii", "prefer_entropy", or directional "up_ascii_down_entropy"/"up_entropy_down_ascii"
	HandshakeTimeoutSecond *int                   `inbound:"handshake-timeout,omitempty"`
	EnablePureDownlink     *bool                  `inbound:"enable-pure-downlink,omitempty"`
	CustomTable            string                 `inbound:"custom-table,omitempty"` // optional custom byte layout, e.g. xpxvvpvv
	CustomTables           []string               `inbound:"custom-tables,omitempty"`
	DisableHTTPMask        bool                   `inbound:"disable-http-mask,omitempty"`
	HTTPMaskMode           string                 `inbound:"http-mask-mode,omitempty"` // "legacy" (default), "stream", "poll", "auto"
	PathRoot               string                 `inbound:"path-root,omitempty"`      // optional first-level path prefix for HTTP tunnel endpoints
	Fallback               string                 `inbound:"fallback,omitempty"`
	HTTPMaskOptions        *SudokuHTTPMaskOptions `inbound:"httpmask,omitempty"`

	// mihomo private extension (not the part of standard Sudoku protocol)
	MuxOption MuxOption `inbound:"mux-option,omitempty"`
}

type SudokuHTTPMaskOptions struct {
	Disable  *bool  `inbound:"disable,omitempty"`
	Mode     string `inbound:"mode,omitempty"`
	PathRoot string `inbound:"path-root,omitempty"`
}

func (o SudokuOption) Equal(config C.InboundConfig) bool {
	return optionToString(o) == optionToString(config)
}

type Sudoku struct {
	*Base
	config     *SudokuOption
	listeners  []*sudoku.Listener
	serverConf LC.SudokuServer
	mu         sync.Mutex
}

func NewSudoku(options *SudokuOption) (*Sudoku, error) {
	if options.Key == "" {
		return nil, fmt.Errorf("sudoku inbound requires key")
	}
	base, err := NewBase(&options.BaseOption)
	if err != nil {
		return nil, err
	}

	serverConf := LC.SudokuServer{
		Enable:                 true,
		Listen:                 base.RawAddress(),
		Key:                    options.Key,
		AEADMethod:             options.AEADMethod,
		PaddingMin:             options.PaddingMin,
		PaddingMax:             options.PaddingMax,
		TableType:              options.TableType,
		HandshakeTimeoutSecond: options.HandshakeTimeoutSecond,
		EnablePureDownlink:     options.EnablePureDownlink,
		CustomTable:            options.CustomTable,
		CustomTables:           options.CustomTables,
		DisableHTTPMask:        options.DisableHTTPMask,
		HTTPMaskMode:           options.HTTPMaskMode,
		PathRoot:               strings.TrimSpace(options.PathRoot),
		Fallback:               strings.TrimSpace(options.Fallback),
	}
	if hm := options.HTTPMaskOptions; hm != nil {
		if hm.Disable != nil {
			serverConf.DisableHTTPMask = *hm.Disable
		}
		if hm.Mode != "" {
			serverConf.HTTPMaskMode = hm.Mode
		}
		if pr := strings.TrimSpace(hm.PathRoot); pr != "" {
			serverConf.PathRoot = pr
		}
	}
	serverConf.MuxOption = options.MuxOption.Build()

	// Reject invalid protocol options at startup instead of letting every client
	// handshake fail later inside the transport.
	protoConf, err := buildSudokuProtocolConfig(serverConf)
	if err != nil {
		return nil, fmt.Errorf("invalid sudoku config: %w", err)
	}
	if err := protoConf.Validate(); err != nil {
		return nil, fmt.Errorf("invalid sudoku config: %w", err)
	}

	return &Sudoku{
		Base:       base,
		config:     options,
		serverConf: serverConf,
	}, nil
}

// buildSudokuProtocolConfig mirrors the configuration assembled by the sudoku
// listener so it can be validated before any socket is bound.
func buildSudokuProtocolConfig(serverConf LC.SudokuServer) (TS.ProtocolConfig, error) {
	defaultConf := TS.DefaultConfig()
	tableType, err := TS.NormalizeTableType(serverConf.TableType)
	if err != nil {
		return TS.ProtocolConfig{}, err
	}
	tables, err := TS.NewServerTablesWithCustomPatterns(TS.ServerAEADSeed(serverConf.Key), tableType, serverConf.CustomTable, serverConf.CustomTables)
	if err != nil {
		return TS.ProtocolConfig{}, err
	}
	paddingMin, paddingMax := TS.ResolvePadding(serverConf.PaddingMin, serverConf.PaddingMax, defaultConf.PaddingMin, defaultConf.PaddingMax)
	protoConf := TS.ProtocolConfig{
		Key:                     serverConf.Key,
		AEADMethod:              defaultConf.AEADMethod,
		PaddingMin:              paddingMin,
		PaddingMax:              paddingMax,
		EnablePureDownlink:      TS.DerefBool(serverConf.EnablePureDownlink, defaultConf.EnablePureDownlink),
		HandshakeTimeoutSeconds: TS.DerefInt(serverConf.HandshakeTimeoutSecond, defaultConf.HandshakeTimeoutSeconds),
		DisableHTTPMask:         serverConf.DisableHTTPMask,
		HTTPMaskMode:            serverConf.HTTPMaskMode,
		HTTPMaskPathRoot:        strings.TrimSpace(serverConf.PathRoot),
	}
	if len(tables) == 1 {
		protoConf.Table = tables[0]
	} else {
		protoConf.Tables = tables
	}
	if serverConf.AEADMethod != "" {
		protoConf.AEADMethod = serverConf.AEADMethod
	}
	return protoConf, nil
}

// Config implements constant.InboundListener
func (s *Sudoku) Config() C.InboundConfig {
	return s.config
}

// Address implements constant.InboundListener
func (s *Sudoku) Address() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addressLocked()
}

func (s *Sudoku) addressLocked() string {
	var addrList []string
	for _, l := range s.listeners {
		addrList = append(addrList, l.Address())
	}
	return strings.Join(addrList, ",")
}

// Listen implements constant.InboundListener
func (s *Sudoku) Listen(tunnel C.Tunnel) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.serverConf.Key == "" {
		return fmt.Errorf("sudoku inbound requires key")
	}

	var errs []error
	lc := s.ListenConfig()
	listeners := make([]*sudoku.Listener, 0, len(strings.Split(s.RawAddress(), ",")))
	for _, addr := range strings.Split(s.RawAddress(), ",") {
		conf := s.serverConf
		conf.Listen = addr

		l, err := sudoku.New(conf, lc, tunnel, s.Additions()...)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		listeners = append(listeners, l)
	}
	if len(errs) > 0 {
		return errors.Join(errors.Join(errs...), closeSudokuListeners(listeners))
	}
	s.listeners = listeners

	log.Infoln("Sudoku[%s] inbound listening at: %s", s.Name(), s.addressLocked())
	return nil
}

// Close implements constant.InboundListener
func (s *Sudoku) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	listeners := s.listeners
	s.listeners = nil
	return closeSudokuListeners(listeners)
}

func closeSudokuListeners(listeners []*sudoku.Listener) error {
	var errs []error
	for _, l := range listeners {
		if err := l.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

var _ C.InboundListener = (*Sudoku)(nil)
