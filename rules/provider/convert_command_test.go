package provider

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miku0139oao/aster-core/common/utils"
	P "github.com/Miku0139oao/aster-core/constant/provider"
)

const classicalConvertMessage = "behavior classical cannot be stored as mrs; supported: domain, ipcidr"

func runConvert(args ...string) (stdout string, err error) {
	var out bytes.Buffer
	err = RunConvert(args, strings.NewReader(""), &out)
	return out.String(), err
}

func writeConvertFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readConvertFile(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func TestRunConvertUsageErrors(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "missing.yaml") // read only after the arguments were checked
	target := filepath.Join(dir, "target.mrs")
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"no arguments", nil, convertUsage},
		{"no target", []string{"domain", "yaml", source}, convertUsage},
		{"classical", []string{"classical", "yaml", source, target}, classicalConvertMessage},
		{"classical from mrs", []string{"classical", "mrs", source, target}, classicalConvertMessage},
		{"misspelled behavior", []string{"domian", "yaml", source, target}, "unsupported behavior type: domian (did you mean \"domain\"?)\n" + convertUsage},
		{"unknown behavior", []string{"geosite", "yaml", source, target}, "unsupported behavior type: geosite\n" + convertUsage},
		{"misspelled format", []string{"domain", "ymal", source, target}, "unsupported format type: ymal (did you mean \"yaml\"?)\n" + convertUsage},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stdout, err := runConvert(tc.args...)
			var usageErr *utils.UsageError
			if !errors.As(err, &usageErr) {
				t.Fatalf("got error %v, want a usage error", err)
			}
			if usageErr.Message != tc.want {
				t.Fatalf("message is %q, want %q", usageErr.Message, tc.want)
			}
			if stdout != "" {
				t.Fatalf("printed %q", stdout)
			}
			if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("target was created: %v", err)
			}
		})
	}
}

func TestConvertKeepsTargetOnFailure(t *testing.T) {
	const existing = "existing rules"
	dir := t.TempDir()
	source := func(name, content string) string {
		path := filepath.Join(dir, name)
		writeConvertFile(t, path, content)
		return path
	}
	domains := source("domains.yaml", "payload:\n  - example.com\n")
	tests := []struct {
		name string
		args []string
	}{
		{"classical", []string{"classical", "yaml", domains}},
		{"unknown format", []string{"domain", "json", domains}},
		{"missing source", []string{"domain", "yaml", filepath.Join(dir, "missing.yaml")}},
		{"no payload", []string{"domain", "yaml", source("scalar.yaml", "not a rule-set")}},
		{"no rules", []string{"domain", "text", source("empty.txt", "# nothing here\n")}},
		{"only invalid rules", []string{"ipcidr", "text", source("invalid.txt", "example.com\n")}},
		{"damaged mrs", []string{"domain", "mrs", source("damaged.mrs", "not an mrs file")}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "target.mrs")
			writeConvertFile(t, target, existing)
			if _, err := runConvert(append(tc.args, target)...); err == nil {
				t.Fatal("the conversion succeeded")
			}
			if content := readConvertFile(t, target); content != existing {
				t.Fatalf("target was changed to %q", content)
			}
		})
	}
}

func TestRunConvertRoundTrip(t *testing.T) {
	tests := []struct {
		name     string
		behavior string
		format   string
		source   string
		want     string
	}{
		{"domain yaml", "domain", "yaml", "payload:\n  - '+.example.org'\n  - example.com\n", "+.example.org\nexample.com\n"},
		{"domain text", "domain", "text", "example.com\n# comment\n.example.net\n", ".example.net\nexample.com\n"},
		{"ipcidr yaml", "ipcidr", "yaml", "payload:\n  - 10.0.0.0/8\n  - 2001:db8::/32\n", "10.0.0.0/8\n2001:db8::/32\n"},
		{"ipcidr text", "ipcidr", "text", "192.0.2.0/25\n192.0.2.128/25\n", "192.0.2.0/24\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			source := filepath.Join(dir, "source")
			converted := filepath.Join(dir, "rules.mrs")
			restored := filepath.Join(dir, "rules.txt")
			writeConvertFile(t, source, tc.source)
			// A longer file must not leave its tail behind.
			writeConvertFile(t, restored, strings.Repeat("previous content\n", 100))

			for _, args := range [][]string{
				{tc.behavior, tc.format, source, converted},
				{tc.behavior, "mrs", converted, restored},
			} {
				stdout, err := runConvert(args...)
				if err != nil {
					t.Fatalf("%q: %v", args, err)
				}
				if stdout != "" {
					t.Fatalf("%q printed %q", args, stdout)
				}
			}
			if content := readConvertFile(t, restored); content != tc.want {
				t.Fatalf("restored %q, want %q", content, tc.want)
			}
		})
	}
}

func TestRunConvertWritesThroughSymlink(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source.txt")
	target := filepath.Join(dir, "rules.mrs")
	link := filepath.Join(dir, "link.mrs")
	writeConvertFile(t, source, "example.com\n")
	writeConvertFile(t, target, "")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symbolic links are not available: %v", err)
	}
	if _, err := runConvert("domain", "text", source, link); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the symbolic link was replaced")
	}
	if readConvertFile(t, target) == "" {
		t.Fatal("the linked file was not written")
	}
}

func TestConvertToMrsRejectsClassical(t *testing.T) {
	err := ConvertToMrs([]byte("IP-CIDR,10.0.0.0/8\n"), P.Classical, P.TextRule, io.Discard)
	if !errors.Is(err, ErrInvalidFormat) {
		t.Fatalf("got error %v, want %v", err, ErrInvalidFormat)
	}
}

func TestConvertMainExitStatus(t *testing.T) {
	const argsEnv = "ASTER_TEST_CONVERT_ARGS"
	if encoded, ok := os.LookupEnv(argsEnv); ok {
		var args []string
		if err := json.Unmarshal([]byte(encoded), &args); err != nil {
			t.Fatal(err)
		}
		ConvertMain(args)
		return
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "source.txt")
	target := filepath.Join(dir, "target.mrs")
	writeConvertFile(t, source, "example.com\n")
	for _, tc := range []struct {
		name string
		args []string
		want int
	}{
		{"success", []string{"domain", "text", source, target}, 0},
		{"missing source", []string{"domain", "text", filepath.Join(dir, "missing.txt"), target}, 1},
		{"no arguments", []string{}, 2},
		{"classical", []string{"classical", "text", source, target}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := json.Marshal(tc.args)
			if err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			cmd := exec.Command(executable, "-test.run=^TestConvertMainExitStatus$")
			cmd.Env = append(os.Environ(), argsEnv+"="+string(encoded))
			cmd.Stderr = &stderr
			err = cmd.Run()
			var exitErr *exec.ExitError
			if err != nil && !errors.As(err, &exitErr) {
				t.Fatal(err)
			}
			if got := cmd.ProcessState.ExitCode(); got != tc.want {
				t.Fatalf("exited with status %d, want %d; stderr:\n%s", got, tc.want, stderr.String())
			}
			if strings.Contains(stderr.String(), "goroutine ") {
				t.Fatalf("printed a stack trace:\n%s", stderr.String())
			}
			if tc.want != 0 && stderr.Len() == 0 {
				t.Fatal("failed without a message")
			}
		})
	}
}
