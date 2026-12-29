package obfs

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTLSObfsServerRejectsShortRecord(t *testing.T) {
	// What precedes the length of the payload in the first record.
	const firstRecordPrefix = 9*16 - 4

	for _, tc := range []struct {
		name         string
		input        []byte
		firstRequest bool
		wantErr      error
	}{
		{
			name:         "first record without length",
			input:        make([]byte, firstRecordPrefix),
			firstRequest: true,
			wantErr:      io.ErrUnexpectedEOF,
		},
		{
			name:         "first record with half a length",
			input:        make([]byte, firstRecordPrefix+1),
			firstRequest: true,
			wantErr:      io.ErrUnexpectedEOF,
		},
		{
			name:    "record without length",
			input:   []byte{0x17, 0x03, 0x03},
			wantErr: io.ErrUnexpectedEOF,
		},
		{
			name:    "record with half a length",
			input:   []byte{0x17, 0x03, 0x03, 0x00},
			wantErr: io.ErrUnexpectedEOF,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := &TLSObfsServer{
				Conn:              &readerConn{r: bytes.NewReader(tc.input)},
				firstRequest:      tc.firstRequest,
				sessionTicketDone: true,
			}
			n, err := server.Read(make([]byte, 64))
			require.ErrorIs(t, err, tc.wantErr)
			require.Zero(t, n)
		})
	}
}

func TestTLSObfsServerRoundTrip(t *testing.T) {
	clientConn, serverConn := newObfsPipe(t)
	client := NewTLSObfs(clientConn, "example.com")
	server := NewTLSObfsServer(serverConn)

	written := writeObfsChunks(client, []byte("first"), []byte("second"), obfsTestPayload(chunkSize+1))
	got := make([]byte, len("firstsecond")+chunkSize+1)
	_, err := io.ReadFull(server, got)
	require.NoError(t, err)
	require.NoError(t, <-written)
	require.Equal(t, "firstsecond", string(got[:len("firstsecond")]))
	require.True(t, bytes.Equal(obfsTestPayload(chunkSize+1), got[len("firstsecond"):]))

	written = writeObfsChunks(server, []byte("reply"))
	got = make([]byte, len("reply"))
	_, err = io.ReadFull(client, got)
	require.NoError(t, err)
	require.NoError(t, <-written)
	require.Equal(t, "reply", string(got))
}
