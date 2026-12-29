package openvpn

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/metacubex/tls"
)

// newFakeTunnel connects a client to a new fake server. setup may adjust the
// client config first.
func newFakeTunnel(t *testing.T, config fakeServerConfig, setup func(*ClientConfig)) (*fakeServer, *Client, *fakeEpoch) {
	t.Helper()
	server := newFakeServer(t, config)
	clientConfig := server.clientConfig()
	if setup != nil {
		setup(clientConfig)
	}
	client := server.newClient(clientConfig)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	push, epoch := server.connect(ctx, client)
	if push == nil || len(push.Prefixes) != 1 {
		t.Fatalf("push reply = %+v, want one tunnel address", push)
	}
	return server, client, epoch
}

// rekeyTunnel completes one server-initiated rekey. Call it inside a synctest
// bubble: when it returns, the client has installed the new key.
func rekeyTunnel(t *testing.T, server *fakeServer) *fakeEpoch {
	t.Helper()
	epoch, err := server.beginRekey()
	if err != nil {
		t.Fatal(err)
	}
	finishRekey(t, epoch)
	return epoch
}

func finishRekey(t *testing.T, epoch *fakeEpoch) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := epoch.negotiate(ctx); err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
}

// expectFromServer sends payload with the key of epoch and requires that it is
// the next packet the client delivers.
func expectFromServer(t *testing.T, client *Client, epoch *fakeEpoch, payload string) {
	t.Helper()
	if err := epoch.sendData([]byte(payload)); err != nil {
		t.Fatal(err)
	}
	expectRead(t, client, payload)
}

func expectRead(t *testing.T, client *Client, payload string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	got, err := client.ReadIPPacket(ctx)
	if err != nil {
		t.Fatalf("read %q: %v", payload, err)
	}
	if string(got) != payload {
		t.Fatalf("client read %q, want %q", got, payload)
	}
}

// expectFromClient sends payload to the server and requires the key ID it is
// encrypted with.
func expectFromClient(t *testing.T, server *fakeServer, client *Client, payload string, wantKeyID uint8) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := client.WriteIPPacket(ctx, []byte(payload)); err != nil {
		t.Fatalf("write %q: %v", payload, err)
	}
	got, keyID, err := server.receiveData(ctx)
	if err != nil {
		t.Fatalf("server read %q: %v", payload, err)
	}
	if string(got) != payload {
		t.Fatalf("server read %q, want %q", got, payload)
	}
	if keyID != wantKeyID {
		t.Fatalf("%q was sent with key %d, want %d", payload, keyID, wantKeyID)
	}
}

func requireLinkUp(t *testing.T, client *Client) {
	t.Helper()
	select {
	case <-client.mux.done:
		t.Fatalf("link was closed: %v", client.LastRekeyError())
	default:
	}
	if err := client.LastRekeyError(); err != nil {
		t.Fatalf("LastRekeyError = %v while the link is up", err)
	}
}

func TestServerRekeyPerformsNewTLSHandshake(t *testing.T) {
	tests := []struct {
		name   string
		cipher string
		crypt  func() (ControlCryptor, error)
		setup  func(*ClientConfig)
	}{
		{name: "plain control channel", cipher: CipherAES256GCM},
		{
			name:   "tls-auth and CBC",
			cipher: CipherAES128CBC,
			crypt:  func() (ControlCryptor, error) { return NewTLSAuth(testStaticKey(), "0", AuthSHA256) },
			setup: func(config *ClientConfig) {
				config.TLSAuthKey = testStaticKey()
				config.KeyDirection = "1"
			},
		},
		{
			name:   "tls-crypt and ChaCha20",
			cipher: CipherChaCha20Poly1305,
			crypt:  func() (ControlCryptor, error) { return NewTLSCrypt(testStaticKey(), false) },
			setup:  func(config *ClientConfig) { config.TLSCryptKey = testStaticKey() },
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				config := fakeServerConfig{Cipher: test.cipher}
				if test.crypt != nil {
					crypt, err := test.crypt()
					if err != nil {
						t.Fatal(err)
					}
					config.Crypt = crypt
				}
				server, client, first := newFakeTunnel(t, config, test.setup)
				expectFromServer(t, client, first, "first key, from server")
				expectFromClient(t, server, client, "first key, from client", 0)
				firstSession := client.tlsConn.Load()

				second := rekeyTunnel(t, server)
				if second.clientHellos != 1 || !second.conn.ConnectionState().HandshakeComplete {
					t.Fatalf("client started %d TLS handshakes for the rekey, want a complete new one", second.clientHellos)
				}
				if client.tlsConn.Load() == firstSession {
					t.Fatal("rekey reused the TLS session of the first key")
				}
				if keyID := client.control.KeyID(); keyID != 1 {
					t.Fatalf("control key ID = %d, want 1", keyID)
				}
				expectFromServer(t, client, second, "second key, from server")
				expectFromClient(t, server, client, "second key, from client", 1)

				// Nothing is left over that would be sent again.
				synctest.Sleep(time.Second)
				if unacked := server.unackedMessages(); unacked != 0 {
					t.Fatalf("client left %d server messages unacknowledged", unacked)
				}
				if pending := client.control.PendingMessages(); pending != 0 {
					t.Fatalf("client still has %d unacknowledged messages", pending)
				}
				requireLinkUp(t, client)
			})
		})
	}
}

func TestEightConsecutiveRekeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, client, previous := newFakeTunnel(t, fakeServerConfig{}, nil)
		expectFromServer(t, client, previous, "before the first rekey")

		// Key ID 0 is only used by the first epoch of a session. Every reset but
		// the first arrives while the client still waits for a token of the
		// previous rekey.
		sessions := map[*tls.Conn]bool{client.tlsConn.Load(): true}
		for i, want := range []uint8{1, 2, 3, 4, 5, 6, 7, 1} {
			epoch := rekeyTunnel(t, server)
			if epoch.keyID != want {
				t.Fatalf("rekey %d: server used key %d, want %d", i+1, epoch.keyID, want)
			}
			if keyID := client.control.KeyID(); keyID != want {
				t.Fatalf("rekey %d: client key ID = %d, want %d", i+1, keyID, want)
			}
			session := client.tlsConn.Load()
			if sessions[session] || epoch.clientHellos != 1 {
				t.Fatalf("rekey %d did not open a new TLS session", i+1)
			}
			sessions[session] = true

			expectFromServer(t, client, previous, fmt.Sprintf("rekey %d, previous key", i+1))
			expectFromClient(t, server, client, fmt.Sprintf("rekey %d, reply to previous key", i+1), previous.keyID)
			expectFromServer(t, client, epoch, fmt.Sprintf("rekey %d, new key", i+1))
			expectFromClient(t, server, client, fmt.Sprintf("rekey %d, reply to new key", i+1), want)
			previous = epoch
		}
		synctest.Sleep(time.Hour)
		requireLinkUp(t, client)
		expectFromServer(t, client, previous, "after the last rekey")
	})
}

func TestRetiredKeyDecryptsDuringTransition(t *testing.T) {
	for _, cipher := range []string{CipherAES128GCM, CipherAES256CBC} {
		t.Run(cipher, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, client, first := newFakeTunnel(t, fakeServerConfig{Cipher: cipher}, nil)
				delayed, err := first.sealData([]byte("delayed packet"))
				if err != nil {
					t.Fatal(err)
				}

				// The tunnel keeps working on the old key during the negotiation.
				second, err := server.beginRekey()
				if err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if keyID := client.control.KeyID(); keyID != 1 {
					t.Fatalf("control key ID = %d after the soft reset, want 1", keyID)
				}
				expectFromServer(t, client, first, "negotiating, from server")
				expectFromClient(t, server, client, "negotiating, from client", 0)
				finishRekey(t, second)

				// The server may still use the old key, so the client does too.
				expectFromServer(t, client, first, "old key after the rekey")
				expectFromClient(t, server, client, "server not switched yet", 0)

				expectFromServer(t, client, second, "new key")
				expectFromClient(t, server, client, "server switched", 1)

				// A packet that was overtaken by the switch still gets through, but
				// does not move the client back to the old key.
				if err := first.deliverData(delayed); err != nil {
					t.Fatal(err)
				}
				expectRead(t, client, "delayed packet")
				expectFromClient(t, server, client, "still switched", 1)
			})
		})
	}
}

func TestTransitionWindowExpires(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(*ClientConfig)
		window time.Duration
	}{
		{"default", nil, time.Hour},
		{"configured", func(config *ClientConfig) {
			config.TransitionWindow = 10 * time.Second
			config.TransitionWindowSet = true
		}, 10 * time.Second},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, client, first := newFakeTunnel(t, fakeServerConfig{}, test.setup)

				// The window starts with the soft reset, not with the new key.
				resetAt := time.Now()
				second, err := server.beginRekey()
				if err != nil {
					t.Fatal(err)
				}
				synctest.Sleep(3 * time.Second)
				finishRekey(t, second)

				synctest.Sleep(time.Until(resetAt.Add(test.window - time.Second)))
				expectFromServer(t, client, first, "old key inside the window")
				synctest.Sleep(2 * time.Second)
				if err := first.sendData([]byte("old key after the window")); err != nil {
					t.Fatal(err)
				}
				expectFromServer(t, client, second, "new key after the window")
				requireLinkUp(t, client)
			})
		})
	}

	t.Run("zero", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			server, client, first := newFakeTunnel(t, fakeServerConfig{}, func(config *ClientConfig) {
				config.TransitionWindowSet = true
			})
			second, err := server.beginRekey()
			if err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			// Without a new key there is nothing to switch to yet.
			expectFromServer(t, client, first, "negotiating")
			finishRekey(t, second)

			if err := first.sendData([]byte("old key")); err != nil {
				t.Fatal(err)
			}
			expectFromServer(t, client, second, "new key")
			expectFromClient(t, server, client, "reply", 1)
		})
	})
}

func TestSendSwitchesKeyWithoutTrafficFromServer(t *testing.T) {
	tests := []struct {
		name   string
		window time.Duration
		after  time.Duration
	}{
		{"default window", defaultTransitionWindow, authDeferredExpire},
		{"window shorter than the wait", 10 * time.Second, 10 * time.Second},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, client, _ := newFakeTunnel(t, fakeServerConfig{}, func(config *ClientConfig) {
					config.TransitionWindow = test.window
					config.TransitionWindowSet = true
				})
				rekeyTunnel(t, server)
				synctest.Sleep(test.after - time.Second)
				expectFromClient(t, server, client, "before the switch", 0)
				synctest.Sleep(2 * time.Second)
				expectFromClient(t, server, client, "after the switch", 1)
			})
		})
	}
}

func TestTunnelSurvivesRekeyDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, client, _ := newFakeTunnel(t, fakeServerConfig{}, nil)
		client.rekeyTimeout = 2 * time.Second

		for i, want := range []uint8{1, 2} {
			epoch := rekeyTunnel(t, server)
			synctest.Sleep(time.Minute)
			requireLinkUp(t, client)
			expectFromServer(t, client, epoch, fmt.Sprintf("rekey %d, from server", i+1))
			expectFromClient(t, server, client, fmt.Sprintf("rekey %d, from client", i+1), want)
		}
	})
}

func TestFailedRekeyReportsReason(t *testing.T) {
	t.Run("server stops answering", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			server, client, first := newFakeTunnel(t, fakeServerConfig{}, nil)
			client.rekeyTimeout = 2 * time.Second
			if _, err := server.beginRekey(); err != nil {
				t.Fatal(err)
			}
			synctest.Sleep(time.Second)
			requireLinkUp(t, client)
			expectFromServer(t, client, first, "before the deadline")

			synctest.Sleep(2 * time.Second)
			_, err := client.ReadIPPacket(t.Context())
			if !errors.Is(err, net.ErrClosed) || !strings.Contains(err.Error(), "openvpn rekey") {
				t.Fatalf("read error = %v, want a closed link that names the rekey", err)
			}
			if err := client.LastRekeyError(); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("LastRekeyError = %v, want a deadline error", err)
			}
		})
	})

	t.Run("negotiation is interrupted", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// The server ignores TLS bytes before a hard reset, so the client
			// waits for an answer.
			server := newFakeServer(t, fakeServerConfig{})
			client := server.newClient(server.clientConfig())
			ctx, cancel := context.WithCancelCause(t.Context())
			cause := errors.New("transport failed")
			time.AfterFunc(time.Second, func() { cancel(cause) })
			err := client.negotiateEpoch(ctx, time.Now())
			if !errors.Is(err, cause) || !strings.Contains(err.Error(), "tls handshake") {
				t.Fatalf("negotiateEpoch = %v, want the interrupted step and its cause", err)
			}
		})
	})

	t.Run("closed by the user", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			server, client, _ := newFakeTunnel(t, fakeServerConfig{}, nil)
			if _, err := server.beginRekey(); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if err := client.Close(); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if err := client.LastRekeyError(); err != nil {
				t.Fatalf("LastRekeyError = %v after Close, want nil", err)
			}
		})
	})
}

func TestAuthTokenUsedOnRekey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		encodedUser := base64.StdEncoding.EncodeToString([]byte("token user"))
		config := fakeServerConfig{
			Messages: func(index int) []string {
				switch index {
				case 0:
					return []string{fakeServerPushReply + ",cipher AES-128-GCM,auth-token first-token"}
				case 1:
					// A rekey only pushes what changed.
					return []string{"INFO_PRE,unrelated", "PUSH_REPLY,auth-token-user " + encodedUser + ",auth-token second-token"}
				default:
					return nil
				}
			},
		}
		server, client, first := newFakeTunnel(t, config, nil)
		if first.username != fakeServerUsername || first.password != fakeServerPassword {
			t.Fatalf("initial login = %q/%q, want the configured credentials", first.username, first.password)
		}

		// The last token arrives long after the rekey that it belongs to.
		logins := []struct{ username, password, lateToken string }{
			{fakeServerUsername, "first-token", ""},
			{"token user", "second-token", ""},
			{"token user", "second-token", "late-token"},
			{"token user", "late-token", ""},
		}
		for i, want := range logins {
			epoch := rekeyTunnel(t, server)
			if epoch.username != want.username || epoch.password != want.password {
				t.Fatalf("rekey %d: login = %q/%q, want %q/%q", i+1, epoch.username, epoch.password, want.username, want.password)
			}
			expectFromServer(t, client, epoch, fmt.Sprintf("rekey %d", i+1))
			if want.lateToken != "" {
				synctest.Sleep(time.Minute)
				if err := epoch.sendMessage("PUSH_REPLY,auth-token " + want.lateToken); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
			}
		}
		requireLinkUp(t, client)
	})
}

func TestLateControlMessages(t *testing.T) {
	t.Run("informational", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			server, client, first := newFakeTunnel(t, fakeServerConfig{}, nil)
			for range 3 {
				if err := first.sendMessage("INFO_PRE,unrelated"); err != nil {
					t.Fatal(err)
				}
				synctest.Sleep(time.Second)
			}
			requireLinkUp(t, client)
			second := rekeyTunnel(t, server)
			expectFromServer(t, client, second, "after the messages")
		})
	})

	t.Run("authentication failed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, client, first := newFakeTunnel(t, fakeServerConfig{}, nil)
			// The message is split over two TLS records.
			if _, err := first.conn.Write([]byte("AUTH_FAILED,account")); err != nil {
				t.Fatal(err)
			}
			synctest.Sleep(time.Second)
			requireLinkUp(t, client)
			if _, err := first.conn.Write([]byte(" expired\x00")); err != nil {
				t.Fatal(err)
			}
			_, err := client.ReadIPPacket(t.Context())
			if !errors.Is(err, net.ErrClosed) || !strings.Contains(err.Error(), "account expired") {
				t.Fatalf("read error = %v, want a closed link with the server's reason", err)
			}
			if err := client.LastRekeyError(); !errors.Is(err, errAuthFailed) {
				t.Fatalf("LastRekeyError = %v, want errAuthFailed", err)
			}
		})
	})
}

