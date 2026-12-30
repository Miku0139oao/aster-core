package route

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/metacubex/http"
	"github.com/metacubex/http/httptest"
	"github.com/stretchr/testify/require"
)

// bodyHandler serves body with an explicit length, as http.FileServer does.
func bodyHandler(contentType string, body []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	})
}

func compressionRequest(acceptEncoding ...string) *http.Request {
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	for _, value := range acceptEncoding {
		request.Header.Add("Accept-Encoding", value)
	}
	return request
}

func serveCompressed(t *testing.T, handler http.Handler, request *http.Request) (*http.Response, []byte) {
	t.Helper()
	recorder := httptest.NewRecorder()
	compressResponses(handler).ServeHTTP(recorder, request)
	response := recorder.Result()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response, body
}

func gunzip(body []byte) ([]byte, error) {
	reader, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(reader)
}

// requireCompressed expects a gzip response that decodes to want. Builds without
// compression must send want as it is.
func requireCompressed(t *testing.T, response *http.Response, body, want []byte) {
	t.Helper()
	if !compressionEnabled {
		require.Empty(t, response.Header.Values("Content-Encoding"))
		require.True(t, bytes.Equal(want, body), "body must be sent unchanged")
		return
	}
	require.Equal(t, []string{"gzip"}, response.Header.Values("Content-Encoding"))
	require.Equal(t, []string{"Accept-Encoding"}, response.Header.Values("Vary"))
	require.Empty(t, response.Header.Values("Content-Length"), "the original length no longer applies")
	decoded, err := gunzip(body)
	require.NoError(t, err)
	require.True(t, bytes.Equal(want, decoded), "decoded body must match the original")
}

func requireUnchanged(t *testing.T, response *http.Response, body, want []byte) {
	t.Helper()
	require.Empty(t, response.Header.Values("Content-Encoding"))
	require.Equal(t, strconv.Itoa(len(want)), response.Header.Get("Content-Length"))
	require.True(t, bytes.Equal(want, body), "body must be sent unchanged")
	if compressionEnabled {
		require.Equal(t, []string{"Accept-Encoding"}, response.Header.Values("Vary"))
	}
}

func largeJSON(t *testing.T) []byte {
	t.Helper()
	type node struct {
		Name    string `json:"name"`
		Type    string `json:"type"`
		Alive   bool   `json:"alive"`
		History []int  `json:"history"`
	}
	nodes := make([]node, 0, 2000)
	for i := range 2000 {
		nodes = append(nodes, node{
			Name:    fmt.Sprintf("node-%04d", i),
			Type:    "Shadowsocks",
			Alive:   i%3 != 0,
			History: []int{i, i * 7 % 500, i * 13 % 900},
		})
	}
	body, err := json.Marshal(map[string]any{"proxies": nodes})
	require.NoError(t, err)
	return body
}

func TestCompression(t *testing.T) {
	large := largeJSON(t)
	small := []byte(`{"hello":"mihomo"}`)

	t.Run("large and small bodies", func(t *testing.T) {
		response, body := serveCompressed(t, bodyHandler("application/json", large), compressionRequest("gzip, deflate, br"))
		requireCompressed(t, response, body, large)
		if compressionEnabled {
			require.Less(t, len(body), len(large))
		}

		response, body = serveCompressed(t, bodyHandler("application/json", small), compressionRequest("gzip, deflate, br"))
		requireCompressed(t, response, body, small)
	})

	t.Run("content types", func(t *testing.T) {
		for _, contentType := range []string{
			"application/json",
			"application/json; charset=utf-8",
			"text/html; charset=utf-8",
			"text/css",
			"text/plain",
			"text/javascript; charset=utf-8",
			"application/javascript",
			"image/svg+xml",
		} {
			response, body := serveCompressed(t, bodyHandler(contentType, large), compressionRequest("gzip"))
			requireCompressed(t, response, body, large)
			require.Equal(t, contentType, response.Header.Get("Content-Type"))
		}
		for _, contentType := range []string{"image/png", "image/webp", "font/woff2", "video/mp4", "application/octet-stream"} {
			response, body := serveCompressed(t, bodyHandler(contentType, large), compressionRequest("gzip"))
			requireUnchanged(t, response, body, large)
		}
	})

	t.Run("accepted encodings", func(t *testing.T) {
		for _, accept := range [][]string{
			{"gzip"},
			{"GZIP"},
			{"deflate, gzip;q=0.5"},
			{"gzip ; Q=1.0"},
			{"*"},
			{"br, *;q=0.1"},
			{"*;q=0, gzip"},
			{"br", "gzip"},
		} {
			response, body := serveCompressed(t, bodyHandler("application/json", large), compressionRequest(accept...))
			requireCompressed(t, response, body, large)
		}
	})

	t.Run("refused encodings", func(t *testing.T) {
		for _, accept := range [][]string{
			nil,
			{""},
			{"identity"},
			{"deflate"},
			{"br, zstd"},
			{"gzip;q=0"},
			{"gzip; q=0.000"},
			{"gzip;q=0, *"},
			{"*;q=0"},
			{"gzip;q=high"},
			{"not-gzip"},
		} {
			response, body := serveCompressed(t, bodyHandler("application/json", large), compressionRequest(accept...))
			requireUnchanged(t, response, body, large)
		}
	})

	t.Run("head request", func(t *testing.T) {
		request := compressionRequest("gzip")
		request.Method = http.MethodHead
		response, body := serveCompressed(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", strconv.Itoa(len(large)))
			w.WriteHeader(http.StatusOK)
		}), request)
		require.Empty(t, response.Header.Values("Content-Encoding"))
		require.Equal(t, strconv.Itoa(len(large)), response.Header.Get("Content-Length"))
		require.Empty(t, body)
	})

	t.Run("responses without a body", func(t *testing.T) {
		for _, status := range []int{http.StatusNoContent, http.StatusNotModified} {
			response, body := serveCompressed(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
			}), compressionRequest("gzip"))
			require.Equal(t, status, response.StatusCode)
			require.Empty(t, response.Header.Values("Content-Encoding"))
			require.Empty(t, body)
		}
	})

	t.Run("error status", func(t *testing.T) {
		response, body := serveCompressed(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write(small)
		}), compressionRequest("gzip"))
		require.Equal(t, http.StatusNotFound, response.StatusCode)
		requireCompressed(t, response, body, small)
	})

	t.Run("already encoded", func(t *testing.T) {
		encoded := []byte("already encoded by the handler")
		response, body := serveCompressed(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Encoding", "br")
			bodyHandler("application/json", encoded).ServeHTTP(w, r)
		}), compressionRequest("gzip, br"))
		require.Equal(t, []string{"br"}, response.Header.Values("Content-Encoding"))
		require.Equal(t, strconv.Itoa(len(encoded)), response.Header.Get("Content-Length"))
		require.Equal(t, encoded, body)
	})

	t.Run("flush before the first write", func(t *testing.T) {
		half := len(large) / 2
		response, body := serveCompressed(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			controller := http.NewResponseController(w)
			w.Header().Set("Content-Type", "application/json")
			_ = controller.Flush()
			_, _ = w.Write(large[:half])
			_ = controller.Flush()
			_, _ = w.Write(large[half:])
		}), compressionRequest("gzip"))
		requireCompressed(t, response, body, large)
	})

	t.Run("caller state is kept", func(t *testing.T) {
		request := compressionRequest("br;q=1.0, gzip;q=0.8")
		recorder := httptest.NewRecorder()
		recorder.Header().Set("Vary", "Origin")
		compressResponses(bodyHandler("application/json", large)).ServeHTTP(recorder, request)
		require.Equal(t, []string{"br;q=1.0, gzip;q=0.8"}, request.Header.Values("Accept-Encoding"))
		if compressionEnabled {
			require.Equal(t, []string{"Origin", "Accept-Encoding"}, recorder.Result().Header.Values("Vary"))
		}
	})
}

