package trusttunnel

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"net/netip"
	"testing"

	"github.com/metacubex/sing/common/buf"
	M "github.com/metacubex/sing/common/metadata"
	"github.com/stretchr/testify/require"
)

type packetReader interface {
	ReadPacket(buffer *buf.Buffer) (destination M.Socksaddr, err error)
}

func newServerPacketReader(body io.Reader) packetReader {
	conn := &serverPacketConn{}
	conn.created = make(chan struct{})
	conn.setup(io.NopCloser(body), nil)
	return conn
}

func newClientPacketReader(body io.Reader) packetReader {
	conn := &clientPacketConn{}
	conn.created = make(chan struct{})
	conn.setup(io.NopCloser(body), nil)
	return conn
}

func TestPacketRejectsInvalidLength(t *testing.T) {
	const appName = "test-app"

	directions := []struct {
		name      string
		newReader func(body io.Reader) packetReader
		appName   []byte // the app name length, only sent by clients
		headerLen uint32 // bytes between the length field and the payload
	}{
		{
			name:      "from client",
			newReader: newServerPacketReader,
			appName:   []byte{byte(len(appName))},
			headerLen: udpAddressesLen + 1 + uint32(len(appName)),
		},
		{
			name:      "from server",
			newReader: newClientPacketReader,
			headerLen: udpAddressesLen,
		},
	}
	for _, direction := range directions {
		lengths := []struct {
			name   string
			length uint32
		}{
			{"zero", 0},
			{"shorter than the addresses", udpAddressesLen - 1},
			{"shorter than the header", direction.headerLen - 1},
			{"payload above the limit", direction.headerLen + math.MaxUint16 + 1},
			{"sign bit of a 32-bit int", 1 << 31},
			{"largest value", math.MaxUint32},
		}
		for _, test := range lengths {
			t.Run(direction.name+"/"+test.name, func(t *testing.T) {
				packet := binary.BigEndian.AppendUint32(nil, test.length)
				packet = append(packet, make([]byte, udpAddressesLen)...)
				packet = append(packet, direction.appName...)
				rest := appName + "payload that must stay unread"
				body := bytes.NewReader(append(packet, rest...))

				buffer := buf.NewSize(math.MaxUint16)
				defer buffer.Release()
				destination, err := direction.newReader(body).ReadPacket(buffer)
				require.ErrorContains(t, err, "invalid udp length")
				require.Equal(t, M.Socksaddr{}, destination)
				require.Zero(t, buffer.Len())
				require.Equal(t, len(rest), body.Len(), "nothing after the fixed header may be read")
			})
		}
	}
}

func TestPacketAcceptsValidLength(t *testing.T) {
	address := M.SocksaddrFromNetIP(netip.MustParseAddrPort("192.0.2.1:53"))
	largest := bytes.Repeat([]byte("0123456789abcde"), math.MaxUint16/15)
	require.Len(t, largest, math.MaxUint16)
	payloads := [][]byte{{}, []byte("x"), largest, []byte("after the largest packet")}

	directions := []struct {
		name      string
		write     func(writer io.Writer, payload []byte) error
		newReader func(body io.Reader) packetReader
	}{
		{
			name: "from client",
			write: func(writer io.Writer, payload []byte) error {
				conn := &clientPacketConn{}
				conn.writer = writer
				return conn.WritePacket(buf.As(payload), address)
			},
			newReader: newServerPacketReader,
		},
		{
			name: "from server",
			write: func(writer io.Writer, payload []byte) error {
				conn := &serverPacketConn{}
				conn.writer = writer
				return conn.WritePacket(buf.As(payload), address)
			},
			newReader: newClientPacketReader,
		},
	}
	for _, direction := range directions {
		t.Run(direction.name, func(t *testing.T) {
			var body bytes.Buffer
			for _, payload := range payloads {
				require.NoError(t, direction.write(&body, payload))
			}

			reader := direction.newReader(&body)
			for _, payload := range payloads {
				buffer := buf.NewSize(math.MaxUint16)
				destination, err := reader.ReadPacket(buffer)
				require.NoError(t, err)
				require.Equal(t, address, destination)
				require.True(t, bytes.Equal(payload, buffer.Bytes()), "payload of %d bytes changed", len(payload))
				buffer.Release()
			}
			require.Zero(t, body.Len())
		})
	}
}