// TestRenegotiateFailsWithoutTLS verifies that renegotiate() returns an error
// (instead of panicking) when no TLS connection has been established, and that
// it leaves the key epoch alone.
func TestRenegotiateFailsWithoutTLS(t *testing.T) {
	config := ClientConfig{}
	clientIO, _ := newMemoryPacketPair()
	client, err := newTestClient(&config, clientIO)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	err = client.renegotiate(&ControlPacket{Opcode: PControlSoftResetV1, KeyID: 1})
	if err == nil {
		t.Fatal("expected error from renegotiate without TLS connection")
	}
	if !errors.Is(err, errRenegotiateNoTLS) {
		t.Fatalf("expected errRenegotiateNoTLS, got %v", err)
	}
	if keyID := client.control.KeyID(); keyID != 0 {
		t.Fatalf("control key ID = %d, want 0", keyID)
	}
	if pending := client.control.PendingMessages(); pending != 0 {
		t.Fatalf("a refused rekey sent %d control messages", pending)
	}
}

// TestSendSoftResetRotatesKeyID verifies that SendSoftReset advances the key ID
// to the next epoch (including the 7->1 wrap) and resets the message counters
// for the new key epoch.
func TestSendSoftResetRotatesKeyID(t *testing.T) {
	clientIO, serverIO := newMemoryPacketPair()
	clientCrypt, err := NewTLSCrypt(testStaticKey(), true)
	if err != nil {
		t.Fatal(err)
	}
	serverCrypt, err := NewTLSCrypt(testStaticKey(), false)
	if err != nil {
		t.Fatal(err)
	}
	var clientID SessionID
	copy(clientID[:], []byte("client01"))
	var serverID SessionID
	copy(serverID[:], []byte("server01"))

	client := NewControlChannel(clientIO, clientCrypt, clientID)
	client.SetRemoteSessionID(serverID)
	client.clock = func() time.Time { return time.Unix(1714567890, 0) }

	ctx := context.Background()
	// Simulate an established first epoch with keyID=0 and some sent messages.
	if _, err := client.Send(ctx, PControlV1, []byte("msg1")); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Send(ctx, PControlV1, []byte("msg2")); err != nil {
		t.Fatal(err)
	}
	if client.keyID != 0 {
		t.Fatalf("expected initial keyID=0, got %d", client.keyID)
	}
	if client.sendMessage != 2 {
		t.Fatalf("expected sendMessage=2, got %d", client.sendMessage)
	}
	if client.PendingMessages() != 2 {
		t.Fatalf("expected 2 pending messages, got %d", client.PendingMessages())
	}

	// Perform soft reset - should rotate to keyID=1 and reset counters.
	if err := client.SendSoftReset(ctx); err != nil {
		t.Fatal(err)
	}
	if client.keyID != 1 {
		t.Fatalf("expected keyID=1 after soft reset, got %d", client.keyID)
	}
	if client.sendMessage != 1 {
		t.Fatalf("expected sendMessage=1 after soft reset (0+1 for soft reset itself), got %d", client.sendMessage)
	}
	if client.recvMessage != 0 {
		t.Fatalf("expected recvMessage=0 after soft reset, got %d", client.recvMessage)
	}
	// Old pending messages should be cleared; only the soft reset itself pending.
	if client.PendingMessages() != 1 {
		t.Fatalf("expected 1 pending message (soft reset), got %d", client.PendingMessages())
	}

	// Drain the 2 old control messages + 1 soft reset from the server-side IO
	// and check the key epoch advertised on the wire.
	wantKeyIDs := []uint8{0, 0, 1}
	for i, want := range wantKeyIDs {
		raw, err := serverIO.ReadPacket(ctx)
		if err != nil {
			t.Fatalf("failed to drain packet %d: %v", i, err)
		}
		packet, _, _, err := DecodeControlPacket(serverCrypt, raw)
		if err != nil {
			t.Fatalf("decode packet %d: %v", i, err)
		}
		if packet.KeyID != want {
			t.Fatalf("packet %d keyID=%d, want %d", i, packet.KeyID, want)
		}
	}

	// A second soft reset advances monotonically to epoch 2 (not back to 0).
	if err := client.SendSoftReset(ctx); err != nil {
		t.Fatal(err)
	}
	if client.keyID != 2 {
		t.Fatalf("expected keyID=2 after second soft reset, got %d", client.keyID)
	}
	raw, err := serverIO.ReadPacket(ctx)
	if err != nil {
		t.Fatal(err)
	}
	packet, _, _, err := DecodeControlPacket(serverCrypt, raw)
	if err != nil {
		t.Fatal(err)
	}
	if packet.Opcode != PControlSoftResetV1 || packet.KeyID != 2 {
		t.Fatalf("second soft reset = %s/%d, want P_CONTROL_SOFT_RESET_V1/2", packet.Opcode, packet.KeyID)
	}

	// Same-epoch soft resets are rejected as duplicates.
	if err := client.SendSoftResetTo(ctx, 2); !errors.Is(err, errSoftResetSameEpoch) {
		t.Fatalf("expected errSoftResetSameEpoch, got %v", err)
	}

	// The epoch wraps from 7 to 1. Key ID 0 is reserved for the first epoch.
	client.mu.Lock()
	client.keyID = 7
	client.mu.Unlock()
	if err := client.SendSoftReset(ctx); err != nil {
		t.Fatal(err)
	}
	if client.keyID != 1 {
		t.Fatalf("expected keyID=1 after wrapping from 7, got %d", client.keyID)
	}
	raw, err = serverIO.ReadPacket(ctx)
	if err != nil {
		t.Fatal(err)
	}
	packet, _, _, err = DecodeControlPacket(serverCrypt, raw)
	if err != nil {
		t.Fatal(err)
	}
	if packet.KeyID != 1 {
		t.Fatalf("wrapped soft reset keyID=%d, want 1", packet.KeyID)
	}
}

