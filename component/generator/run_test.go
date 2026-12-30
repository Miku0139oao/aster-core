package generator

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/Miku0139oao/aster-core/common/utils"
	"github.com/Miku0139oao/aster-core/transport/vless/encryption"
)

func runForTest(args ...string) (string, error) {
	var stdout bytes.Buffer
	err := Run(args, strings.NewReader(""), &stdout)
	return stdout.String(), err
}

func TestRunOutput(t *testing.T) {
	const lazyConfig = `-+\n {6}Lazy-Config {6}\n-+\n` +
		`\[Server\] decryption: "mlkem768x25519plus\.native\.600s\.[\w-]+"\n` +
		`\[Client\] encryption: "mlkem768x25519plus\.native\.0rtt\.[\w-]+"\n`
	testCases := map[string]struct {
		args    []string
		pattern string
	}{
		"uuid": {
			pattern: `[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\n`,
		},
		"ss-password": {
			args:    []string{"256"},
			pattern: `[A-Za-z0-9+/]{43}=\n`,
		},
		"reality-keypair": {
			pattern: `PrivateKey: [\w-]{43}\nPublicKey: [\w-]{43}\n`,
		},
		"wg-keypair": {
			pattern: `PrivateKey: [A-Za-z0-9+/]{43}=\nPublicKey: [A-Za-z0-9+/]{43}=\n`,
		},
		"ech-keypair": {
			args:    []string{"example.com"},
			pattern: `Config: [A-Za-z0-9+/]+=*\nKey: -----BEGIN ECH KEYS-----\n([A-Za-z0-9+/]+=*\n)+-----END ECH KEYS-----\n\n`,
		},
		"vless-mlkem768": {
			pattern: `Seed: [\w-]{86}\nClient: [\w-]+\nHash32: [\w-]{43}\n` + lazyConfig,
		},
		"vless-x25519": {
			pattern: `PrivateKey: [\w-]{43}\nPassword: [\w-]{43}\nHash32: [\w-]{43}\n` + lazyConfig,
		},
		"sudoku-keypair": {
			pattern: `PrivateKey: [0-9a-f]{128}\nPublicKey: [0-9a-f]{64}\n`,
		},
	}
	kinds := Kinds()
	if len(kinds) != len(testCases) {
		t.Fatalf("Kinds() lists %d kinds, want %d", len(kinds), len(testCases))
	}
	for _, kind := range kinds {
		t.Run(kind, func(t *testing.T) {
			tc, ok := testCases[kind]
			if !ok {
				t.Fatalf("no expected output for kind %q", kind)
			}
			output, err := runForTest(append([]string{kind}, tc.args...)...)
			if err != nil {
				t.Fatal(err)
			}
			if !regexp.MustCompile(`^(?:` + tc.pattern + `)$`).MatchString(output) {
				t.Fatalf("unexpected output:\n%s", output)
			}
		})
	}
}

func TestRunShadowsocksPasswordLength(t *testing.T) {
	for bits, size := range map[string]int{"128": 16, "256": 32, "512": 64} {
		output, err := runForTest("ss-password", bits)
		if err != nil {
			t.Fatalf("ss-password %s: %v", bits, err)
		}
		password, ok := strings.CutSuffix(output, "\n")
		if !ok {
			t.Fatalf("ss-password %s: output does not end with a newline", bits)
		}
		decoded, err := base64.StdEncoding.DecodeString(password)
		if err != nil {
			t.Fatalf("ss-password %s: %v", bits, err)
		}
		if len(decoded) != size {
			t.Fatalf("ss-password %s decoded to %d bytes, want %d", bits, len(decoded), size)
		}
	}
}

func TestRunUsesGivenVlessKey(t *testing.T) {
	seed := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, encryption.MLKEM768SeedLength))
	seedBase64, clientBase64, seedHash32, err := encryption.GenMLKEM768(seed)
	if err != nil {
		t.Fatal(err)
	}
	privateKey := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, encryption.X25519PrivateKeySize))
	privateKeyBase64, passwordBase64, keyHash32, err := encryption.GenX25519(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	testCases := []struct {
		args []string
		want string
	}{
		{
			args: []string{"vless-mlkem768", seed, "ignored"},
			want: "Seed: " + seedBase64 + "\n" +
				"Client: " + clientBase64 + "\n" +
				"Hash32: " + seedHash32 + "\n" +
				"-----------------------\n" +
				"      Lazy-Config      \n" +
				"-----------------------\n" +
				"[Server] decryption: \"mlkem768x25519plus.native.600s." + seedBase64 + "\"\n" +
				"[Client] encryption: \"mlkem768x25519plus.native.0rtt." + clientBase64 + "\"\n",
		},
		{
			args: []string{"vless-x25519", privateKey, "ignored"},
			want: "PrivateKey: " + privateKeyBase64 + "\n" +
				"Password: " + passwordBase64 + "\n" +
				"Hash32: " + keyHash32 + "\n" +
				"-----------------------\n" +
				"      Lazy-Config      \n" +
				"-----------------------\n" +
				"[Server] decryption: \"mlkem768x25519plus.native.600s." + privateKeyBase64 + "\"\n" +
				"[Client] encryption: \"mlkem768x25519plus.native.0rtt." + passwordBase64 + "\"\n",
		},
	}
	for _, tc := range testCases {
		output, err := runForTest(tc.args...)
		if err != nil {
			t.Fatalf("%s: %v", tc.args[0], err)
		}
		if output != tc.want {
			t.Fatalf("%s printed:\n%s\nwant:\n%s", tc.args[0], output, tc.want)
		}
	}
}

