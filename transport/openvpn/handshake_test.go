package openvpn

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/metacubex/tls"
)

// loseFirst returns a filter that loses every message and every acknowledgement
// the first time it is sent.
func loseFirst() func(*ControlPacket) bool {
	seen := make(map[string]bool)
	return func(packet *ControlPacket) bool {
		key := fmt.Sprint(packet.Opcode, packet.KeyID, packet.MessageID)
		if packet.Opcode == PAckV1 {
			key = fmt.Sprint(packet.Opcode, packet.KeyID, packet.AckIDs)
		}
		lost := !seen[key]
		seen[key] = true
		return lost
	}
}

func TestHandshakeSurvivesPacketLoss(t *testing.T) {
	loseClientHello := func() func(*ControlPacket) bool {
		loseOnce := loseFirst()
		return func(packet *ControlPacket) bool {
			return packet.Opcode == PControlV1 && packet.MessageID == 1 && loseOnce(packet)
		}
	}
	never := func() func(*ControlPacket) bool { return nil }

	tests := []struct {
		name       string
		tlsCrypt   bool
		fromClient func() func(*ControlPacket) bool
		toClient   func() func(*ControlPacket) bool
	}{
		{"first TLS message of the client", false, loseClientHello, never},
		{"everything from the client once", false, loseFirst, never},
		{"everything from the server once", false, never, loseFirst},
		{"everything once", false, loseFirst, loseFirst},
		{"everything once with tls-crypt", true, loseFirst, loseFirst},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				config := fakeServerConfig{
					LoseFromClient: test.fromClient(),
					LoseToClient:   test.toClient(),
					ResendDelay:    time.Second,
				}
				if test.tlsCrypt {
					crypt, err := NewTLSCrypt(testStaticKey(), false)
					if err != nil {
						t.Fatal(err)
					}
					config.Crypt = crypt
				}
				server := newFakeServer(t, config)
				clientConfig := server.clientConfig()
				if test.tlsCrypt {
					clientConfig.TLSCryptKey = testStaticKey()
				}
				client := server.newClient(clientConfig)
				client.rekeyTimeout = time.Minute

				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				_, first := server.connect(ctx, client)
				expectFromServer(t, client, first, "first key, from server")
				expectFromClient(t, server, client, "first key, from client", 0)

				rekeyCtx, rekeyCancel := context.WithTimeout(t.Context(), time.Minute)
				defer rekeyCancel()
				second, err := server.rekey(rekeyCtx)
				if err != nil {
					t.Fatal(err)
				}
				synctest.Sleep(10 * time.Second)
				expectFromServer(t, client, second, "second key, from server")
				expectFromClient(t, server, client, "second key, from client", 1)
				if unacked := server.unackedMessages(); unacked != 0 {
					t.Fatalf("client left %d server messages unacknowledged", unacked)
				}
				requireLinkUp(t, client)
			})
		})
	}
}

func TestControlRetransmitStops(t *testing.T) {
	t.Run("stop", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			channel, peer := newControlPeer(t)
			client := &Client{config: &ClientConfig{Proto: ProtoUDP}, control: channel}
			if _, err := channel.Send(t.Context(), PControlV1, []byte("message")); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			stop := client.startControlRetransmit(ctx, cancel)
			synctest.Sleep(3*ControlRetransmitDelay + ControlRetransmitDelay/2)
			stop()
			stop()
			if sent := len(peer.received()); sent != 4 {
				t.Fatalf("message was sent %d times, want once and 3 times again", sent)
			}
			synctest.Sleep(time.Minute)
			if sent := len(peer.received()); sent != 0 {
				t.Fatalf("message was sent %d times after stop", sent)
			}
			if err := ctx.Err(); err != nil {
				t.Fatalf("stop was reported as a failure: %v", context.Cause(ctx))
			}
		})
	})

	t.Run("TCP", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			channel, peer := newControlPeer(t)
			client := &Client{config: &ClientConfig{Proto: ProtoTCP}, control: channel}
			if _, err := channel.Send(t.Context(), PControlV1, []byte("message")); err != nil {
				t.Fatal(err)
			}
			stop := client.startControlRetransmit(t.Context(), nil)
			synctest.Sleep(time.Minute)
			stop()
			if sent := len(peer.received()); sent != 1 {
				t.Fatalf("message was sent %d times over TCP, want 1", sent)
			}
		})
	})

	t.Run("transport failure", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			channel, _ := newControlPeer(t)
			client := &Client{config: &ClientConfig{Proto: ProtoUDP}, control: channel}
			if _, err := channel.Send(t.Context(), PControlV1, []byte("message")); err != nil {
				t.Fatal(err)
			}
			if err := channel.io.Close(); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			stop := client.startControlRetransmit(ctx, cancel)
			defer stop()
			<-ctx.Done()
			if err := context.Cause(ctx); !errors.Is(err, net.ErrClosed) {
				t.Fatalf("cause = %v, want the transport failure", err)
			}
		})
	})
}

