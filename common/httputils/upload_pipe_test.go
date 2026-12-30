package httputils

import (
	"errors"
	"io"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

type writeResult struct {
	n   int
	err error
}

func startWrite(writer io.Writer, payload []byte) <-chan writeResult {
	result := make(chan writeResult, 1)
	go func() {
		n, err := writer.Write(payload)
		result <- writeResult{n: n, err: err}
	}()
	return result
}

// requireBlocked must be called inside a synctest bubble.
func requireBlocked(t *testing.T, result <-chan writeResult) {
	t.Helper()
	synctest.Wait()
	select {
	case r := <-result:
		t.Fatalf("write returned too early: n=%d err=%v", r.n, r.err)
	default:
	}
}

// requireReturned must be called inside a synctest bubble.
func requireReturned(t *testing.T, result <-chan writeResult, want writeResult) {
	t.Helper()
	synctest.Wait()
	select {
	case r := <-result:
		require.Equal(t, want, r)
	default:
		t.Fatal("write is still blocked")
	}
}

func TestUploadPipeFlushesBeforeClose(t *testing.T) {
	payload := []byte("last chunk")

	t.Run("write waits for the read after its last byte", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			reader, writer := NewUploadPipe()
			defer reader.Close()
			result := startWrite(writer, payload)
			requireBlocked(t, result)

			// The buffer is smaller than the payload, so it takes several reads.
			buffer := make([]byte, 4)
			var got []byte
			for len(got) < len(payload) {
				n, err := reader.Read(buffer)
				require.NoError(t, err)
				got = append(got, buffer[:n]...)
				requireBlocked(t, result)
			}
			require.Equal(t, payload, got)

			// Asking for more data means the previous chunk has been sent.
			n, err := reader.Read(buffer)
			require.NoError(t, err)
			require.Zero(t, n)
			requireReturned(t, result, writeResult{n: len(payload)})

			require.NoError(t, writer.Close())
			_, err = reader.Read(buffer)
			require.ErrorIs(t, err, io.EOF)
		})
	})

	t.Run("closing the reader releases a consumed write", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			reader, writer := NewUploadPipe()
			defer reader.Close()
			result := startWrite(writer, payload)

			buffer := make([]byte, len(payload))
			_, err := io.ReadFull(reader, buffer)
			require.NoError(t, err)
			requireBlocked(t, result)

			sendErr := errors.New("stream reset")
			require.NoError(t, reader.CloseWithError(sendErr))
			requireReturned(t, result, writeResult{n: len(payload)})

			// The next write reports why the transport stopped.
			_, err = writer.Write(payload)
			require.ErrorIs(t, err, sendErr)
		})
	})

	t.Run("closing the writer releases a consumed write", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			reader, writer := NewUploadPipe()
			defer reader.Close()
			result := startWrite(writer, payload)

			buffer := make([]byte, len(payload))
			_, err := io.ReadFull(reader, buffer)
			require.NoError(t, err)
			requireBlocked(t, result)

			require.NoError(t, writer.Close())
			requireReturned(t, result, writeResult{n: len(payload)})

			_, err = reader.Read(buffer)
			require.ErrorIs(t, err, io.EOF)
		})
	})

	for _, test := range []struct {
		name  string
		close func(*io.PipeReader, *UploadWriter) error
	}{
		{"closing the reader fails an unread write", func(r *io.PipeReader, _ *UploadWriter) error { return r.Close() }},
		{"closing the writer fails an unread write", func(_ *io.PipeReader, w *UploadWriter) error { return w.Close() }},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reader, writer := NewUploadPipe()
				defer reader.Close()
				result := startWrite(writer, payload)
				requireBlocked(t, result)

				require.NoError(t, test.close(reader, writer))
				requireReturned(t, result, writeResult{err: io.ErrClosedPipe})
			})
		})
	}
}