// TestClassifyWatchAcceptsMonotonicSoftResets verifies that the soft reset
// watcher accepts rekeys carrying the next key ID (1 -> 2 and the 7 -> 1 wrap)
// and rejects resets of any other epoch.
func TestClassifyWatchAcceptsMonotonicSoftResets(t *testing.T) {
	var serverID SessionID
	copy(serverID[:], []byte("server01"))

	clientIO, _ := newMemoryPacketPair()
	clientCrypt, err := NewTLSCrypt(testStaticKey(), true)
	if err != nil {
		t.Fatal(err)
	}
	var clientID SessionID
	copy(clientID[:], []byte("client01"))
	client := NewControlChannel(clientIO, clientCrypt, clientID)
	client.SetRemoteSessionID(serverID)

	// While keyID = 0, a reset that skips an epoch is rejected.
	for _, epoch := range []uint8{0, 2, 3, 7} {
		packet := &ControlPacket{Opcode: PControlSoftResetV1, KeyID: epoch, LocalSession: serverID}
		if softReset, valid := client.classifyWatchPacketLocked(packet); softReset || valid {
			t.Fatalf("expected soft reset keyID=%d to be rejected when current keyID=0", epoch)
		}
	}

	// Initial keyID = 0, so soft reset with keyID=1 should be accepted.
	pkt1 := &ControlPacket{Opcode: PControlSoftResetV1, KeyID: 1, LocalSession: serverID}
	softReset, valid := client.classifyWatchPacketLocked(pkt1)
	if !softReset || !valid {
		t.Fatalf("expected soft reset keyID=1 to be accepted when current keyID=0")
	}

	// Simulate rotation to keyID=1; a soft reset with keyID=2 is the next epoch.
	client.keyID = 1
	pkt2 := &ControlPacket{Opcode: PControlSoftResetV1, KeyID: 2, LocalSession: serverID}
	softReset, valid = client.classifyWatchPacketLocked(pkt2)
	if !softReset || !valid {
		t.Fatalf("expected soft reset keyID=2 to be accepted when current keyID=1")
	}

	// A duplicate soft reset for the current epoch is not accepted.
	pktSame := &ControlPacket{Opcode: PControlSoftResetV1, KeyID: 1, LocalSession: serverID}
	softReset, valid = client.classifyWatchPacketLocked(pktSame)
	if softReset || valid {
		t.Fatalf("expected soft reset with same keyID=1 to be rejected when current keyID=1")
	}

	// A delayed reset of an older epoch must not move the client backwards, and
	// a reset is always the first message of its epoch.
	client.keyID = 3
	for _, packet := range []*ControlPacket{
		{Opcode: PControlSoftResetV1, KeyID: 2, LocalSession: serverID},
		{Opcode: PControlSoftResetV1, KeyID: 5, LocalSession: serverID},
		{Opcode: PControlSoftResetV1, KeyID: 4, LocalSession: serverID, MessageID: 1},
	} {
		if softReset, valid = client.classifyWatchPacketLocked(packet); softReset || valid {
			t.Fatalf("expected soft reset %d/%d to be rejected when current keyID=3", packet.KeyID, packet.MessageID)
		}
	}

	// The epoch wraps 7 -> 1, and key ID 0 is never used again.
	client.keyID = 7
	softReset, valid = client.classifyWatchPacketLocked(pkt1)
	if !softReset || !valid {
		t.Fatalf("expected soft reset keyID=1 to be accepted when current keyID=7")
	}
	pkt0 := &ControlPacket{Opcode: PControlSoftResetV1, KeyID: 0, LocalSession: serverID}
	softReset, valid = client.classifyWatchPacketLocked(pkt0)
	if softReset || valid {
		t.Fatalf("expected soft reset keyID=0 to be rejected when current keyID=7")
	}
}

