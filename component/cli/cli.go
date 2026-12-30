// Package cli implements the command line of the program: its commands, its
// flags, the configuration check and the lifetime of the proxy core.
package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"

	"github.com/Miku0139oao/aster-core/common/utils"
	"github.com/Miku0139oao/aster-core/component/age"
	"github.com/Miku0139oao/aster-core/component/generator"
	"github.com/Miku0139oao/aster-core/component/geodata"
	"github.com/Miku0139oao/aster-core/component/linkconvert"
	C "github.com/Miku0139oao/aster-core/constant"
	"github.com/Miku0139oao/aster-core/constant/features"
	"github.com/Miku0139oao/aster-core/log"
	"github.com/Miku0139oao/aster-core/rules/provider"
)

const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

const (
	formatText = "text"
	formatJSON = "json"
)

type command struct {
	name string
	// args lists the arguments after the name as the usage message shows them.
	args  string
	about string
	// run receives the arguments after the name and returns the exit code.
	run func(args []string, stdin io.Reader, stdout, stderr io.Writer) int
}

func commands() []command {
	return []command{
		{"generate", "<kind>", "generate credentials and keys", exitCode(generator.Run)},
		{"age", "<command>", "encrypt or decrypt a configuration", exitCode(age.Run)},
		{"convert-ruleset", "<behavior> <format> <source> <target>", "convert a rule set to or from mrs", exitCode(provider.RunConvert)},
		{"convert-links", "[-profile] <file or ->", "convert share links to a configuration", linkconvert.Run},
		{"help", "", "show this help", runHelp},
		{"version", "", "show the version", runVersion},
	}
}

// Run executes the program with the arguments that follow its name and returns
// the exit code: 0 on success, 1 on failure and 2 on wrong usage. Without a
// command it runs the proxy core until the process is told to terminate.
func Run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return runCommand(args[0], args[1:], stdin, stdout, stderr)
	}

	opts, err := parseOptions(args, stderr)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return exitOK
	case err != nil: // already printed together with the usage
		return exitUsage
	}
	if opts.version {
		return runVersion(nil, stdin, stdout, stderr)
	}
	if opts.testConfig && opts.testFormat == formatJSON {
		log.SetOutput(stderr) // standard output is reserved for the result
	}
	if len(opts.extra) > 0 {
		log.Warnln("Ignoring %d unexpected argument(s) after the flags, starting with %q", len(opts.extra), opts.extra[0])
	}

	opts.applyGlobals()
	if opts.testConfig {
		return checkConfiguration(opts, stdin, stdout)
	}
	return start(opts, stdin)
}

func runCommand(name string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var names []string
	for _, c := range commands() {
		if c.name == name {
			return c.run(args, stdin, stdout, stderr)
		}
		names = append(names, c.name)
	}

	message := fmt.Sprintf("unknown command %q", name)
	if closest := utils.ClosestName(name, names); closest != "" {
		message += fmt.Sprintf(" (did you mean %q?)", closest)
	}
	_, _ = fmt.Fprintf(stderr, "%s\nRun 'aster-core help' for usage.\n", message)
	return exitUsage
}

// exitCode adapts a command that returns an error.
func exitCode(run func([]string, io.Reader, io.Writer) error) func([]string, io.Reader, io.Writer, io.Writer) int {
	return func(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
		err := run(args, stdin, stdout)
		if err == nil {
			return exitOK
		}
		_, _ = fmt.Fprintln(stderr, err)
		var usageErr *utils.UsageError
		if errors.As(err, &usageErr) {
			return exitUsage
		}
		return exitFailure
	}
}

func runVersion(_ []string, _ io.Reader, stdout, _ io.Writer) int {
	_, _ = fmt.Fprintf(stdout, "Mihomo Meta %s %s %s with %s %s\n",
		C.Version, runtime.GOOS, runtime.GOARCH, runtime.Version(), C.BuildTime)
	if tags := features.Tags(); len(tags) != 0 {
		_, _ = fmt.Fprintf(stdout, "Use tags: %s\n", strings.Join(tags, ", "))
	}
	return exitOK
}

func runHelp(_ []string, _ io.Reader, stdout, _ io.Writer) int {
	newFlagSet(&options{}, stdout).Usage()
	return exitOK
}

func printUsage(w io.Writer) {
	line := func(synopsis, about string) {
		_, _ = fmt.Fprintf(w, "  aster-core %-54s %s\n", strings.TrimSpace(synopsis), about)
	}
	_, _ = fmt.Fprintln(w, "Usage:")
	line("[flags]", "run the proxy core")
	line("-t [flags]", "check the configuration and exit")
	for _, c := range commands() {
		line(c.name+" "+c.args, c.about)
	}
	_, _ = fmt.Fprintln(w, "\nFlags:")
}

// options holds the flags of the proxy core. Most of them can also be set with
// an environment variable.
type options struct {
	version     bool
	testConfig  bool
	strict      bool
	testFormat  string
	geodataMode bool
	keepRunning bool

	homeDir      string
	configFile   string
	configString string
	ageSecretKey string

	externalUI                    string
	externalController            string
	externalControllerTLS         string
	externalControllerUnix        string
	externalControllerPipe        string
	externalControllerRoutingMark int
	secret                        string

	postUp   string
	postDown string

	// extra holds the arguments that follow the flags.
	extra []string
}

