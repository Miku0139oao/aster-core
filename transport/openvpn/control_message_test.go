package openvpn

import (
	"bytes"
	"errors"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestConsumeControlMessages(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		complete bool
		rest     string
		pending  bool
		cipher   string
	}{
		{name: "nothing"},
		{name: "incomplete message", input: "PUSH_REPLY,cipher AES-128-GCM", rest: "PUSH_REPLY,cipher AES-128-GCM"},
		{name: "other messages", input: "INFO_PRE,x\x00INFO,y\x00CR_RESPONSE,z\x00\x00"},
		{name: "reply", input: "PUSH_REPLY,cipher AES-128-GCM\x00", complete: true, cipher: "AES-128-GCM"},
		{name: "reply after other messages", input: "INFO,x\x00AUTH_PENDING\x00PUSH_REPLY,cipher AES-128-GCM\x00INFO", complete: true, rest: "INFO", pending: true, cipher: "AES-128-GCM"},
		{name: "deferred login", input: "AUTH_PENDING,timeout 5\x00PUSH", rest: "PUSH", pending: true},
		{name: "first segment", input: "PUSH_REPLY,cipher AES-128-GCM,push-continuation 2\x00", cipher: "AES-128-GCM"},
		{name: "both segments", input: "PUSH_REPLY,cipher AES-128-GCM,push-continuation 2\x00PUSH_REPLY,push-continuation 1\x00", complete: true, cipher: "AES-128-GCM"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reply, rest, complete, err := consumeControlMessages([]byte(test.input))
			if err != nil {
				t.Fatal(err)
			}
			if complete != test.complete || string(rest) != test.rest {
				t.Fatalf("complete = %t with rest %q, want %t with rest %q", complete, rest, test.complete, test.rest)
			}
			if reply == nil {
				if test.pending || test.cipher != "" {
					t.Fatal("no reply was returned")
				}
				return
			}
			if reply.AuthPending != test.pending || reply.Cipher != test.cipher {
				t.Fatalf("pending = %t and cipher = %q, want %t and %q", reply.AuthPending, reply.Cipher, test.pending, test.cipher)
			}
		})
	}
}

func TestConsumeControlMessagesErrors(t *testing.T) {
	malformed := errors.New("any other error")
	tests := []struct {
		name  string
		input string
		want  error
		text  string
	}{
		{"authentication failed", "AUTH_FAILED,account expired\x00", errAuthFailed, "account expired"},
		{"after a reply", "PUSH_REPLY,cipher AES-128-GCM\x00AUTH_FAILED\x00", errAuthFailed, "AUTH_FAILED"},
		{"restart", "INFO,x\x00RESTART,maintenance\x00", errControlTerminated, "maintenance"},
		{"halt", "HALT\x00", errControlTerminated, "HALT"},
		{"exit", "EXIT\x00", errControlTerminated, "EXIT"},
		{"malformed reply", "PUSH_REPLY,peer-id x\x00", malformed, "peer-id"},
		{"control characters", "AUTH_FAILED,a\nb\x00", errAuthFailed, `a\nb`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reply, _, complete, err := consumeControlMessages([]byte(test.input))
			if err == nil || reply != nil || complete {
				t.Fatalf("got %+v, complete = %t, %v; want only an error", reply, complete, err)
			}
			if test.want != malformed && !errors.Is(err, test.want) {
				t.Fatalf("error = %v, want %v", err, test.want)
			}
			if !strings.Contains(err.Error(), test.text) {
				t.Fatalf("error = %v, want it to contain %q", err, test.text)
			}
		})
	}

	_, _, _, err := consumeControlMessages([]byte("AUTH_FAILED," + strings.Repeat("x", 100_000) + "\x00"))
	if !errors.Is(err, errAuthFailed) || len(err.Error()) > 2*maxControlReasonLength {
		t.Fatalf("error has %d bytes, want the server text to be cut", len(err.Error()))
	}
}

func TestParseAuthPending(t *testing.T) {
	for message, want := range map[string]time.Duration{
		"AUTH_PENDING":                                 authDeferredExpire,
		"AUTH_PENDING,timeout 5":                       5 * time.Second,
		"AUTH_PENDING,timeout 0":                       0,
		"AUTH_PENDING,other,timeout 7":                 7 * time.Second,
		"AUTH_PENDING,timeout":                         authDeferredExpire,
		"AUTH_PENDING,timeout -5":                      authDeferredExpire,
		"AUTH_PENDING,timeout soon":                    authDeferredExpire,
		"AUTH_PENDING,timeout 86400":                   authPendingMaxTimeout,
		"AUTH_PENDING,timeout 99999999999999999999999": authPendingMaxTimeout,
	} {
		reply := parseAuthPending(message)
		if !reply.AuthPending || reply.HasPushReply || reply.AuthPendingTimeout != want {
			t.Errorf("parseAuthPending(%q) = %+v, want a timeout of %v", message, reply, want)
		}
	}
}

func TestMergePushReply(t *testing.T) {
	parse := func(message string) *PushReply {
		t.Helper()
		reply, err := parsePushReplyInner(message)
		if err != nil {
			t.Fatal(err)
		}
		return reply
	}
	merged := parse("PUSH_REPLY,ifconfig 10.8.0.2 255.255.255.0,route 10.9.0.0 255.255.0.0,dhcp-option DNS 10.8.0.1,peer-id 7,auth-token first,redirect-gateway def1,push-continuation 2")
	merged = mergePushReply(merged, parseAuthPending("AUTH_PENDING,timeout 5"))
	merged = mergePushReply(merged, parse("PUSH_REPLY,route 10.9.0.0 255.255.0.0,route 10.10.0.0 255.255.0.0,cipher AES-256-GCM,auth-token second,push-continuation 1"))
	merged = mergePushReply(merged, nil)
	merged.Raw = ""

	want := &PushReply{
		Prefixes:           []netip.Prefix{netip.MustParsePrefix("10.8.0.2/24")},
		Routes:             []netip.Prefix{netip.MustParsePrefix("10.9.0.0/16"), netip.MustParsePrefix("10.10.0.0/16")},
		DNS:                []netip.Addr{netip.MustParseAddr("10.8.0.1")},
		PeerID:             7,
		Redirect:           true,
		Cipher:             "AES-256-GCM",
		AuthTokenPass:      "second",
		PushContinuation:   1,
		HasPushReply:       true,
		AuthPending:        true,
		AuthPendingTimeout: 5 * time.Second,
	}
	if !reflect.DeepEqual(merged, want) {
		t.Fatalf("merged reply = %+v, want %+v", merged, want)
	}
	if reply := mergePushReply(nil, nil); reply != nil {
		t.Fatalf("merging nothing = %+v, want nil", reply)
	}
}

func TestAppendTLSControlIsBounded(t *testing.T) {
	buf := make([]byte, maxTLSControlBuffer-1)
	full, err := appendTLSControl(buf, []byte{1})
	if err != nil || len(full) != maxTLSControlBuffer {
		t.Fatalf("append up to the limit = %d bytes, %v", len(full), err)
	}
	if _, err := appendTLSControl(full, []byte{1}); err == nil {
		t.Fatal("append beyond the limit succeeded")
	}
	if got, err := appendTLSControl(nil, []byte("text")); err != nil || !bytes.Equal(got, []byte("text")) {
		t.Fatalf("append = %q, %v", got, err)
	}
}