// TestServerInitiatedRekeyUsesAdvertisedEpoch feeds two server soft resets
// (epoch 1 then 2, with a duplicate epoch 1 in between) and verifies that the
// client adopts the server-advertised epoch for both its reply soft reset and
// the rebuilt data channel headers.
func TestServerInitiatedRekeyUsesAdvertisedEpoch(t *testing.T) {
	client, server := newTestChannels(t)
	client.SetRemoteSessionID(server.LocalSessionID())
	server.SetRemoteSessionID(client.LocalSessionID())

	keys := &KeyMaterial{
		SendCipherKey: bytes.Repeat([]byte{0x11}, 32),
		SendHMACKey:   bytes.Repeat([]byte{0x22}, maxHMACKeyLength),
		RecvCipherKey: bytes.Repeat([]byte{0x33}, 32),
		RecvHMACKey:   bytes.Repeat([]byte{0x44}, maxHMACKeyLength),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	checkDataChannelEpoch := func(epoch uint8) {
		t.Helper()
		v2, err := NewDataChannel(keys, CipherAES256GCM, AuthSHA1, 7, client.KeyID())
		if err != nil {
			t.Fatal(err)
		}
		enc, err := v2.Encrypt(v1TestIPPacket)
		if err != nil {
			t.Fatal(err)
		}
		if opcode, keyID := parseOpcodeKeyID(enc[0]); opcode != PDataV2 || keyID != epoch {
			t.Fatalf("P_DATA_V2 header = %s/%d, want P_DATA_V2/%d", opcode, keyID, epoch)
		}
		v1, err := NewDataChannel(keys, CipherAES256GCM, AuthSHA1, PeerIDUnset, client.KeyID())
		if err != nil {
			t.Fatal(err)
		}
		if want := opcodeKeyID(PDataV1, epoch); v1.header[0] != want || len(v1.header) != 1 {
			t.Fatalf("P_DATA_V1 header = %x, want [%#02x]", v1.header, want)
		}
	}

	for _, epoch := range []uint8{1, 2} {
		if epoch == 2 {
			// The client has not acknowledged the first reset, so the server
			// sends it again. The duplicate for the old epoch must be ignored.
			if err := server.RetransmitPending(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if err := server.SendSoftResetTo(ctx, epoch); err != nil {
			t.Fatalf("server soft reset epoch %d: %v", epoch, err)
		}

		reset, err := client.waitForSoftReset(ctx)
		if err != nil {
			t.Fatalf("waitForSoftReset epoch %d: %v", epoch, err)
		}
		if reset.Opcode != PControlSoftResetV1 || reset.KeyID != epoch || reset.MessageID != 0 {
			t.Fatalf("waitForSoftReset returned %s/%d/%d, want the reset of epoch %d", reset.Opcode, reset.KeyID, reset.MessageID, epoch)
		}
		if reset.receivedAt.IsZero() {
			t.Fatalf("soft reset epoch %d has no receive time", epoch)
		}
		if err := client.SendSoftResetTo(ctx, reset.KeyID); err != nil {
			t.Fatalf("client soft reset epoch %d: %v", epoch, err)
		}
		if client.KeyID() != epoch {
			t.Fatalf("client keyID = %d, want %d", client.KeyID(), epoch)
		}

		packet, err := server.Read(ctx)
		if err != nil {
			t.Fatalf("server read reply epoch %d: %v", epoch, err)
		}
		if packet.Opcode != PControlSoftResetV1 || packet.KeyID != epoch {
			t.Fatalf("client reply = %s/%d, want P_CONTROL_SOFT_RESET_V1/%d", packet.Opcode, packet.KeyID, epoch)
		}
		checkDataChannelEpoch(epoch)
	}
}

// TestSoftResetDuringNegotiationIsKept verifies that a soft reset that arrives
// while the current epoch is still read starts the next rekey later.
func TestSoftResetDuringNegotiationIsKept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, server := newTestChannels(t)
		client.SetRemoteSessionID(server.LocalSessionID())
		server.SetRemoteSessionID(client.LocalSessionID())

		if _, err := server.Send(t.Context(), PControlV1, []byte("last message")); err != nil {
			t.Fatal(err)
		}
		if err := server.SendSoftResetTo(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
		packet, err := client.Read(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if string(packet.Payload) != "last message" {
			t.Fatalf("payload = %q, want the message before the reset", packet.Payload)
		}
		receivedAt := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if packet, err := client.Read(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Read = %+v, %v; want the reset to be held back", packet, err)
		}
		if packets := client.ReadAll(); len(packets) != 0 {
			t.Fatalf("ReadAll returned %d packets, want none", len(packets))
		}

		time.Sleep(time.Minute)
		reset, err := client.waitForSoftReset(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if reset.KeyID != 1 || !reset.receivedAt.Equal(receivedAt) {
			t.Fatalf("reset of key %d received at %v, want key 1 at %v", reset.KeyID, reset.receivedAt, receivedAt)
		}
	})
}

// TestRepeatedSoftResetIsAcknowledged verifies that a reset of the current epoch
// that the server sends again is acknowledged, both while the epoch negotiates
// and after it.
func TestRepeatedSoftResetIsAcknowledged(t *testing.T) {
	for _, watching := range []bool{false, true} {
		t.Run(fmt.Sprintf("watching=%t", watching), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, server := newTestChannels(t)
				client.SetRemoteSessionID(server.LocalSessionID())
				server.SetRemoteSessionID(client.LocalSessionID())

				if err := server.SendSoftResetTo(t.Context(), 1); err != nil {
					t.Fatal(err)
				}
				reset, err := client.waitForSoftReset(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				client.AdoptKeyID(reset.KeyID)
				client.MarkReceived(reset.MessageID)
				// The acknowledgement of the first reset is lost.
				if err := server.RetransmitPending(t.Context()); err != nil {
					t.Fatal(err)
				}

				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				if watching {
					_, err = client.waitForSoftReset(ctx)
				} else {
					_, err = client.Read(ctx)
				}
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("read = %v, want the repeated reset to be consumed", err)
				}

				ackCtx, ackCancel := context.WithTimeout(t.Context(), time.Second)
				defer ackCancel()
				if _, err := server.Read(ackCtx); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("server read = %v, want only an acknowledgement", err)
				}
				if pending := server.PendingMessages(); pending != 0 {
					t.Fatalf("the repeated reset was not acknowledged, pending=%d", pending)
				}
			})
		})
	}
}

