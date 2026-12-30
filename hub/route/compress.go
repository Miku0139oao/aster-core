package route

import (
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/Miku0139oao/aster-core/constant/features"

	"github.com/metacubex/chi/middleware"
	"github.com/metacubex/http"
)

// compressionLevel stays below the usual default because the controller often
// runs on small devices, where CPU time matters more than the last few bytes.
const compressionLevel = 4

// compressionEnabled is false on builds for devices that cannot spare the
// memory and CPU time of a gzip encoder.
const compressionEnabled = !features.WithLowMemory &&
	runtime.GOARCH != "mips" && runtime.GOARCH != "mipsle" &&
	runtime.GOARCH != "mips64" && runtime.GOARCH != "mips64le"

// responseCompressor is shared by every route of every listener, so that they
// all draw from one pool of encoders.
var responseCompressor = sync.OnceValue(func() *middleware.Compressor {
	return middleware.NewCompressor(compressionLevel,
		"application/json",
		"text/html",
		"text/css",
		"text/plain",
		"text/javascript",
		"application/javascript",
		"image/svg+xml",
	)
})

// compressResponses is a middleware that compresses JSON and text responses with
// gzip for clients that accept it. Range requests are passed through unchanged.
// It does nothing on low memory and MIPS builds.
//
// Do not use it for streams, websockets or responses that contain secrets.
func compressResponses(next http.Handler) http.Handler {
	if !compressionEnabled {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The positions in a range request refer to the uncompressed content.
		if r.Method == http.MethodHead || r.Header.Get("Range") != "" || !acceptsGzip(r.Header) {
			addVaryAcceptEncoding(w.Header())
			next.ServeHTTP(w, r)
			return
		}

		// The compressor looks for encoding names anywhere in the header and
		// ignores their weights, so it only gets to see the decision made here.
		request := r.WithContext(r.Context())
		request.Header = r.Header.Clone()
		request.Header.Set("Accept-Encoding", "gzip")
		responseCompressor().Handler(next).ServeHTTP(&compressedResponseWriter{ResponseWriter: w}, request)
	})
}

// acceptsGzip reports whether the Accept-Encoding header allows gzip, either by
// name or through a wildcard. An entry that names gzip overrules the wildcard,
// and an entry with an unreadable weight counts as a refusal.
func acceptsGzip(header http.Header) bool {
	wildcard := false
	for _, value := range header.Values("Accept-Encoding") {
		for _, entry := range strings.Split(value, ",") {
			name, params, _ := strings.Cut(entry, ";")
			name = strings.TrimSpace(name)
			if strings.EqualFold(name, "gzip") {
				return hasPositiveWeight(params)
			}
			if name == "*" {
				wildcard = hasPositiveWeight(params)
			}
		}
	}
	return wildcard
}

// hasPositiveWeight reads the q parameter of an Accept-Encoding entry. A missing
// weight means 1.
func hasPositiveWeight(params string) bool {
	for _, param := range strings.Split(params, ";") {
		key, value, _ := strings.Cut(param, "=")
		if !strings.EqualFold(strings.TrimSpace(key), "q") {
			continue
		}
		weight, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		return err == nil && weight > 0
	}
	return true
}

// addVaryAcceptEncoding tells caches that the response depends on
// Accept-Encoding, unless the header already says so.
func addVaryAcceptEncoding(header http.Header) {
	for _, value := range header.Values("Vary") {
		for _, name := range strings.Split(value, ",") {
			name = strings.TrimSpace(name)
			if name == "*" || strings.EqualFold(name, "Accept-Encoding") {
				return
			}
		}
	}
	header.Add("Vary", "Accept-Encoding")
}

// compressedResponseWriter sits below the compressor and corrects what the
// compressor does not look at: it decides by content type alone, so it would
// also label responses that have no body and append a gzip trailer to them.
type compressedResponseWriter struct {
	http.ResponseWriter
	wroteHeader bool
	noBody      bool
}

func (w *compressedResponseWriter) WriteHeader(code int) {
	// Informational responses may be followed by the real one.
	if !w.wroteHeader && code >= http.StatusOK {
		w.wroteHeader = true
		header := w.Header()
		addVaryAcceptEncoding(header)
		if code == http.StatusNoContent || code == http.StatusNotModified {
			w.noBody = true
			header.Del("Content-Encoding")
		}
		if header.Get("Content-Encoding") != "" {
			// Ranges are only served from the uncompressed content, so a client
			// must not try to complete this response with one.
			header.Del("Accept-Ranges")
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *compressedResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.noBody {
		return 0, http.ErrBodyNotAllowed
	}
	return w.ResponseWriter.Write(p)
}

// Flush does nothing before the header is written. Flushing would send the
// header without the encoding that the compressor adds on the first write.
func (w *compressedResponseWriter) Flush() {
	if !w.wroteHeader {
		return
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Unwrap lets http.ResponseController reach the connection.
func (w *compressedResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