func TestCompressionConcurrentRequests(t *testing.T) {
	bodies := map[string][]byte{
		"/large": largeJSON(t),
		"/small": []byte(`{"hello":"mihomo"}`),
	}
	mux := http.NewServeMux()
	for path, body := range bodies {
		mux.Handle(path, compressResponses(bodyHandler("application/json", body)))
	}
	server := httptest.NewServer(mux)
	defer server.Close()

	fetch := func(path string) error {
		request, err := http.NewRequest(http.MethodGet, server.URL+path, nil)
		if err != nil {
			return err
		}
		// Setting the header turns off the transparent decoding of the client.
		request.Header.Set("Accept-Encoding", "gzip")
		response, err := server.Client().Do(request)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err != nil {
			return err
		}
		if response.ContentLength >= 0 && response.ContentLength != int64(len(body)) {
			return fmt.Errorf("%s: length %d does not match body of %d bytes", path, response.ContentLength, len(body))
		}
		if compressionEnabled {
			if encoding := response.Header.Get("Content-Encoding"); encoding != "gzip" {
				return fmt.Errorf("%s: unexpected encoding %q", path, encoding)
			}
			if body, err = gunzip(body); err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
		}
		if !bytes.Equal(bodies[path], body) {
			return fmt.Errorf("%s: body does not match", path)
		}
		return nil
	}

	const workers = 8
	errs := make(chan error, workers)
	var group sync.WaitGroup
	for range workers {
		group.Add(1)
		go func() {
			defer group.Done()
			for range 5 {
				for path := range bodies {
					if err := fetch(path); err != nil {
						errs <- err
						return
					}
				}
			}
		}()
	}
	group.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}

func TestRangeRequestIsNotCompressed(t *testing.T) {
	dir := t.TempDir()
	content := []byte(strings.Repeat("0123456789", 500))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "page.html"), content, 0o600))
	files := http.StripPrefix("/ui", http.FileServer(http.Dir(dir)))
	newRequest := func() *http.Request {
		request := httptest.NewRequest(http.MethodGet, "/ui/page.html", nil)
		request.Header.Set("Accept-Encoding", "gzip")
		return request
	}

	request := newRequest()
	request.Header.Set("Range", "bytes=105-204")
	response, body := serveCompressed(t, files, request)
	require.Equal(t, http.StatusPartialContent, response.StatusCode)
	require.Empty(t, response.Header.Values("Content-Encoding"))
	require.Equal(t, "bytes 105-204/5000", response.Header.Get("Content-Range"))
	require.Equal(t, "100", response.Header.Get("Content-Length"))
	require.Equal(t, string(content[105:205]), string(body))

	// The same file without a range is compressed and no longer offers ranges.
	response, body = serveCompressed(t, files, newRequest())
	require.Equal(t, http.StatusOK, response.StatusCode)
	requireCompressed(t, response, body, content)
	if compressionEnabled {
		require.Empty(t, response.Header.Values("Accept-Ranges"))
	}

	// Revalidating it works as before.
	request = newRequest()
	request.Header.Set("If-Modified-Since", response.Header.Get("Last-Modified"))
	response, body = serveCompressed(t, files, request)
	require.Equal(t, http.StatusNotModified, response.StatusCode)
	require.Empty(t, response.Header.Values("Content-Encoding"))
	require.Empty(t, body)
}