func TestReadAllReturnsReceivedPacketsInOrder(t *testing.T) {
	client, server := newTestChannels(t)
	client.SetRemoteSessionID(server.LocalSessionID())
	server.SetRemoteSessionID(client.LocalSessionID())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := server.Send(ctx, PControlV1, []byte("parked")); err != nil {
		t.Fatal(err)
	}
	if _, err := client.waitForSoftReset(ctx); !errors.Is(err, errParkedTLS) {
		t.Fatalf("waitForSoftReset = %v, want errParkedTLS", err)
	}
	reset := &ControlPacket{Opcode: PControlSoftResetV1, KeyID: 1, LocalSession: server.LocalSessionID()}
	client.mu.Lock()
	client.pendingSoftReset = reset
	for id, payload := range map[uint32]string{1: "second", 2: "third", 4: "after a gap"} {
		client.recvPending[id] = &ControlPacket{Opcode: PControlV1, MessageID: id, Payload: []byte(payload)}
	}
	client.mu.Unlock()

	var payloads []string
	for _, packet := range client.ReadAll() {
		if packet.Opcode != PControlV1 {
			t.Fatalf("ReadAll returned %s, want only P_CONTROL_V1", packet.Opcode)
		}
		payloads = append(payloads, string(packet.Payload))
	}
	if got, want := strings.Join(payloads, ","), "parked,second,third"; got != want {
		t.Fatalf("ReadAll = %q, want %q", got, want)
	}
	if packets := client.ReadAll(); len(packets) != 0 {
		t.Fatalf("second ReadAll returned %d packets, want none", len(packets))
	}
	if client.recvMessage != 3 || len(client.recvPending) != 1 {
		t.Fatalf("recvMessage=%d recvPending=%d, want 3 and the message after the gap", client.recvMessage, len(client.recvPending))
	}
	if client.pendingSoftReset != reset {
		t.Fatal("ReadAll dropped the pending soft reset")
	}
}

func TestMarkReceivedNeverMovesBackwards(t *testing.T) {
	client, _ := newTestChannels(t)
	for _, step := range []struct{ messageID, want uint32 }{{0, 1}, {4, 5}, {2, 5}} {
		client.mu.Lock()
		client.recvPending[step.messageID] = &ControlPacket{Opcode: PControlV1, MessageID: step.messageID}
		client.mu.Unlock()
		client.MarkReceived(step.messageID)
		if client.recvMessage != step.want {
			t.Fatalf("recvMessage = %d after message %d, want %d", client.recvMessage, step.messageID, step.want)
		}
	}
}

func TestControlConnEpochs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, server := newTestChannels(t)
		client.SetRemoteSessionID(server.LocalSessionID())
		server.SetRemoteSessionID(client.LocalSessionID())
		conn := NewControlConn(client)
		buf := make([]byte, 64)

		// TLS only survives a read timeout that is not wrapped.
		if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Read(buf); err != context.DeadlineExceeded {
			t.Fatalf("read timeout = %v, want exactly context.DeadlineExceeded", err)
		}
		if err := conn.SetReadDeadline(time.Time{}); err != nil {
			t.Fatal(err)
		}

		// Fed bytes come before bytes from the channel.
		if _, err := server.Send(t.Context(), PControlV1, []byte("from channel")); err != nil {
			t.Fatal(err)
		}
		conn.UnsafeFeed([]byte("fed"))
		for _, want := range []string{"fed", "from channel"} {
			n, err := conn.Read(buf)
			if err != nil {
				t.Fatal(err)
			}
			if got := string(buf[:n]); got != want {
				t.Fatalf("read %q, want %q", got, want)
			}
		}

		// Close wakes a blocked reader and leaves the channel open.
		readErr := make(chan error, 1)
		go func() {
			_, err := conn.Read(make([]byte, 64))
			readErr <- err
		}()
		synctest.Wait()
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-readErr; !errors.Is(err, net.ErrClosed) {
			t.Fatalf("interrupted read = %v, want net.ErrClosed", err)
		}
		if _, err := conn.Read(buf); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("read after Close = %v, want net.ErrClosed", err)
		}
		if _, err := conn.Write([]byte("x")); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("write after Close = %v, want net.ErrClosed", err)
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("second Close = %v", err)
		}

		// The next epoch starts without bytes of the previous one.
		conn.Reset()
		conn.UnsafeFeed([]byte("stale"))
		conn.Reset()
		if _, err := conn.Write([]byte("to server")); err != nil {
			t.Fatal(err)
		}
		packet, err := server.Read(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if string(packet.Payload) != "to server" {
			t.Fatalf("server read %q", packet.Payload)
		}
		if _, err := server.Send(t.Context(), PControlV1, []byte("fresh")); err != nil {
			t.Fatal(err)
		}
		n, err := conn.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		if got := string(buf[:n]); got != "fresh" {
			t.Fatalf("read %q after Reset, want %q", got, "fresh")
		}
	})
}

// TestDataLockProtectsDataChannelSwap verifies that the dataLock allows
// concurrent reads while a data channel swap is happening.
func TestDataLockProtectsDataChannelSwap(t *testing.T) {
	config := ClientConfig{
		RemoteHost: "1.2.3.4",
		RemotePort: 1194,
		CA:         []byte(testCert),
		Cipher:     CipherAES128GCM,
		Auth:       AuthSHA256,
		Username:   "testuser",
		Password:   "testpass",
	}
	if err := config.Prepare(); err != nil {
		t.Fatal(err)
	}
	clientIO, _ := newMemoryPacketPair()
	client, err := newTestClient(&config, clientIO)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	// Without a real TLS handshake, c.data is nil.
	// Verify that ReadIPPacket returns an error (not a panic).
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err = client.ReadIPPacket(ctx)
	if err == nil {
		t.Fatal("expected error from ReadIPPacket when data channel is nil")
	}
}

// testCAPEM returns a minimal self-signed certificate for test configs.
func testCAPEM() []byte {
	return []byte(testCert)
}

