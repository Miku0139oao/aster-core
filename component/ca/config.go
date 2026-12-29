package ca

import (
	"crypto/x509"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/Miku0139oao/aster-core/common/once"
	"github.com/Miku0139oao/aster-core/ntp"

	"github.com/metacubex/tls"
)

var (
	// globalCertPool is published only after it is fully built, and a published
	// pool is never mutated again: readers verify against it without holding
	// mutex, so certificate reloads must build a new pool and swap it in.
	globalCertPool atomic.Pointer[x509.CertPool]
	// extraCertPool holds the custom certificates currently applied on top of
	// the base roots. Guarded by mutex.
	extraCertPool []string
	// lastCertificates and lastCertPool are the most recent list and pool built
	// by ReplaceCertificates. They outlive a rollback, so a list that is applied
	// after it was parsed is published with the same pool. Guarded by mutex.
	lastCertificates []string
	lastCertPool     *x509.CertPool
	mutex            sync.Mutex
	errNotMatch      = errors.New("certificate fingerprints do not match")
)

//go:embed ca-certificates.crt
var _CaCertificates []byte

var (
	DisableEmbedCa, _  = strconv.ParseBool(os.Getenv("DISABLE_EMBED_CA"))
	DisableSystemCa, _ = strconv.ParseBool(os.Getenv("DISABLE_SYSTEM_CA"))
)

// appendCertificate adds a PEM or DER encoded certificate to pool and reports
// whether it could be parsed.
func appendCertificate(pool *x509.CertPool, certificate string) bool {
	if pool.AppendCertsFromPEM([]byte(certificate)) {
		return true
	} else if cert, err := x509.ParseCertificate([]byte(certificate)); err == nil {
		pool.AddCert(cert)
		return true
	}
	return false
}

// newBaseCertPool builds a pool with the system and embedded roots only.
func newBaseCertPool() *x509.CertPool {
	var pool *x509.CertPool
	var err error
	if DisableSystemCa {
		pool = x509.NewCertPool()
	} else {
		pool, err = x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
	}
	if !DisableEmbedCa {
		pool.AppendCertsFromPEM(_CaCertificates)
	}
	return pool
}

// buildCertPool builds a fresh pool from the base roots plus the given custom
// certificates. Callers must publish the result without mutating it later.
func buildCertPool(certificates []string) *x509.CertPool {
	pool := newBaseCertPool()
	for _, certificate := range certificates {
		appendCertificate(pool, certificate)
	}
	return pool
}

// AddCertificate publishes a new pool that contains the custom certificates
// added so far plus certificate. The previously published pool is left intact
// so in-flight verifications can keep using it safely.
func AddCertificate(certificate string) error {
	if certificate == "" {
		return fmt.Errorf("certificate is empty")
	}

	mutex.Lock()
	defer mutex.Unlock()

	pool := newBaseCertPool()
	for _, extra := range extraCertPool {
		appendCertificate(pool, extra)
	}
	if !appendCertificate(pool, certificate) {
		return fmt.Errorf("add certificate failed")
	}
	extraCertPool = append(extraCertPool, certificate)
	globalCertPool.Store(pool)
	return nil
}

// SetTrustCertificates replaces every previously added custom certificate with
// certificates and publishes a freshly built pool in a single step, so readers
// never observe a pool that is still being populated.
func SetTrustCertificates(certificates []string) error {
	mutex.Lock()
	defer mutex.Unlock()

	pool := newBaseCertPool()
	extra := make([]string, 0, len(certificates))
	for _, certificate := range certificates {
		if certificate == "" {
			return fmt.Errorf("certificate is empty")
		}
		if !appendCertificate(pool, certificate) {
			return fmt.Errorf("add certificate failed")
		}
		extra = append(extra, certificate)
	}
	extraCertPool = extra
	globalCertPool.Store(pool)
	return nil
}

