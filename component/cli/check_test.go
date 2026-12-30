package cli

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miku0139oao/aster-core/component/age"
	"github.com/Miku0139oao/aster-core/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// validConfig needs no geo files and has nothing to warn about.
	validConfig = "mode: rule\nrules:\n  - MATCH,DIRECT\n"
	// warningConfig is usable but has an unknown field in its first line.
	warningConfig = "allow_lan: true\n" + validConfig
	// invalidConfig has two independent errors.
	invalidConfig = "log-level: verbose\nrules:\n  - MATCH,DIRCT\n"
)

func writeConfig(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

// decodeResult fails unless output is exactly one JSON document.
func decodeResult(t *testing.T, output string) checkResult {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(output))
	decoder.DisallowUnknownFields()
	var result checkResult
	require.NoError(t, decoder.Decode(&result), output)
	require.ErrorIs(t, decoder.Decode(&struct{}{}), io.EOF, output)
	return result
}

func TestCheckMissingFileFails(t *testing.T) {
	home := newTestHome(t)
	logs := captureLogs(t)
	writeConfig(t, home, "config.yaml", validConfig)
	missing := filepath.Join(home, "confg.yaml")
	newHome := filepath.Join(home, "new-home")

	code, stdout, _ := runCLI("", "-d", newHome, "-f", missing, "-t")
	assert.Equal(t, exitFailure, code)
	assert.Equal(t, fmt.Sprintf("configuration file %s test failed\n", missing), stdout)
	assert.Contains(t, logs.String(), "does not exist (did you mean ")
	assert.NoFileExists(t, missing)
	assert.NoDirExists(t, newHome)

	code, stdout, _ = runCLI("", "-d", newHome, "-f", missing, "-t", "-test-format", "json")
	assert.Equal(t, exitFailure, code)
	assert.Equal(t, checkResult{
		Source: missing,
		Issues: []config.Issue{{
			Severity: config.SeverityError,
			Message:  fmt.Sprintf("configuration file %s does not exist", missing),
			Hint:     "config.yaml",
		}},
	}, decodeResult(t, stdout))
}

func TestCheckDefaultFileIsNotCreated(t *testing.T) {
	home := newTestHome(t)
	captureLogs(t)

	code, _, _ := runCLI("", "-d", home, "-t")
	assert.Equal(t, exitFailure, code)
	assert.NoFileExists(t, filepath.Join(home, "config.yaml"))
}

func TestCheckReportsOtherFileErrors(t *testing.T) {
	home := newTestHome(t)
	logs := captureLogs(t)

	// The system rejects this name, which does not mean that the file is missing.
	code, _, _ := runCLI("", "-d", home, "-f", filepath.Join(home, "a\x00b.yaml"), "-t")
	assert.Equal(t, exitFailure, code)
	assert.NotContains(t, logs.String(), "does not exist")

	empty := writeConfig(t, home, "empty.yaml", "")
	code, _, _ = runCLI("", "-d", home, "-f", empty, "-t")
	assert.Equal(t, exitFailure, code)
	assert.Contains(t, logs.String(), "is empty")
}

func TestCheckEmptyStdinFails(t *testing.T) {
	home := newTestHome(t)
	logs := captureLogs(t)
	// The file in the working directory must not be checked instead.
	writeConfig(t, home, "config.yaml", validConfig)
	t.Chdir(home)

	code, stdout, _ := runCLI("", "-d", home, "-f", "-", "-t")
	assert.Equal(t, exitFailure, code)
	assert.Equal(t, "configuration test failed\n", stdout)
	assert.Contains(t, logs.String(), "configuration from stdin is empty")
}

func TestStartRejectsEmptyStdin(t *testing.T) {
	home := newTestHome(t)
	logs := captureLogs(t)

	code, _, _ := runCLI("", "-d", home, "-f", "-")
	assert.Equal(t, exitFailure, code)
	assert.Contains(t, logs.String(), "level=fatal")
	assert.Contains(t, logs.String(), "configuration from stdin is empty")
}

