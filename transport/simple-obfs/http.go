package obfs

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"

	"github.com/Miku0139oao/aster-core/common/pool"

	"github.com/metacubex/http"
	"github.com/metacubex/randv2"
)

const (
	// maxHTTPObfsHeader bounds the first HTTP obfuscation request body and
	// response header accepted in either direction. The first encrypted chunk
	// (salt/IV + one small payload) is far below this; an unauthenticated peer
	// must not be able to force unbounded buffering.
	maxHTTPObfsHeader = 64 * 1024
)

var (
	errHTTPObfsHeaderTooLarge = errors.New("obfs: HTTP header too large")
	errHTTPObfsBodyTooLarge   = errors.New("obfs: HTTP body too large")
)

// HTTPObfs is shadowsocks http simple-obfs implementation
type HTTPObfs struct {
	net.Conn
	host          string
	port          string
	buf           []byte
	offset        int
	firstRequest  bool
	firstResponse bool
}

func (ho *HTTPObfs) Read(b []byte) (int, error) {
	if ho.buf != nil {
		n := copy(b, ho.buf[ho.offset:])
		ho.offset += n
		if ho.offset == len(ho.buf) {
			pool.Put(ho.buf)
			ho.buf = nil
		}
		return n, nil
	}

	if ho.firstResponse {
		buf := pool.Get(maxHTTPObfsHeader)
		n := 0
		idx := -1
		for {
			if n == len(buf) {
				pool.Put(buf)
				return 0, errHTTPObfsHeaderTooLarge
			}
			m, err := ho.Conn.Read(buf[n:])
			if m > 0 {
				n += m
				if i := bytes.Index(buf[:n], []byte("\r\n\r\n")); i != -1 {
					idx = i
					break
				}
			}
			if err != nil {
				pool.Put(buf)
				if err == io.EOF {
					err = io.ErrUnexpectedEOF
				}
				return 0, err
			}
		}
		ho.firstResponse = false
		length := n - (idx + 4)
		n = copy(b, buf[idx+4:n])
		if length > n {
			ho.buf = buf[:idx+4+length]
			ho.offset = idx + 4 + n
		} else {
			pool.Put(buf)
		}
		return n, nil
	}
	return ho.Conn.Read(b)
}

func (ho *HTTPObfs) Write(b []byte) (int, error) {
	if ho.firstRequest {
		randBytes := make([]byte, 16)
		rand.Read(randBytes)
		req, err := http.NewRequest("GET", fmt.Sprintf("http://%s/", ho.host), bytes.NewBuffer(b[:]))
		if err != nil {
			return 0, err
		}
		req.Header.Set("User-Agent", fmt.Sprintf("curl/7.%d.%d", randv2.IntN(54), randv2.IntN(2)))
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Connection", "Upgrade")
		req.Host = ho.host
		if ho.port != "80" {
			req.Host = fmt.Sprintf("%s:%s", ho.host, ho.port)
		}
		req.Header.Set("Sec-WebSocket-Key", base64.URLEncoding.EncodeToString(randBytes))
		req.ContentLength = int64(len(b))
		err = req.Write(ho.Conn)
		ho.firstRequest = false
		return len(b), err
	}
	return ho.Conn.Write(b)
}

// NewHTTPObfs return a HTTPObfs
func NewHTTPObfs(conn net.Conn, host string, port string) net.Conn {
	return &HTTPObfs{
		Conn:          conn,
		firstRequest:  true,
		firstResponse: true,
		host:          host,
		port:          port,
	}
}
