package obfs

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/metacubex/http"
	"github.com/metacubex/randv2"
)

const (
	// maxHTTPObfsHeaderSize bounds what is read from the connection before the
	// headers of the first request are complete.
	maxHTTPObfsHeaderSize = maxHTTPObfsHeader

	// maxHTTPObfsBodySize bounds the body of the first request, which carries
	// the first packet of the client. Clients send at most one relay buffer.
	maxHTTPObfsBodySize = maxHTTPObfsHeader
)

var errHTTPObfsBodySize = fmt.Errorf("%w: first request", errHTTPObfsBodyTooLarge)

// requestHeaderReader fails when more than remain bytes are read before done is
// set. The buffered reader on top of it also serves the data after the request,
// so the limit has to be removable, which io.LimitedReader does not offer.
type requestHeaderReader struct {
	reader   io.Reader
	remain   int
	exceeded bool
	done     bool
}

func (r *requestHeaderReader) Read(b []byte) (int, error) {
	if r.done {
		return r.reader.Read(b)
	}
	if r.remain <= 0 {
		r.exceeded = true
		return 0, errHTTPObfsHeaderTooLarge
	}
	if len(b) > r.remain {
		b = b[:r.remain]
	}
	n, err := r.reader.Read(b)
	r.remain -= n
	return n, err
}

type HTTPObfsServer struct {
	net.Conn
	buf           []byte
	bio           *bufio.Reader
	offset        int
	firstRequest  bool
	firstResponse bool
}

func (hos *HTTPObfsServer) Upstream() any {
	return hos.Conn
}

func (hos *HTTPObfsServer) Read(b []byte) (int, error) {
	if hos.buf != nil {
		n := copy(b, hos.buf[hos.offset:])
		hos.offset += n
		if hos.offset == len(hos.buf) {
			hos.offset = 0
			hos.buf = nil
		}
		return n, nil
	}

	if hos.firstRequest {
		header := &requestHeaderReader{reader: hos.Conn, remain: maxHTTPObfsHeaderSize}
		bio := bufio.NewReader(header)
		req, err := http.ReadRequest(bio)
		if err != nil {
			if header.exceeded {
				// The parser may report the line that was cut off instead.
				err = errHTTPObfsHeaderTooLarge
			}
			return 0, err
		}
		if req.Method != "GET" || req.Header.Get("Connection") != "Upgrade" {
			return 0, io.EOF
		}
		// Do not Close req.Body on the error paths below: net/http's
		// request-body Close drains the remaining body, which is unbounded
		// here. Returning an error makes the caller close the connection.
		if req.ContentLength > maxHTTPObfsBodySize {
			return 0, errHTTPObfsBodySize
		}
		// A chunked body does not declare its size and may consist mostly of
		// framing. It has to fit into what is left of the header limit.
		header.done = req.ContentLength >= 0
		buf, err := io.ReadAll(io.LimitReader(req.Body, maxHTTPObfsBodySize+1))
		if err != nil {
			if header.exceeded {
				err = errHTTPObfsBodySize
			}
			return 0, err
		}
		if len(buf) > maxHTTPObfsBodySize {
			return 0, errHTTPObfsBodySize
		}
		req.Body.Close()
		header.done = true
		hos.bio = bio
		hos.firstRequest = false
		if len(buf) > 0 {
			n := copy(b, buf)
			if n < len(buf) {
				hos.buf = buf
				hos.offset = n
			}
			return n, nil
		}
		// Without a body the first packet follows the request. Returning no
		// data and no error here would look like a stalled reader.
	}

	return hos.bio.Read(b)
}

const httpResponseTemplate = "HTTP/1.1 101 Switching Protocols\r\n" +
	"Server: nginx/1.%d.%d\r\n" +
	"Date: %s\r\n" +
	"Upgrade: websocket\r\n" +
	"Connection: Upgrade\r\n" +
	"Sec-WebSocket-Accept: %s\r\n" +
	"\r\n"

var (
	vMajor = randv2.IntN(11)
	vMinor = randv2.IntN(12)
)

func (hos *HTTPObfsServer) Write(b []byte) (int, error) {
	if hos.firstResponse {
		randBytes := make([]byte, 16)
		rand.Read(randBytes)
		date := time.Now().Format(time.RFC1123)
		resp := fmt.Sprintf(httpResponseTemplate, vMajor, vMinor, date, base64.URLEncoding.EncodeToString(randBytes))
		_, err := hos.Conn.Write([]byte(resp))
		if err != nil {
			return 0, err
		}
		hos.firstResponse = false
	}
	return hos.Conn.Write(b)
}

func NewHTTPObfsServer(conn net.Conn) net.Conn {
	return &HTTPObfsServer{
		Conn:          conn,
		buf:           nil,
		bio:           nil,
		offset:        0,
		firstRequest:  true,
		firstResponse: true,
	}
}