func getIntEnv(key string) int {
	value := os.Getenv(key)
	intValue, _ := strconv.Atoi(value)
	return intValue
}

func getBoolEnv(key string) bool {
	value, _ := strconv.ParseBool(os.Getenv(key))
	return value
}

// newFlagSet defines the flags that fill opts. Messages are written to output.
func newFlagSet(opts *options, output io.Writer) *flag.FlagSet {
	flags := flag.NewFlagSet("aster-core", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.Usage = func() {
		printUsage(output)
		flags.PrintDefaults()
	}

	flags.StringVar(&opts.homeDir, "d", os.Getenv("CLASH_HOME_DIR"), "set configuration directory")
	flags.StringVar(&opts.configFile, "f", os.Getenv("CLASH_CONFIG_FILE"), "specify configuration file, - reads standard input")
	flags.StringVar(&opts.configString, "config", os.Getenv("CLASH_CONFIG_STRING"), "specify base64-encoded configuration string")
	flags.StringVar(&opts.ageSecretKey, "age-secret-key", os.Getenv("CLASH_AGE_SECRET_KEY"), "specify age secret key to decrypt configuration")
	flags.StringVar(&opts.externalUI, "ext-ui", os.Getenv("CLASH_OVERRIDE_EXTERNAL_UI_DIR"), "override external ui directory")
	flags.StringVar(&opts.externalController, "ext-ctl", os.Getenv("CLASH_OVERRIDE_EXTERNAL_CONTROLLER"), "override external controller address")
	flags.StringVar(&opts.externalControllerTLS, "ext-ctl-tls", os.Getenv("CLASH_OVERRIDE_EXTERNAL_CONTROLLER_TLS"), "override external controller tls address")
	flags.StringVar(&opts.externalControllerUnix, "ext-ctl-unix", os.Getenv("CLASH_OVERRIDE_EXTERNAL_CONTROLLER_UNIX"), "override external controller unix address")
	flags.StringVar(&opts.externalControllerPipe, "ext-ctl-pipe", os.Getenv("CLASH_OVERRIDE_EXTERNAL_CONTROLLER_PIPE"), "override external controller pipe address")
	flags.IntVar(&opts.externalControllerRoutingMark, "ext-ctl-routing-mark", getIntEnv("CLASH_OVERRIDE_EXTERNAL_CONTROLLER_ROUTING_MARK"), "override external controller routing mark")
	flags.StringVar(&opts.secret, "secret", os.Getenv("CLASH_OVERRIDE_SECRET"), "override secret for RESTful API")
	flags.StringVar(&opts.postUp, "post-up", os.Getenv("CLASH_POST_UP"), "set post-up script")
	flags.StringVar(&opts.postDown, "post-down", os.Getenv("CLASH_POST_DOWN"), "set post-down script")
	flags.BoolVar(&opts.keepRunning, "keep-running", getBoolEnv("CLASH_KEEP_RUNNING"), "keep running when a valid configuration could not be applied completely")
	flags.BoolVar(&opts.geodataMode, "m", false, "set geodata mode")
	flags.BoolVar(&opts.version, "v", false, "show current version of aster-core")
	flags.BoolVar(&opts.testConfig, "t", false, "test configuration and exit")
	flags.BoolVar(&opts.strict, "strict", false, "with -t, fail on warnings too")
	flags.StringVar(&opts.testFormat, "test-format", formatText, "with -t, set the output `format`: text or json")

	// The usage message shows defaults, which come from the environment.
	for _, name := range []string{"config", "age-secret-key", "secret"} {
		flags.Lookup(name).DefValue = ""
	}
	return flags
}

// parseOptions reports wrong usage on stderr before it returns an error.
func parseOptions(args []string, stderr io.Writer) (*options, error) {
	opts := &options{}
	flags := newFlagSet(opts, stderr)
	if err := flags.Parse(args); err != nil {
		return nil, err
	}
	if opts.testFormat != formatText && opts.testFormat != formatJSON {
		err := &utils.UsageError{Message: fmt.Sprintf("unknown -test-format %q, expected %s or %s", opts.testFormat, formatText, formatJSON)}
		_, _ = fmt.Fprintf(stderr, "%s\nRun 'aster-core help' for usage.\n", err)
		return nil, err
	}
	opts.extra = flags.Args()
	return opts, nil
}

// applyGlobals sets the process-wide settings that reading a configuration
// depends on.
func (o *options) applyGlobals() {
	if o.homeDir != "" {
		C.SetHomeDir(fromWorkingDir(o.homeDir))
	}
	if o.geodataMode {
		geodata.SetGeodataMode(true)
	}
	if o.ageSecretKey != "" {
		if err := age.VeritySecretKeys(o.ageSecretKey); err != nil {
			log.Errorln("Parse age-secret-key error: %s", err.Error())
		}
		age.SetGlobalSecretKeys(o.ageSecretKey)
	}
}
