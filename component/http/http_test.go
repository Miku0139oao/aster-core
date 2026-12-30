package http

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

const (
	testPathToken  = "PATHTOKEN"
	testQueryToken = "QUERYTOKEN"
	testPassword   = "PASSWORDTOKEN"

	testSecretSuffix = testPathToken + "?token=" + testQueryToken
)

// newRequestTestServer serves /ok/, redirects from the /redirect/ paths and never
// answers on /slow/ until the client goes away or the test ends.
func newRequestTestServer(t *testing.T, closedAddress string) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/ok/"):
			_, _ = io.WriteString(w, "content")
		case strings.HasPrefix(r.URL.Path, "/redirect/ok/"):
			http.Redirect(w, r, "/ok/"+testSecretSuffix, http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/redirect/closed/"):
			http.Redirect(w, r, "http://"+closedAddress+"/"+testSecretSuffix, http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/redirect/invalid/"):
			w.Header().Set("Location", "http://127.0.0.1/%zz"+testSecretSuffix)
			w.WriteHeader(http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/redirect/loop/"):
			http.Redirect(w, r, "/redirect/loop/"+testSecretSuffix, http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/slow/"):
			select {
			case <-r.Context().Done():
			case <-release:
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	return server
}

// closedLoopbackAddress returns a loopback address nothing listens on.
func closedLoopbackAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return address
}

func requireHiddenURL(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("request succeeded, want an error")
	}
	for _, secret := range []string{testPathToken, testQueryToken, testPassword} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error %q contains %q", err, secret)
		}
	}
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		t.Errorf("error of type %T does not wrap *url.Error", err)
	}
}

func TestRequestErrorHidesURL(t *testing.T) {
	closedAddress := closedLoopbackAddress(t)
	server := newRequestTestServer(t, closedAddress)

	for _, test := range []struct {
		name string
		url  string
		want string // still useful for the reader of the message
	}{
		{
			name: "connection refused",
			url:  "http://user:" + testPassword + "@" + closedAddress + "/" + testSecretSuffix,
			want: closedAddress,
		},
		{
			name: "invalid address",
			url:  "http://user:" + testPassword + "@example.com:port/" + testSecretSuffix,
			want: "invalid URL",
		},
		{
			name: "redirect to a closed port",
			url:  server.URL + "/redirect/closed/" + testSecretSuffix,
			want: closedAddress,
		},
		{
			name: "invalid redirect",
			url:  server.URL + "/redirect/invalid/" + testSecretSuffix,
			want: "failed to parse Location header",
		},
		{
			name: "redirect loop",
			url:  server.URL + "/redirect/loop/" + testSecretSuffix,
			want: "stopped after 10 redirects",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, err := HttpRequest(ctx, test.url, http.MethodGet, nil, nil)
			requireHiddenURL(t, err)
			if !strings.Contains(err.Error(), test.want) {
				t.Errorf("error %q does not contain %q", err, test.want)
			}
		})
	}

	t.Run("deadline exceeded", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		_, err := HttpRequest(ctx, server.URL+"/slow/"+testSecretSuffix, http.MethodGet, nil, nil)
		requireHiddenURL(t, err)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("error %v does not wrap context.DeadlineExceeded", err)
		}
	})
}

func TestRequestFollowsRedirect(t *testing.T) {
	server := newRequestTestServer(t, closedLoopbackAddress(t))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	resp, err := HttpRequest(ctx, server.URL+"/redirect/ok/"+testSecretSuffix, http.MethodGet, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || string(body) != "content" {
		t.Fatalf("response = %d %q, want 200 with the redirected content", resp.StatusCode, body)
	}
}

func TestUASetAndGetConcurrent(t *testing.T) {
	original := UA()
	t.Cleanup(func() { SetUA(original) })

	const (
		workers    = 8
		iterations = 500
	)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				SetUA(fmt.Sprintf("ua-%d-%d", worker, j))
				_ = UA()
			}
		}(i)
	}
	wg.Wait()
}

func TestHttpRequestDoesNotKeepIdleConnection(t *testing.T) {
	closed := make(chan struct{}, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			select {
			case closed <- struct{}{}:
			default:
			}
		}
	}
	srv.Start()
	defer srv.Close()

	resp, err := HttpRequest(context.Background(), srv.URL, http.MethodGet, nil, nil)
	assert.NoError(t, err)
	if err != nil {
		return
	}
	body, err := io.ReadAll(resp.Body)
	assert.NoError(t, err)
	assert.Equal(t, "ok", string(body))
	assert.NoError(t, resp.Body.Close())

	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("connection stayed open after response completed")
	}
}