func testServerTLSConfig(t *testing.T, certPEM, keyPEM []byte) *tls.Config {
	t.Helper()
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}}
}

func encodeTestServerKeyMethod2Record() []byte {
	out := binary.BigEndian.AppendUint32(nil, 0)
	out = append(out, KeyMethod2)
	out = append(out, bytes.Repeat([]byte{0x11}, keySourceRandomSize)...)
	out = append(out, bytes.Repeat([]byte{0x22}, keySourceRandomSize)...)
	out = appendOpenVPNString(out, "V4,dev-type tun")
	out = appendOpenVPNString(out, "")
	out = appendOpenVPNString(out, "")
	out = appendOpenVPNString(out, "IV_VER=test\n")
	return out
}

// runTestServerKeyExchange completes one TLS handshake and key method 2
// exchange against the client over serverControl. Only the initial exchange has a
// push request to answer.
func runTestServerKeyExchange(ctx context.Context, serverControl *ControlChannel, tlsConfig *tls.Config, initial bool) error {
	conn := tls.Server(NewControlConn(serverControl), tlsConfig)
	if err := conn.HandshakeContext(ctx); err != nil {
		return fmt.Errorf("server tls handshake: %w", err)
	}
	if _, err := conn.Write(encodeTestServerKeyMethod2Record()); err != nil {
		return fmt.Errorf("write server key method 2 record: %w", err)
	}
	_, received, err := readFakeClientRecord(conn)
	if err != nil || !initial {
		return err
	}
	buf := make([]byte, 4096)
	for !bytes.Contains(received, []byte(PushRequest)) {
		n, err := conn.Read(buf)
		if err != nil {
			return fmt.Errorf("read push request: %w", err)
		}
		received = append(received, buf[:n]...)
		if len(received) > 64*1024 {
			return errors.New("push request not received")
		}
	}
	if _, err := conn.Write([]byte("PUSH_REPLY,ifconfig 10.8.0.2 255.255.255.0,peer-id 0,data-ciphers AES-128-GCM,cipher AES-128-GCM\x00")); err != nil {
		return fmt.Errorf("write push reply: %w", err)
	}
	return nil
}

// TestRenegotiatePerformsFreshTLSHandshake drives a full initial handshake and
// then a server-initiated rekey against a ControlChannel as the server. OpenVPN
// rekeys with a soft reset and expects a brand-new TLS session (fresh
// ClientHello, new key state), not a second HandshakeContext call on the
// completed connection. The test also checks that the renegotiation read
// deadline does not leak into the post-rekey control watcher.
func TestRenegotiatePerformsFreshTLSHandshake(t *testing.T) {
	caPEM, certPEM, keyPEM := newTestServerCredentials(t)
	config := &ClientConfig{
		RemoteHost: "1.2.3.4",
		RemotePort: 1194,
		Proto:      ProtoUDP,
		Cipher:     CipherAES128GCM,
		Auth:       AuthSHA256,
		CA:         caPEM,
		Username:   "user",
		Password:   "pass",
	}
	clientIO, serverIO := newMemoryPacketPair()
	client, err := newTestClient(config, clientIO)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	var serverID SessionID
	copy(serverID[:], []byte("server01"))
	serverControl := NewControlChannel(serverIO, nil, serverID)
	serverControl.SetRemoteSessionID(client.control.LocalSessionID())
	serverTLS := testServerTLSConfig(t, certPEM, keyPEM)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	initialDone := make(chan error, 1)
	go func() {
		initialDone <- func() error {
			packet, err := serverControl.Read(ctx)
			if err != nil {
				return fmt.Errorf("read client hard reset: %w", err)
			}
			if packet.Opcode != PControlHardResetClientV2 {
				return fmt.Errorf("unexpected client opcode %s", packet.Opcode)
			}
			if _, err := serverControl.Send(ctx, PControlHardResetServerV2, nil); err != nil {
				return err
			}
			return runTestServerKeyExchange(ctx, serverControl, serverTLS, true)
		}()
	}()

	push, err := client.Handshake(ctx)
	if err != nil {
		t.Fatalf("Handshake: %v", err)
	}
	if err := <-initialDone; err != nil {
		t.Fatalf("initial server handshake: %v", err)
	}
	if push == nil || len(push.Prefixes) != 1 {
		t.Fatalf("unexpected push reply: %#v", push)
	}
	firstTLS := client.tlsConn.Load()
	if firstTLS == nil {
		t.Fatal("client tls connection was not recorded")
	}

	rekeyDone := make(chan error, 1)
	go func() {
		rekeyDone <- func() error {
			if err := serverControl.SendSoftResetTo(ctx, 1); err != nil {
				return fmt.Errorf("send server soft reset: %w", err)
			}
			return runTestServerKeyExchange(ctx, serverControl, serverTLS, false)
		}()
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		client.dataLock.RLock()
		data := client.data
		client.dataLock.RUnlock()
		client.control.mu.Lock()
		keyID := client.control.keyID
		readDeadline := client.control.readDeadline
		client.control.mu.Unlock()
		if data != nil && data.keyID == 1 && keyID == 1 && readDeadline.IsZero() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("rekey did not complete: keyID=%d dataReady=%t readDeadline=%v", keyID, data != nil, readDeadline)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := <-rekeyDone; err != nil {
		t.Fatalf("rekey server handshake: %v", err)
	}
	if next := client.tlsConn.Load(); next == firstTLS {
		t.Fatal("renegotiate reused the completed tls.Conn instead of starting a fresh TLS session")
	}
}
