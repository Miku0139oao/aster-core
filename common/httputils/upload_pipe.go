package httputils

import (
	"io"
	"sync"
)

// NewUploadPipe returns a pipe for request bodies of unknown length. It is
// meant for transports that send each chunk before they read the next one, such
// as HTTP/2 and HTTP/3 clients.
func NewUploadPipe() (*io.PipeReader, *UploadWriter) {
	r, w := io.Pipe()
	return r, &UploadWriter{PipeWriter: w}
}

// UploadWriter is the write half of NewUploadPipe. Write returns only after the
// transport came back for more data, so closing the stream right after a write
// does not cancel a chunk that has not been sent yet. This does not guarantee
// delivery to the peer. Closing either half releases a blocked Write.
type UploadWriter struct {
	*io.PipeWriter
	mu sync.Mutex
}

func (w *UploadWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.PipeWriter.Write(p)
	if err == nil && n > 0 {
		// An empty pipe write still needs a matching read. Its error is not
		// reported because p has already been consumed.
		_, _ = w.PipeWriter.Write(nil)
	}
	return n, err
}