func TestRunIgnoresExtraArguments(t *testing.T) {
	for _, args := range [][]string{
		{"uuid", "extra"},
		{"reality-keypair", "extra"},
		{"wg-keypair", "extra"},
		{"ech-keypair", "example.com", "extra"},
		{"sudoku-keypair", "extra"},
	} {
		output, err := runForTest(args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if output == "" {
			t.Fatalf("%v printed nothing", args)
		}
	}
}

func TestRunUsageErrors(t *testing.T) {
	const (
		fullUsage     = "usage: aster-core generate <kind>\n"
		passwordUsage = "usage: aster-core generate ss-password <128|256|512>"
		echUsage      = "usage: aster-core generate ech-keypair <plain_server_name>"
	)
	testCases := []struct {
		name   string
		args   []string
		prefix string
		exact  bool
	}{
		{name: "no kind", prefix: fullUsage},
		{name: "misspelled kind", args: []string{"uuidd"}, prefix: "unknown kind \"uuidd\" (did you mean \"uuid\"?)\n" + fullUsage},
		{name: "kind with other separators", args: []string{"WG_KeyPair"}, prefix: "unknown kind \"WG_KeyPair\" (did you mean \"wg-keypair\"?)\n" + fullUsage},
		{name: "unrelated kind", args: []string{"certificate"}, prefix: "unknown kind \"certificate\"\n" + fullUsage},
		{name: "empty kind", args: []string{""}, prefix: "unknown kind \"\"\n" + fullUsage},
		{name: "password without size", args: []string{"ss-password"}, prefix: passwordUsage, exact: true},
		{name: "password with other size", args: []string{"ss-password", "192"}, prefix: passwordUsage, exact: true},
		{name: "password with text size", args: []string{"ss-password", "long"}, prefix: passwordUsage, exact: true},
		{name: "password with extra argument", args: []string{"ss-password", "128", "256"}, prefix: passwordUsage, exact: true},
		{name: "ech without server name", args: []string{"ech-keypair"}, prefix: echUsage, exact: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			output, err := runForTest(tc.args...)
			var usageErr *utils.UsageError
			if !errors.As(err, &usageErr) {
				t.Fatalf("got error %v, want a usage error", err)
			}
			if output != "" {
				t.Fatalf("printed %q on a usage error", output)
			}
			if !strings.HasPrefix(usageErr.Message, tc.prefix) {
				t.Fatalf("message is %q, want prefix %q", usageErr.Message, tc.prefix)
			}
			if tc.exact {
				if usageErr.Message != tc.prefix {
					t.Fatalf("message is %q, want %q", usageErr.Message, tc.prefix)
				}
				return
			}
			for _, kind := range Kinds() {
				if !strings.Contains(usageErr.Message, "\n  "+kind+" ") {
					t.Fatalf("message does not list %q:\n%s", kind, usageErr.Message)
				}
			}
		})
	}
}

func TestRunRejectsInvalidValues(t *testing.T) {
	const secret = "c2VjcmV0LXZhbHVl"
	for _, args := range [][]string{
		{"vless-mlkem768", secret},
		{"vless-x25519", secret},
		{"ech-keypair", strings.Repeat("a", maxServerNameLength+1)},
	} {
		output, err := runForTest(args...)
		if err == nil {
			t.Fatalf("%s accepted an invalid value", args[0])
		}
		var usageErr *utils.UsageError
		if errors.As(err, &usageErr) {
			t.Fatalf("%s reported an invalid value as a usage error", args[0])
		}
		if strings.Contains(err.Error(), args[1]) {
			t.Fatalf("%s repeats the value in its error: %v", args[0], err)
		}
		if output != "" {
			t.Fatalf("%s printed %q on an error", args[0], output)
		}
	}
	if _, err := runForTest("ech-keypair", strings.Repeat("a", maxServerNameLength)); err != nil {
		t.Fatalf("ech-keypair rejected the longest server name: %v", err)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, io.ErrClosedPipe
}

func TestRunReturnsWriteError(t *testing.T) {
	err := Run([]string{"uuid"}, strings.NewReader(""), failingWriter{})
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("got error %v, want %v", err, io.ErrClosedPipe)
	}
}

func TestMainExitStatus(t *testing.T) {
	const (
		argsEnv    = "ASTER_TEST_GENERATE_ARGS"
		argsPrefix = "args:" // keeps the value non-empty without arguments
	)
	if args, ok := strings.CutPrefix(os.Getenv(argsEnv), argsPrefix); ok {
		Main(strings.Fields(args))
		return
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for args, want := range map[string]int{
		"uuid":             0,
		"vless-x25519 bad": 1,
		"":                 2,
		"uuidd":            2,
	} {
		var stderr bytes.Buffer
		cmd := exec.Command(executable, "-test.run=^TestMainExitStatus$")
		cmd.Env = append(os.Environ(), argsEnv+"="+argsPrefix+args)
		cmd.Stderr = &stderr
		err := cmd.Run()
		var exitErr *exec.ExitError
		if err != nil && !errors.As(err, &exitErr) {
			t.Fatal(err)
		}
		if got := cmd.ProcessState.ExitCode(); got != want {
			t.Errorf("generate %q exited with status %d, want %d; stderr:\n%s", args, got, want, stderr.String())
		}
		if strings.Contains(stderr.String(), "goroutine ") {
			t.Errorf("generate %q printed a stack trace:\n%s", args, stderr.String())
		}
		if want != 0 && stderr.Len() == 0 {
			t.Errorf("generate %q failed without a message", args)
		}
	}
}
