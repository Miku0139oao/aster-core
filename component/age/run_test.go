package age_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/aster-core/common/utils"
	"github.com/Miku0139oao/aster-core/component/age"
)

const plainConfig = "mixed-port: 7890\nmode: rule\n"

func runAge(stdin string, args ...string) (string, error) {
	var stdout bytes.Buffer
	err := age.Run(args, strings.NewReader(stdin), &stdout)
	return stdout.String(), err
}

func newKeyPair(t *testing.T) (secretKey, publicKey string) {
	t.Helper()
	secretKey, publicKey, err := age.GenX25519KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	return secretKey, publicKey
}

func encryptConfig(t *testing.T, publicKey string) string {
	t.Helper()
	encrypted, err := age.EncryptBytes([]byte(plainConfig), publicKey)
	if err != nil {
		t.Fatal(err)
	}
	return string(encrypted)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

// unreadReader fails the test when it is read.
type unreadReader struct {
	t *testing.T
}

func (r unreadReader) Read([]byte) (int, error) {
	r.t.Error("stdin was read before the arguments were checked")
	return 0, io.EOF
}

func TestRunUsageErrors(t *testing.T) {
	const (
		fullUsage    = "usage: aster-core age <command>\n"
		convertUsage = "usage: aster-core age convert <secret_key>"
		decryptUsage = "usage: aster-core age decrypt <secret_key> <source_file|-> <target_file|->"
		encryptUsage = "usage: aster-core age encrypt <public_key> <source_file|-> <target_file|->"
	)
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	testCases := []struct {
		name   string
		args   []string
		prefix string
		exact  bool
	}{
		{name: "no command", prefix: fullUsage},
		{name: "misspelled command", args: []string{"encript"}, prefix: "unknown age command \"encript\" (did you mean \"encrypt\"?)\n" + fullUsage},
		{name: "command with other separators", args: []string{"keygen_pq"}, prefix: "unknown age command \"keygen_pq\" (did you mean \"keygen-pq\"?)\n" + fullUsage},
		{name: "unrelated command", args: []string{"signature"}, prefix: "unknown age command \"signature\"\n" + fullUsage},
		{name: "convert without key", args: []string{"convert"}, prefix: convertUsage, exact: true},
		{name: "decrypt without key", args: []string{"decrypt"}, prefix: decryptUsage, exact: true},
		{name: "decrypt without source", args: []string{"decrypt", "key"}, prefix: decryptUsage, exact: true},
		{name: "decrypt stdin without target", args: []string{"decrypt", "key", "-"}, prefix: decryptUsage, exact: true},
		{name: "decrypt file without target", args: []string{"decrypt", "key", missing}, prefix: decryptUsage, exact: true},
		{name: "encrypt without key", args: []string{"encrypt"}, prefix: encryptUsage, exact: true},
		{name: "encrypt without source", args: []string{"encrypt", "key"}, prefix: encryptUsage, exact: true},
		{name: "encrypt stdin without target", args: []string{"encrypt", "key", "-"}, prefix: encryptUsage, exact: true},
		{name: "encrypt file without target", args: []string{"encrypt", "key", missing}, prefix: encryptUsage, exact: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout bytes.Buffer
			err := age.Run(tc.args, unreadReader{t}, &stdout)
			var usageErr *utils.UsageError
			if !errors.As(err, &usageErr) {
				t.Fatalf("got error %v, want a usage error", err)
			}
			if stdout.Len() != 0 {
				t.Fatalf("printed %q on a usage error", stdout.String())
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
			for _, command := range []string{"keygen", "keygen-pq", "convert", "decrypt", "encrypt"} {
				if !strings.Contains(usageErr.Message, "\n  "+command+" ") {
					t.Fatalf("message does not list %q:\n%s", command, usageErr.Message)
				}
			}
		})
	}
}

func TestRunKeygen(t *testing.T) {
	for command, pattern := range map[string]string{
		"keygen":    `^# created: (\S+)\n# public key: (age1[0-9a-z]+)\n(AGE-SECRET-KEY-1[0-9A-Z]+)\n$`,
		"keygen-pq": `^# created: (\S+)\n# public key: (age1pq1[0-9a-z]+)\n(AGE-SECRET-KEY-PQ-1[0-9A-Z]+)\n$`,
	} {
		t.Run(command, func(t *testing.T) {
			output, err := runAge("", command)
			if err != nil {
				t.Fatal(err)
			}
			match := regexp.MustCompile(pattern).FindStringSubmatch(output)
			if match == nil {
				t.Fatal("output does not have the expected three lines")
			}
			if _, err := time.Parse(time.RFC3339, match[1]); err != nil {
				t.Fatal(err)
			}
			converted, err := runAge("", "convert", match[3])
			if err != nil {
				t.Fatal(err)
			}
			if converted != match[2]+"\n" {
				t.Fatalf("convert printed %q, want the public key %q", converted, match[2])
			}
		})
	}
}

func TestRunConvertSeveralKeys(t *testing.T) {
	firstSecret, firstPublic := newKeyPair(t)
	secondSecret, secondPublic := newKeyPair(t)
	output, err := runAge("", "convert", "# comment\n"+firstSecret+"\n"+secondSecret+"\n")
	if err != nil {
		t.Fatal(err)
	}
	if want := firstPublic + "\n" + secondPublic + "\n"; output != want {
		t.Fatalf("convert printed %q, want %q", output, want)
	}
}

func TestRunRoundTripStdio(t *testing.T) {
	secretKey, publicKey := newKeyPair(t)
	encrypted, err := runAge(plainConfig, "encrypt", publicKey, "-", "-")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(encrypted, age.FileHeader) {
		t.Fatalf("encrypted output starts with %q", encrypted[:min(len(encrypted), 40)])
	}
	decrypted, err := runAge(encrypted, "decrypt", secretKey, "-", "-")
	if err != nil {
		t.Fatal(err)
	}
	if decrypted != plainConfig {
		t.Fatalf("decrypted to %q, want %q", decrypted, plainConfig)
	}
}

func TestRunRoundTripFiles(t *testing.T) {
	secretKey, publicKey := newKeyPair(t)
	dir := t.TempDir()
	source := filepath.Join(dir, "config.yaml")
	encrypted := filepath.Join(dir, "config.age")
	decrypted := filepath.Join(dir, "decrypted.yaml")
	writeFile(t, source, plainConfig)

	for _, args := range [][]string{
		{"encrypt", publicKey, source, encrypted},
		{"decrypt", secretKey, encrypted, decrypted},
	} {
		output, err := runAge("", args...)
		if err != nil {
			t.Fatalf("%s: %v", args[0], err)
		}
		if output != "" {
			t.Fatalf("%s to a file printed %q", args[0], output)
		}
	}
	if content := readFile(t, encrypted); !strings.HasPrefix(content, age.FileHeader) {
		t.Fatalf("encrypted file starts with %q", content[:min(len(content), 40)])
	}
	if content := readFile(t, decrypted); content != plainConfig {
		t.Fatalf("decrypted to %q, want %q", content, plainConfig)
	}
}

func TestRunFailureKeepsTarget(t *testing.T) {
	_, publicKey := newKeyPair(t)
	otherSecretKey, _ := newKeyPair(t)
	target := filepath.Join(t.TempDir(), "config.yaml")
	writeFile(t, target, "existing")

	_, err := runAge(encryptConfig(t, publicKey), "decrypt", otherSecretKey, "-", target)
	if err == nil {
		t.Fatal("decrypt succeeded with a key the file was not encrypted for")
	}
	var usageErr *utils.UsageError
	if errors.As(err, &usageErr) {
		t.Fatalf("a wrong key was reported as a usage error: %v", err)
	}
	if content := readFile(t, target); content != "existing" {
		t.Fatalf("target was changed to %q", content)
	}
}

func TestRunMissingSource(t *testing.T) {
	secretKey, _ := newKeyPair(t)
	dir := t.TempDir()
	source := filepath.Join(dir, "missing.age")
	_, err := runAge("", "decrypt", secretKey, source, filepath.Join(dir, "config.yaml"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("got error %v, want %v", err, os.ErrNotExist)
	}
	if !strings.Contains(err.Error(), "missing.age") {
		t.Fatalf("error does not name the source file: %v", err)
	}
}

func TestErrorsHideSecretKey(t *testing.T) {
	secretKey, publicKey := newKeyPair(t)
	replacement := "Q"
	if strings.HasSuffix(secretKey, replacement) {
		replacement = "P"
	}
	damagedKey := secretKey[:len(secretKey)-1] + replacement
	// The part every variant of the key below has in common.
	secret := strings.TrimPrefix(secretKey[:len(secretKey)-1], "AGE-SECRET-KEY-1")
	missingDir := filepath.Join(t.TempDir(), "missing")

	run := func(args ...string) func() error {
		return func() error {
			_, err := runAge(encryptConfig(t, publicKey), args...)
			return err
		}
	}
	testCases := []struct {
		name string
		call func() error
	}{
		{"convert padded key", run("convert", " "+secretKey)},
		{"convert damaged key", run("convert", damagedKey)},
		{"convert lower case key", run("convert", strings.ToLower(secretKey))},
		{"decrypt with padded key", run("decrypt", " "+secretKey, "-", "-")},
		{"encrypt with secret key", run("encrypt", secretKey, "-", "-")},
		{"key as source file", run("decrypt", "config.yaml", secretKey, "-")},
		{"key as target file", run("encrypt", publicKey, "-", filepath.Join(missingDir, secretKey))},
		{"key as command", run(secretKey)},
		{"verify secret key", func() error { return age.VeritySecretKeys(" " + secretKey) }},
		{"verify public key", func() error { return age.VerityPublicKeys(secretKey) }},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call()
			if err == nil {
				t.Fatal("no error was returned")
			}
			if strings.Contains(strings.ToUpper(err.Error()), secret) {
				t.Fatal("the error contains the secret key")
			}
		})
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, io.ErrClosedPipe
}

func TestRunReturnsWriteError(t *testing.T) {
	secretKey, publicKey := newKeyPair(t)
	encrypted := encryptConfig(t, publicKey)
	for _, args := range [][]string{
		{"keygen"},
		{"keygen-pq"},
		{"convert", secretKey},
		{"decrypt", secretKey, "-", "-"},
		{"encrypt", publicKey, "-", "-"},
	} {
		err := age.Run(args, strings.NewReader(encrypted), failingWriter{})
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("%s returned %v, want %v", args[0], err, io.ErrClosedPipe)
		}
	}
}

func TestMainExitStatus(t *testing.T) {
	const (
		argsEnv    = "ASTER_TEST_AGE_ARGS"
		argsPrefix = "args:" // keeps the value non-empty without arguments
	)
	if args, ok := strings.CutPrefix(os.Getenv(argsEnv), argsPrefix); ok {
		age.Main(strings.Fields(args))
		return
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for args, want := range map[string]int{
		"keygen":      0,
		"convert bad": 1,
		"":            2,
		"convert":     2,
		"encript":     2,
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
			t.Errorf("age %q exited with status %d, want %d; stderr:\n%s", args, got, want, stderr.String())
		}
		if strings.Contains(stderr.String(), "goroutine ") {
			t.Errorf("age %q printed a stack trace:\n%s", args, stderr.String())
		}
		if want != 0 && stderr.Len() == 0 {
			t.Errorf("age %q failed without a message", args)
		}
	}
}
