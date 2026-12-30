//go:build darwin

package process

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

const testExecPath = "/Applications/Example.app/Contents/MacOS/Example"

// A path is only cached together with the start time of its process, so the PID
// has to belong to a running one.
var testPid = uint32(os.Getpid())

func replaceExecPathSources(t *testing.T, procInfo, procArgs func(pid uint32) (string, error)) {
	t.Helper()
	oldProcInfo, oldProcArgs := execPathFromProcInfo, execPathFromProcArgs
	t.Cleanup(func() {
		execPathFromProcInfo, execPathFromProcArgs = oldProcInfo, oldProcArgs
		resetCachesForTest()
	})
	resetCachesForTest()
	execPathFromProcInfo, execPathFromProcArgs = procInfo, procArgs
}

func TestFindProcessDoesNotCacheEmptyPath(t *testing.T) {
	calls := 0
	replaceExecPathSources(t, func(uint32) (string, error) {
		calls++
		if calls == 1 {
			return "", nil
		}
		return testExecPath, nil
	}, func(uint32) (string, error) {
		return "", nil
	})

	if path, err := getExecPathFromPID(testPid); path != "" || !errors.Is(err, ErrNotFound) {
		t.Fatalf("first lookup = %q, %v, want %v", path, err, ErrNotFound)
	}
	for i := 0; i < 2; i++ {
		path, err := getExecPathFromPID(testPid)
		if err != nil {
			t.Fatal(err)
		}
		if path != testExecPath {
			t.Fatalf("path = %q, want %q", path, testExecPath)
		}
	}
	if calls != 2 {
		t.Fatalf("path was resolved %d times, want 2 with the last result cached", calls)
	}
}

func TestExecPathFallsBackToProcArgs(t *testing.T) {
	tests := []struct {
		name     string
		infoPath string
		infoErr  error
		argsPath string
		argsErr  error
		want     string
		wantErr  error
		argCalls int
	}{
		{name: "running binary", infoPath: testExecPath, argsPath: "/unused", want: testExecPath},
		{name: "replaced binary", infoErr: syscall.ENOENT, argsPath: testExecPath, want: testExecPath, argCalls: 1},
		{name: "empty path", argsPath: testExecPath, want: testExecPath, argCalls: 1},
		{name: "both fail", infoErr: syscall.ESRCH, argsErr: syscall.EINVAL, wantErr: syscall.ESRCH, argCalls: 1},
		{name: "both empty", wantErr: ErrNotFound, argCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			argCalls := 0
			replaceExecPathSources(t, func(uint32) (string, error) {
				return tt.infoPath, tt.infoErr
			}, func(uint32) (string, error) {
				argCalls++
				return tt.argsPath, tt.argsErr
			})

			path, err := getExecPathFromPID(testPid)
			if path != tt.want || !errors.Is(err, tt.wantErr) {
				t.Fatalf("got %q, %v, want %q, %v", path, err, tt.want, tt.wantErr)
			}
			if argCalls != tt.argCalls {
				t.Fatalf("process arguments were read %d times, want %d", argCalls, tt.argCalls)
			}
			if cached, ok := lookupPidPath(testPid, processStartTime(testPid)); cached != tt.want || ok != (tt.want != "") {
				t.Fatalf("cache = %q, %v after resolving %q", cached, ok, tt.want)
			}
		})
	}
}

func TestParseProcArgsExecPath(t *testing.T) {
	tests := []struct {
		name string
		buf  string
		want string
	}{
		{name: "empty"},
		{name: "argc only", buf: "\x01\x00\x00\x00"},
		{name: "short argc", buf: "\x01\x00"},
		{name: "empty path", buf: "\x01\x00\x00\x00\x00arg0\x00"},
		{name: "path and arguments", buf: "\x01\x00\x00\x00" + testExecPath + "\x00\x00\x00arg0\x00", want: testExecPath},
		{name: "missing terminator", buf: "\x01\x00\x00\x00" + testExecPath, want: testExecPath},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, err := parseProcArgsExecPath([]byte(tt.buf))
			if path != tt.want {
				t.Fatalf("path = %q, want %q", path, tt.want)
			}
			if tt.want == "" && !errors.Is(err, ErrNotFound) {
				t.Fatalf("error = %v, want %v", err, ErrNotFound)
			}
			if tt.want != "" && err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestExecPathOfCurrentProcess(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Base(executable)

	pid := uint32(os.Getpid())
	for name, source := range map[string]func(uint32) (string, error){
		"proc info": getExecPathFromProcInfo,
		"proc args": getExecPathFromProcArgs,
	} {
		path, err := source(pid)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := filepath.Base(path); got != want {
			t.Fatalf("%s: executable = %q, want %q", name, got, want)
		}
	}
}