// ReplaceCertificates makes certs the complete list of custom certificates and
// publishes the resulting pool once, so readers never see a partly built one.
// Certificates that cannot be parsed are skipped and reported in errs. Pools are
// compared by address when a proxy provider is reused, so an unchanged list
// keeps the published pool, and a list that is applied after it was parsed gets
// the pool built for the parse. rollback puts the previous list and pool back;
// it is never nil and calling it twice has no further effect.
func ReplaceCertificates(certs []string) (errs []error, rollback func()) {
	valid := make([]string, 0, len(certs))
	for i, certificate := range certs {
		// The content is left out of the errors because they end up in the log.
		if certificate == "" {
			errs = append(errs, fmt.Errorf("custom certificate #%d is empty", i+1))
			continue
		}
		if !appendCertificate(x509.NewCertPool(), certificate) {
			errs = append(errs, fmt.Errorf("custom certificate #%d is not a valid PEM or DER certificate", i+1))
			continue
		}
		valid = append(valid, certificate)
	}
	// AddCertificate appends to the current list. Clipping the lists kept here
	// makes it copy them instead of writing into a shared backing array.
	valid = slices.Clip(valid)

	mutex.Lock()
	defer mutex.Unlock()

	previousCertificates := slices.Clip(extraCertPool)
	previousPool := globalCertPool.Load()
	if previousPool == nil {
		previousPool = buildCertPool(previousCertificates)
		globalCertPool.Store(previousPool)
	}

	if !slices.Equal(valid, previousCertificates) {
		if lastCertPool == nil || !slices.Equal(valid, lastCertificates) {
			lastCertPool = buildCertPool(valid)
			lastCertificates = valid
		}
		extraCertPool = lastCertificates
		globalCertPool.Store(lastCertPool)
	}

	rolledBack := false
	return errs, func() {
		mutex.Lock()
		defer mutex.Unlock()
		if rolledBack {
			return
		}
		rolledBack = true
		extraCertPool = previousCertificates
		globalCertPool.Store(previousPool)
	}
}

// ResetCertificate clears every custom certificate and publishes a pool built
// only from the system and embedded roots.
func ResetCertificate() {
	mutex.Lock()
	defer mutex.Unlock()
	extraCertPool = nil
	globalCertPool.Store(newBaseCertPool())
}

// GetCertPool returns the current root certificate pool. The returned pool is
// never mutated after publication, so callers may use it without locking.
func GetCertPool() *x509.CertPool {
	if pool := globalCertPool.Load(); pool != nil {
		return pool
	}
	mutex.Lock()
	defer mutex.Unlock()
	if pool := globalCertPool.Load(); pool != nil {
		return pool
	}
	pool := buildCertPool(extraCertPool)
	globalCertPool.Store(pool)
	return pool
}

type Option struct {
	TLSConfig      *tls.Config
	Fingerprint    string
	NameCertVerify string
	ZeroTrust      bool
	Certificate    string
	PrivateKey     string
}

func GetTLSConfig(opt Option) (tlsConfig *tls.Config, err error) {
	tlsConfig = opt.TLSConfig
	if tlsConfig == nil {
		tlsConfig = &tls.Config{}
	}
	tlsConfig.Time = ntp.Now

	if opt.ZeroTrust {
		tlsConfig.RootCAs = zeroTrustCertPool()
	} else {
		tlsConfig.RootCAs = GetCertPool()
	}

	if len(opt.Fingerprint) > 0 {
		verifier, err := NewFingerprintVerifier(opt.Fingerprint, tlsConfig.Time)
		if err != nil {
			return nil, err
		}
		tlsConfig.VerifyConnection = func(state tls.ConnectionState) error {
			// [ConnectionState.ServerName] can return the actual ServerName needed for verification,
			// avoiding inconsistencies caused by [tlsConfig.ServerName] being modified after the [NewFingerprintVerifier] call.
			// https://github.com/golang/go/issues/36736#issuecomment-587925536
			serverName := state.ServerName
			if opt.NameCertVerify != "" {
				serverName = opt.NameCertVerify
			}
			return verifier(state.PeerCertificates, serverName)
		}
		tlsConfig.InsecureSkipVerify = true
	} else if opt.NameCertVerify != "" {
		verifier := NewNameCertVerifier(opt.NameCertVerify, tlsConfig.RootCAs, tlsConfig.Time)
		tlsConfig.VerifyConnection = func(state tls.ConnectionState) error {
			return verifier(state.PeerCertificates)
		}
		tlsConfig.InsecureSkipVerify = true
	}

	if len(opt.Certificate) > 0 || len(opt.PrivateKey) > 0 {
		certLoader, err := NewTLSKeyPairLoader(opt.Certificate, opt.PrivateKey)
		if err != nil {
			return nil, err
		}
		tlsConfig.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return certLoader()
		}
	}
	return tlsConfig, nil
}

var zeroTrustCertPool = once.OnceValue(func() *x509.CertPool {
	if len(_CaCertificates) != 0 { // always using embed cert first
		zeroTrustCertPool := x509.NewCertPool()
		if zeroTrustCertPool.AppendCertsFromPEM(_CaCertificates) {
			return zeroTrustCertPool
		}
	}
	return nil // fallback to system pool
})
