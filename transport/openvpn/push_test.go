package openvpn

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestPushReplyAuthToken(t *testing.T) {
	const user = "token@example"
	tests := []struct {
		name     string
		options  string
		wantUser string
		wantPass string
		wantOK   bool
	}{
		{name: "no token", options: "ping 10"},
		{name: "token only", options: "auth-token SESS_ID_abc", wantPass: "SESS_ID_abc", wantOK: true},
		{
			name:     "token and user",
			options:  "auth-token-user " + base64.StdEncoding.EncodeToString([]byte(user)) + ",auth-token pass",
			wantUser: user,
			wantPass: "pass",
			wantOK:   true,
		},
		{
			name:     "user without padding",
			options:  "auth-token pass,auth-token-user " + base64.RawStdEncoding.EncodeToString([]byte(user)),
			wantUser: user,
			wantPass: "pass",
			wantOK:   true,
		},
		{name: "user without token", options: "auth-token-user " + base64.StdEncoding.EncodeToString([]byte(user))},
		{name: "options without a value", options: "auth-token,auth-token-user"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// A rekey pushes a token without the tunnel address.
			reply, err := parsePushReplyInner("PUSH_REPLY," + test.options + "\x00")
			if err != nil {
				t.Fatal(err)
			}
			user, pass, ok := reply.AuthToken()
			if user != test.wantUser || pass != test.wantPass || ok != test.wantOK {
				t.Fatalf("AuthToken() = %q, %q, %t; want %q, %q, %t", user, pass, ok, test.wantUser, test.wantPass, test.wantOK)
			}
		})
	}

	if _, _, ok := (*PushReply)(nil).AuthToken(); ok {
		t.Fatal("a nil reply has a token")
	}
}

func TestPushReplyContinuation(t *testing.T) {
	for option, want := range map[string]int{
		"ping 10":             0,
		"push-continuation 0": 0,
		"push-continuation 1": 1,
		"push-continuation 2": 2,
	} {
		reply, err := parsePushReplyInner("PUSH_REPLY," + option)
		if err != nil {
			t.Fatalf("%s: %v", option, err)
		}
		if reply.PushContinuation != want {
			t.Fatalf("%s: PushContinuation = %d, want %d", option, reply.PushContinuation, want)
		}
	}
}

func TestPushReplyRejectsMalformedOptions(t *testing.T) {
	for option, want := range map[string]string{
		"auth-token-user !!!":   "auth-token-user",
		"push-continuation":     "push-continuation",
		"push-continuation 3":   "push-continuation",
		"push-continuation -1":  "push-continuation",
		"push-continuation 1 2": "push-continuation",
		"push-continuation x":   "push-continuation",
	} {
		reply, err := parsePushReplyInner("PUSH_REPLY,ifconfig 10.8.0.2 255.255.255.0," + option)
		if err == nil {
			t.Fatalf("%s: accepted as %+v", option, reply)
		}
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: error = %v, want it to name %s", option, err, want)
		}
	}
}