// failHandshake runs a handshake that has to fail, with the given messages of
// the server as the answer to PUSH_REQUEST. It returns how long the client took to
// give up, and why it did.
func failHandshake(t *testing.T, timeout time.Duration, messages ...string) (time.Duration, error) {
	t.Helper()
	server := newFakeServer(t, fakeServerConfig{Messages: func(int) []string { return messages }})
	client := server.newClient(server.clientConfig())
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	served := make(chan error, 1)
	go func() {
		_, err := server.accept(ctx)
		served <- err
	}()

	begin := time.Now()
	push, err := client.Handshake(ctx)
	took := time.Since(begin)
	if err == nil {
		t.Fatalf("handshake succeeded with %+v", push)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	return took, err
}

func TestAuthFailedIsReported(t *testing.T) {
	tests := []struct {
		name     string
		messages []string
		want     error
		reason   string
	}{
		{"with a reason", []string{"AUTH_FAILED,account expired"}, errAuthFailed, "account expired"},
		{"without a reason", []string{"AUTH_FAILED"}, errAuthFailed, "AUTH_FAILED"},
		{"after a deferred login", []string{"AUTH_PENDING,timeout 60", "INFO_PRE,unrelated", "AUTH_FAILED,login refused"}, errAuthFailed, "login refused"},
		{"server restarts", []string{"RESTART,maintenance"}, errControlTerminated, "maintenance"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				took, err := failHandshake(t, time.Minute, test.messages...)
				if !errors.Is(err, test.want) || !strings.Contains(err.Error(), test.reason) {
					t.Fatalf("handshake error = %v, want %v with %q", err, test.want, test.reason)
				}
				if strings.Contains(err.Error(), fakeServerPassword) {
					t.Fatalf("handshake error contains the password: %v", err)
				}
				if took >= time.Second {
					t.Fatalf("handshake failed after %v, want to fail with the message", took)
				}
			})
		})
	}
}

func TestPushReplyWithoutAddressIsReported(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		took, err := failHandshake(t, time.Minute, "PUSH_REPLY,peer-id 7,cipher AES-128-GCM")
		if !errors.Is(err, errPushReplyNoAddress) {
			t.Fatalf("handshake error = %v, want errPushReplyNoAddress", err)
		}
		if took >= time.Second {
			t.Fatalf("handshake failed after %v, want to fail with the reply", took)
		}
	})
}

func TestAuthPendingLimitsTheHandshake(t *testing.T) {
	tests := []struct {
		name    string
		message string
		timeout time.Duration
		want    time.Duration
	}{
		{"announced timeout", "AUTH_PENDING,timeout 5", time.Minute, 5 * time.Second},
		{"no announced timeout", "AUTH_PENDING", time.Hour, authDeferredExpire},
		{"handshake timeout comes first", "AUTH_PENDING,timeout 3600", 10 * time.Second, 10 * time.Second},
		{"split reply without an end", "PUSH_REPLY,ifconfig 10.8.0.2 255.255.255.0,push-continuation 2", 10 * time.Second, 10 * time.Second},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				took, err := failHandshake(t, test.timeout, test.message)
				if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "read push reply") {
					t.Fatalf("handshake error = %v, want a timeout of the push reply", err)
				}
				if took != test.want {
					t.Fatalf("handshake failed after %v, want %v", took, test.want)
				}
			})
		})
	}
}

