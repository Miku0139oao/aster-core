package outbound

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/common/structure"

	"github.com/metacubex/http/http2"
)

const (
	xhttpWindowTestTimeout = 5 * time.Second

	xhttpWindowTestUpload   = "192.0.2.1"
	xhttpWindowTestDownload = "192.0.2.2"

	// defaultXHTTPWindow is the stream receive window that the HTTP/2 library uses on its own.
	defaultXHTTPWindow = 4 << 20
)

// xhttpWindowOption decodes a VLESS xhttp proxy with separate upload and download servers.
// A nil window leaves the key out of the config.
func xhttpWindowOption(t *testing.T, upload, download any) VlessOption {
	t.Helper()
	const key = "max-receive-buffer-per-stream"
	downloadSettings := map[string]any{"server": xhttpWindowTestDownload}
	if download != nil {
		downloadSettings[key] = download
	}
	xhttpOpts := map[string]any{
		"mode":              "stream-up",
		"download-settings": downloadSettings,
	}
	if upload != nil {
		xhttpOpts[key] = upload
	}

	var option VlessOption
	decoder := structure.NewDecoder(structure.Option{TagName: "proxy", WeaklyTypedInput: true, KeyReplacer: structure.DefaultKeyReplacer})
	if err := decoder.Decode(map[string]any{
		"name":       "test",
		"server":     xhttpWindowTestUpload,
		"port":       443,
		"uuid":       "b831381d-6324-4d53-ad4f-8cda48b3081c",
		"network":    "xhttp",
		"alpn":       []string{"h2"},
		"xhttp-opts": xhttpOpts,
	}, &option); err != nil {
		t.Fatalf("Decode: %v", err)
	}
	return option
}

// readStreamWindow returns the stream receive window that an HTTP/2 client announces when it connects.
func readStreamWindow(conn net.Conn) (uint32, error) {
	preface := make([]byte, len(http2.ClientPreface))
	if _, err := io.ReadFull(conn, preface); err != nil {
		return 0, err
	}
	if string(preface) != http2.ClientPreface {
		return 0, fmt.Errorf("client preface is %q", preface)
	}
	frame, err := http2.NewFramer(io.Discard, conn).ReadFrame()
	if err != nil {
		return 0, err
	}
	settings, ok := frame.(*http2.SettingsFrame)
	if !ok {
		return 0, fmt.Errorf("first frame is %T, want SETTINGS", frame)
	}
	window, ok := settings.Value(http2.SettingInitialWindowSize)
	if !ok {
		return 0, errors.New("SETTINGS has no INITIAL_WINDOW_SIZE")
	}
	return window, nil
}

// dialXHTTPWindows opens one xhttp connection and returns the windows announced to the upload and the download server.
func dialXHTTPWindows(t *testing.T, option VlessOption) (upload, download uint32) {
	t.Helper()
	type announcement struct {
		address string
		window  uint32
		err     error
	}
	announcements := make(chan announcement, 2)
	option.DialerForAPI = dialerFunc(func(_ context.Context, _, address string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			_ = server.SetDeadline(time.Now().Add(xhttpWindowTestTimeout))
			window, err := readStreamWindow(server)
			select {
			case announcements <- announcement{address, window, err}:
			default: // a retried connection, both results are already there
			}
			_, _ = io.Copy(io.Discard, server) // keep the pipe moving until the client is closed
		}()
		return client, nil
	})

	v, err := NewVless(option)
	if err != nil {
		t.Fatalf("NewVless: %v", err)
	}
	defer v.Close()
	ctx, cancel := context.WithTimeout(context.Background(), xhttpWindowTestTimeout)
	defer cancel()
	conn, err := v.dialContext(ctx)
	if err != nil {
		t.Fatalf("dialContext: %v", err)
	}
	defer conn.Close()

	windows := make(map[string]uint32)
	for len(windows) < 2 {
		select {
		case a := <-announcements:
			if a.err != nil {
				t.Fatalf("read the settings sent to %s: %v", a.address, a.err)
			}
			windows[a.address] = a.window
		case <-ctx.Done():
			t.Fatalf("only got the settings of %v", windows)
		}
	}
	upload, hasUpload := windows[net.JoinHostPort(xhttpWindowTestUpload, "443")]
	download, hasDownload := windows[net.JoinHostPort(xhttpWindowTestDownload, "443")]
	if !hasUpload || !hasDownload {
		t.Fatalf("got the settings of %v, want one upload and one download connection", windows)
	}
	return upload, download
}

func TestXHTTPReceiveWindow(t *testing.T) {
	testCases := []struct {
		name         string
		upload       any
		download     any
		wantUpload   uint32
		wantDownload uint32
	}{
		{name: "default", wantUpload: defaultXHTTPWindow, wantDownload: defaultXHTTPWindow},
		{name: "download inherits upload", upload: 8 << 20, wantUpload: 8 << 20, wantDownload: 8 << 20},
		{name: "download overrides upload", upload: 6 << 20, download: 16 << 20, wantUpload: 6 << 20, wantDownload: 16 << 20},
		{name: "only download", download: 1 << 20, wantUpload: defaultXHTTPWindow, wantDownload: 1 << 20},
		{name: "explicit zero means default", upload: 8 << 20, download: 0, wantUpload: 8 << 20, wantDownload: defaultXHTTPWindow},
		{name: "largest", upload: math.MaxInt32, wantUpload: math.MaxInt32, wantDownload: math.MaxInt32},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			upload, download := dialXHTTPWindows(t, xhttpWindowOption(t, tc.upload, tc.download))
			if upload != tc.wantUpload || download != tc.wantDownload {
				t.Fatalf("windows = %d up, %d down, want %d up, %d down", upload, download, tc.wantUpload, tc.wantDownload)
			}
		})
	}
}

func TestXHTTPReceiveWindowOutOfRange(t *testing.T) {
	tooLarge := int64(math.MaxInt32) + 1
	testCases := []struct {
		name      string
		upload    any
		download  any
		wantField string
	}{
		{name: "negative upload", upload: -1, wantField: "xhttp max-receive-buffer-per-stream"},
		{name: "negative download", download: -1, wantField: "xhttp download-settings.max-receive-buffer-per-stream"},
		{name: "upload over the limit", upload: tooLarge, wantField: "xhttp max-receive-buffer-per-stream"},
		{name: "download over the limit", upload: 8 << 20, download: tooLarge, wantField: "xhttp download-settings.max-receive-buffer-per-stream"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			v, err := NewVless(xhttpWindowOption(t, tc.upload, tc.download))
			if err == nil {
				_ = v.Close()
				t.Fatal("NewVless accepted the window")
			}
			if !strings.Contains(err.Error(), tc.wantField) {
				t.Fatalf("err = %v, want it to name %q", err, tc.wantField)
			}
		})
	}
}
