package http

import (
	"context"
	"io"
	"net"
	URL "net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/aster-core/component/ca"
	"github.com/Miku0139oao/aster-core/component/dialer"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/listener/inner"

	"github.com/metacubex/http"
)

var ua atomic.Pointer[string]

func UA() string {
	if u := ua.Load(); u != nil {
		return *u
	}
	return ""
}

func SetUA(UA string) {
	ua.Store(&UA)
}

func HttpRequest(ctx context.Context, url, method string, header map[string][]string, body io.Reader, options ...Option) (*http.Response, error) {
	opt := option{}
	for _, o := range options {
		o(&opt)
	}
	method = strings.ToUpper(method)
	urlRes, err := URL.Parse(url)
	if err != nil {
		return nil, RedactURLError(err)
	}

	req, err := http.NewRequest(method, urlRes.String(), body)
	if err != nil {
		return nil, RedactURLError(err)
	}

	for k, v := range header {
		for _, v := range v {
			req.Header.Add(k, v)
		}
	}

	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", UA())
	}

	if user := urlRes.User; user != nil {
		password, _ := user.Password()
		req.SetBasicAuth(user.Username(), password)
	}

	req = req.WithContext(ctx)

	tlsConfig, err := ca.GetTLSConfig(opt.caOption)
	if err != nil {
		return nil, err
	}

	transport := &http.Transport{
		// from http.DefaultTransport
		// The transport is created per request and discarded afterwards, so
		// keep-alives can never be reused; disabling them stops idle
		// connections and their goroutines from lingering until IdleConnTimeout.
		DisableKeepAlives:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			if opt.dialer != nil {
				return opt.dialer.DialContext(ctx, network, address)
			}
			if conn, err := inner.HandleTcp(inner.GetTunnel(), address, opt.specialProxy); err == nil {
				return conn, nil
			}
			return dialer.DialContext(ctx, network, address)
		},
		TLSClientConfig: tlsConfig,
	}

	client := http.Client{Transport: transport}
	resp, err := client.Do(req)
	if err != nil {
		// Addresses often carry credentials in their path or query, and callers
		// log this error or return it from the API.
		return resp, RedactURLError(err)
	}
	return resp, nil
}

type Option func(opt *option)

type option struct {
	specialProxy string
	dialer       C.Dialer
	caOption     ca.Option
}

func WithSpecialProxy(name string) Option {
	return func(opt *option) {
		opt.specialProxy = name
	}
}

func WithDialer(dialer C.Dialer) Option {
	return func(opt *option) {
		opt.dialer = dialer
	}
}

func WithCAOption(caOption ca.Option) Option {
	return func(opt *option) {
		opt.caOption = caOption
	}
}
