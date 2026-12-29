package route

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"

	"github.com/Miku0139oao/aster-core/hub/executor"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/metacubex/chi"
	"github.com/metacubex/chi/render"
	"github.com/metacubex/http"
)

func restartRouter() http.Handler {
	r := chi.NewRouter()
	r.Post("/", restart)
	return r
}

func restart(w http.ResponseWriter, r *http.Request) {
	// modify from https://github.com/AdguardTeam/AdGuardHome/blob/595484e0b3fb4c457f9bb727a6b94faa78a66c5f/internal/home/controlupdate.go#L108
	execPath, err := os.Executable()
	if err != nil {
		render.Status(r, http.StatusInternalServerError)
		render.JSON(w, r, newError(fmt.Sprintf("getting path: %s", err)))
		return
	}

	render.JSON(w, r, render.M{"status": "ok"})
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}

	// modify from https://github.com/AdguardTeam/AdGuardHome/blob/595484e0b3fb4c457f9bb727a6b94faa78a66c5f/internal/home/controlupdate.go#L180
	// The background context is used because the underlying functions wrap it
	// with timeout and shut down the server, which handles current request.  It
	// also should be done in a separate goroutine for the same reason.
	go restartExecutable(execPath)
}

func restartExecutable(execPath string) {
	var err error
	executor.Shutdown()
	if runtime.GOOS == "windows" {
		cmd := exec.Command(execPath, os.Args[1:]...)
		log.Infoln("restarting: %q %q", execPath, redactArgs(os.Args[1:]))
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		err = cmd.Start()
		if err != nil {
			log.Fatalln("restarting: %s", err)
		}

		os.Exit(0)
	}

	log.Infoln("restarting: %q %q", execPath, redactArgs(os.Args[1:]))
	err = syscall.Exec(execPath, os.Args, os.Environ())
	if err != nil {
		log.Fatalln("restarting: %s", err)
	}
}

const redactedArg = "***"

// sensitiveFlags are the command line flags whose value may carry credentials.
var sensitiveFlags = map[string]struct{}{
	"secret":         {},
	"age-secret-key": {},
	"config":         {},
	"post-up":        {},
	"post-down":      {},
}

// redactArgs returns a copy of args that is safe to log: the values of
// sensitiveFlags are replaced, everything else is kept. args is not modified.
func redactArgs(args []string) []string {
	redacted := make([]string, len(args))
	valueExpected := false
	for i, arg := range args {
		name, _, hasValue := strings.Cut(arg, "=")
		sensitive := isSensitiveFlag(name)
		switch {
		case valueExpected:
			redacted[i] = redactedArg
		case sensitive && hasValue:
			redacted[i] = name + "=" + redactedArg
		default:
			redacted[i] = arg
		}
		// An argument in the place of a value may itself be a flag when the value
		// was left out, so what follows it is hidden as well.
		valueExpected = sensitive && !hasValue
	}
	return redacted
}

// isSensitiveFlag accepts the same spellings as package flag: one or two dashes.
func isSensitiveFlag(arg string) bool {
	name, isFlag := strings.CutPrefix(arg, "-")
	if !isFlag {
		return false
	}
	_, sensitive := sensitiveFlags[strings.TrimPrefix(name, "-")]
	return sensitive
}