func TestCheckConfigString(t *testing.T) {
	home := newTestHome(t)
	logs := captureLogs(t)
	path := writeConfig(t, home, "config.yaml", validConfig)

	code, stdout, _ := runCLI("", "-d", home, "-t", "-config", base64.StdEncoding.EncodeToString([]byte(validConfig)))
	assert.Equal(t, exitOK, code)
	assert.Equal(t, "configuration from -config test is successful\n", stdout)

	// An empty value is the same as none.
	code, stdout, _ = runCLI("", "-d", home, "-t", "-config", "")
	assert.Equal(t, exitOK, code)
	assert.Contains(t, stdout, path)

	// Line breaks are not part of the encoding, so this decodes to nothing.
	code, _, _ = runCLI("", "-d", home, "-t", "-config", "\n")
	assert.Equal(t, exitFailure, code)
	assert.Contains(t, logs.String(), "configuration from -config is empty")

	code, _, _ = runCLI("", "-d", home, "-t", "-config", "not base64!")
	assert.Equal(t, exitFailure, code)
	assert.Contains(t, logs.String(), "decode -config")
}

func TestCheckSuccessMessage(t *testing.T) {
	home := newTestHome(t)
	captureLogs(t)
	path := writeConfig(t, home, "config.yaml", validConfig)

	code, stdout, _ := runCLI("", "-d", home, "-t")
	assert.Equal(t, exitOK, code)
	assert.Equal(t, "configuration file "+path+" test is successful\n", stdout)

	code, stdout, _ = runCLI(validConfig, "-d", home, "-f", "-", "-t")
	assert.Equal(t, exitOK, code)
	assert.Equal(t, "configuration from stdin test is successful\n", stdout)
}