func TestPushReplyAfterOtherMessages(t *testing.T) {
	tests := []struct {
		name     string
		messages []string
	}{
		{"after AUTH_PENDING and INFO_PRE", []string{
			"AUTH_PENDING,timeout 60",
			"INFO_PRE,WEB_AUTH::https://vpn.example.com/login",
			fakeServerPushReply + ",cipher AES-128-GCM,route 10.9.0.0 255.255.0.0",
		}},
		{"all in one TLS record", []string{
			"INFO,unrelated\x00" + fakeServerPushReply + ",cipher AES-128-GCM,route 10.9.0.0 255.255.0.0",
		}},
		{"in segments", []string{
			"PUSH_REPLY,ifconfig 10.8.0.2 255.255.255.0,push-continuation 2",
			"PUSH_REPLY,route 10.9.0.0 255.255.0.0,push-continuation 2",
			"PUSH_REPLY,peer-id 7,cipher AES-128-GCM,push-continuation 1",
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := newFakeServer(t, fakeServerConfig{Messages: func(int) []string { return test.messages }})
				client := server.newClient(server.clientConfig())
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				push, epoch := server.connect(ctx, client)
				if want := []netip.Prefix{netip.MustParsePrefix("10.8.0.2/24")}; !slices.Equal(push.Prefixes, want) {
					t.Fatalf("addresses = %v, want %v", push.Prefixes, want)
				}
				if want := []netip.Prefix{netip.MustParsePrefix("10.9.0.0/16")}; !slices.Equal(push.Routes, want) {
					t.Fatalf("routes = %v, want %v", push.Routes, want)
				}
				if push.PeerID != fakeServerPeerID || push.Cipher != CipherAES128GCM {
					t.Fatalf("peer ID and cipher = %d/%s, want %d/%s", push.PeerID, push.Cipher, fakeServerPeerID, CipherAES128GCM)
				}
				expectFromServer(t, client, epoch, "from server")
				expectFromClient(t, server, client, "from client", 0)
			})
		})
	}

	// The user confirms the login after a while, and the reply arrives in pieces.
	t.Run("after a deferred login", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			server := newFakeServer(t, fakeServerConfig{Messages: func(int) []string {
				return []string{"AUTH_PENDING,timeout 60"}
			}})
			client := server.newClient(server.clientConfig())
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
			defer cancel()
			result := make(chan error, 1)
			go func() {
				_, err := client.Handshake(ctx)
				result <- err
			}()
			epoch, err := server.accept(ctx)
			if err != nil {
				t.Fatal(err)
			}
			synctest.Sleep(50 * time.Second)
			for _, part := range []string{"PUSH_REP", "LY,ifconfig 10.8.0.2 255.255.255.0,peer-id 7,cipher AES-128-GCM", "\x00"} {
				if _, err := epoch.conn.Write([]byte(part)); err != nil {
					t.Fatal(err)
				}
				synctest.Sleep(time.Second)
			}
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			expectFromServer(t, client, epoch, "from server")
			synctest.Sleep(5 * time.Minute)
			requireLinkUp(t, client)
		})
	})
}

// TestLargeLoginIsFragmented logs in with a password that does not fit into one
// control packet.
func TestLargeLoginIsFragmented(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		password := strings.Repeat("long password ", 400)
		largest := 0
		_, _, epoch := newFakeTunnel(t, fakeServerConfig{LoseFromClient: func(packet *ControlPacket) bool {
			largest = max(largest, len(packet.Payload))
			return false
		}}, func(config *ClientConfig) { config.Password = password })
		if epoch.password != password {
			t.Fatalf("server got a password of %d bytes, want %d", len(epoch.password), len(password))
		}
		synctest.Wait()
		if largest > maxTLSControlPayload {
			t.Fatalf("a control packet carried %d bytes of TLS, want at most %d", largest, maxTLSControlPayload)
		}
	})
}

// TestReadServerKeyMethodKeepsWhatFollows reads a record and the messages after it
// from every kind of TLS record boundary.
func TestReadServerKeyMethodKeepsWhatFollows(t *testing.T) {
	head := binary.BigEndian.AppendUint32(nil, 0)
	head = append(head, KeyMethod2)
	head = append(head, make([]byte, 2*keySourceRandomSize)...)
	head = appendOpenVPNString(head, "V4,dev-type tun,tls-server")
	short := string(head)
	full := short
	for _, field := range []string{"", "", "IV_VER=server\n"} {
		full = string(appendOpenVPNString([]byte(full), field))
	}
	reply := fakeServerPushReply + ",cipher AES-128-GCM\x00"

	tests := []struct {
		name    string
		records []string
	}{
		{"separate", []string{full, reply}},
		{"together", []string{full + reply}},
		{"without the last strings", []string{short + reply}},
		{"without the last strings, separate", []string{short, reply}},
		{"every part cut", []string{full[:3], full[3:40], full[40 : len(full)-3], full[len(full)-3:] + reply[:5], reply[5:]}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cert, _ := newFakeServerCertificate(t)
				clientSide, serverSide := net.Pipe()
				defer clientSide.Close()
				defer serverSide.Close()
				client := &Client{}
				client.tlsConn.Store(tls.Client(clientSide, &tls.Config{InsecureSkipVerify: true}))
				go func() {
					conn := tls.Server(serverSide, &tls.Config{Certificates: []tls.Certificate{cert}})
					for _, record := range test.records {
						if _, err := conn.Write([]byte(record)); err != nil {
							t.Errorf("write %d bytes: %v", len(record), err)
							return
						}
					}
				}()

				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				record, err := client.readServerKeyMethod(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if record.Options != "V4,dev-type tun,tls-server" {
					t.Fatalf("options = %q", record.Options)
				}
				if !client.controlEstablishedAt.Equal(time.Now()) {
					t.Fatalf("controlEstablishedAt = %v, want now", client.controlEstablishedAt)
				}
				push, err := client.readPushReply(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if push.PeerID != fakeServerPeerID || len(client.leftoverTLS) != 0 {
					t.Fatalf("peer ID = %d with %d bytes left over, want %d and none", push.PeerID, len(client.leftoverTLS), fakeServerPeerID)
				}
				synctest.Wait()
			})
		})
	}
}