func TestCheckCreatesHomeDirectory(t *testing.T) {
	home := newTestHome(t)
	captureLogs(t)
	path := writeConfig(t, home, "other.yaml", validConfig)
	newHome := filepath.Join(home, "new-home")

	code, _, _ := runCLI("", "-d", newHome, "-f", path, "-t")
	assert.Equal(t, exitOK, code)
	entries, err := os.ReadDir(newHome)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestCheckPrintsEveryError(t *testing.T) {
	home := newTestHome(t)
	logs := captureLogs(t)
	path := writeConfig(t, home, "config.yaml", invalidConfig)

	code, stdout, _ := runCLI("", "-d", home, "-t")
	assert.Equal(t, exitFailure, code)
	assert.Equal(t, "configuration file "+path+" test failed\n", stdout)
	assert.Contains(t, logs.String(), "config.yaml:1:12: log-level: ")
	assert.Contains(t, logs.String(), "config.yaml:3:5: rules[0]: ")
}

func TestCheckLimitsWarnings(t *testing.T) {
	home := newTestHome(t)
	logs := captureLogs(t)
	var document strings.Builder
	for i := range maxPrintedWarnings + 5 {
		fmt.Fprintf(&document, "made-up-setting-%d: 1\n", i)
	}
	path := writeConfig(t, home, "config.yaml", document.String()+validConfig)

	code, _, _ := runCLI("", "-d", home, "-f", path, "-t")
	assert.Equal(t, exitOK, code)
	assert.Equal(t, maxPrintedWarnings, strings.Count(logs.String(), "unknown field"))
	assert.Contains(t, logs.String(), "5 more warning(s) not shown")

	code, stdout, _ := runCLI("", "-d", home, "-f", path, "-t", "-test-format", "json")
	assert.Equal(t, exitOK, code)
	assert.Len(t, decodeResult(t, stdout).Issues, maxPrintedWarnings+5)
}

func TestCheckJSONOutput(t *testing.T) {
	home := newTestHome(t)
	captureLogs(t) // restores the output that the JSON format redirects

	t.Run("valid", func(t *testing.T) {
		path := writeConfig(t, home, "valid.yaml", validConfig)
		code, stdout, stderr := runCLI("", "-d", home, "-f", path, "-t", "-test-format", "json")
		assert.Equal(t, exitOK, code)
		assert.Equal(t, checkResult{Valid: true, Source: path, Issues: []config.Issue{}}, decodeResult(t, stdout))
		assert.Contains(t, stdout, `"issues":[]`)
		assert.Contains(t, stderr, "level=info", "logs belong to standard error")
	})

	t.Run("invalid", func(t *testing.T) {
		path := writeConfig(t, home, "invalid.yaml", invalidConfig)
		code, stdout, _ := runCLI("", "-d", home, "-f", path, "-t", "-test-format", "json")
		assert.Equal(t, exitFailure, code)
		result := decodeResult(t, stdout)
		assert.False(t, result.Valid)
		assert.Equal(t, path, result.Source)
		require.Len(t, result.Issues, 2)
		assert.Equal(t, "log-level", result.Issues[0].Path)
		assert.Equal(t, 1, result.Issues[0].Line)
		assert.Equal(t, "rules[0]", result.Issues[1].Path)
		assert.Equal(t, 3, result.Issues[1].Line)
		assert.Equal(t, "DIRECT", result.Issues[1].Hint)
	})

	t.Run("empty stdin", func(t *testing.T) {
		code, stdout, _ := runCLI("", "-d", home, "-f", "-", "-t", "-test-format", "json")
		assert.Equal(t, exitFailure, code)
		result := decodeResult(t, stdout)
		assert.False(t, result.Valid)
		assert.Equal(t, "stdin", result.Source)
		assert.Len(t, result.Issues, 1)
	})

	t.Run("strict", func(t *testing.T) {
		code, stdout, _ := runCLI(warningConfig, "-d", home, "-f", "-", "-t", "-strict", "-test-format", "json")
		assert.Equal(t, exitFailure, code)
		result := decodeResult(t, stdout)
		assert.False(t, result.Valid)
		require.Len(t, result.Issues, 1)
		assert.Equal(t, config.SeverityWarning, result.Issues[0].Severity)
		assert.Equal(t, "allow-lan", result.Issues[0].Hint)
	})
}

func TestCheckStrict(t *testing.T) {
	home := newTestHome(t)
	logs := captureLogs(t)
	path := writeConfig(t, home, "warning.yaml", warningConfig)

	code, stdout, _ := runCLI("", "-d", home, "-f", path, "-t")
	assert.Equal(t, exitOK, code)
	assert.Equal(t, "configuration file "+path+" test is successful\n", stdout)
	assert.Contains(t, logs.String(), "warning.yaml:1:1: ")
	assert.Contains(t, logs.String(), "allow-lan")

	code, stdout, _ = runCLI("", "-d", home, "-f", path, "-t", "-strict")
	assert.Equal(t, exitFailure, code)
	assert.Equal(t, "configuration file "+path+" test failed\n", stdout)

	valid := writeConfig(t, home, "valid.yaml", validConfig)
	code, _, _ = runCLI("", "-d", home, "-f", valid, "-t", "-strict")
	assert.Equal(t, exitOK, code)
}

func TestCheckEncryptedConfig(t *testing.T) {
	home := newTestHome(t)
	logs := captureLogs(t)
	secretKey, publicKey, err := age.GenX25519KeyPair()
	require.NoError(t, err)
	encrypted, err := age.EncryptBytes([]byte(warningConfig), publicKey)
	require.NoError(t, err)
	path := writeConfig(t, home, "config.yaml", string(encrypted))

	code, stdout, _ := runCLI("", "-d", home, "-age-secret-key", secretKey, "-t")
	assert.Equal(t, exitOK, code)
	assert.Equal(t, "configuration file "+path+" test is successful\n", stdout)
	assert.Contains(t, logs.String(), "config.yaml (decrypted):1:1: ")
}
