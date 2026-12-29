package age

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/Miku0139oao/aster-core/common/utils"
)

// stdio is the file argument that stands for stdin or stdout.
const stdio = "-"

const (
	// decryptedFileMode keeps new plaintext files private to their owner.
	decryptedFileMode fs.FileMode = 0o600
	encryptedFileMode fs.FileMode = 0o644
)

type command struct {
	name string
	// args lists the arguments after the name as the usage message shows them.
	args string
	// required is the number of arguments after the name run needs.
	required int
	about    string
	// run receives the arguments after the name.
	run func(args []string, stdin io.Reader, stdout io.Writer) error
}

func (c command) synopsis() string {
	return strings.TrimSpace(c.name + " " + c.args)
}

var commands = []command{
	{"keygen", "", 0, "generate an X25519 key pair", keygen(GenX25519KeyPair)},
	{"keygen-pq", "", 0, "generate a post-quantum hybrid key pair", keygen(GenHybridKeyPair)},
	{"convert", "<secret_key>", 1, "print the public key of a secret key", runConvert},
	{"decrypt", "<secret_key> <source_file|-> <target_file|->", 3, "decrypt a file", runDecrypt},
	{"encrypt", "<public_key> <source_file|-> <target_file|->", 3, "encrypt a file", runEncrypt},
}

// Run executes the age command with the arguments that follow its name. "-" as
// source or target file stands for stdin and stdout. Missing or unknown
// arguments are reported as *utils.UsageError before any file is opened.
// Messages never contain a secret key.
func Run(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 {
		return &utils.UsageError{Message: usage()}
	}
	index := slices.IndexFunc(commands, func(c command) bool { return c.name == args[0] })
	if index < 0 {
		return unknownCommandError(args[0])
	}
	c := commands[index]
	if len(args)-1 < c.required {
		return &utils.UsageError{Message: "usage: aster-core age " + c.synopsis()}
	}
	return c.run(args[1:], stdin, stdout)
}

func usage() string {
	var b strings.Builder
	b.WriteString("usage: aster-core age <command>\n\ncommands:")
	for _, c := range commands {
		fmt.Fprintf(&b, "\n  %-52s %s", c.synopsis(), c.about)
	}
	return b.String()
}

func unknownCommandError(name string) error {
	message := "unknown age command"
	if !containsSecretKey(name) {
		message += fmt.Sprintf(" %q", name)
	}
	names := make([]string, 0, len(commands))
	for _, c := range commands {
		names = append(names, c.name)
	}
	if closest := utils.ClosestName(name, names); closest != "" {
		message += fmt.Sprintf(" (did you mean %q?)", closest)
	}
	return &utils.UsageError{Message: message + "\n" + usage()}
}

func keygen(generate func() (string, string, error)) func([]string, io.Reader, io.Writer) error {
	return func(_ []string, _ io.Reader, stdout io.Writer) error {
		secretKey, publicKey, err := generate()
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(stdout, "# created: %s\n# public key: %s\n%s\n",
			time.Now().Format(time.RFC3339), publicKey, secretKey)
		return err
	}
}

func runConvert(args []string, _ io.Reader, stdout io.Writer) error {
	publicKeys, err := ToPublicKeys(args[0])
	if err != nil {
		return err
	}
	if len(publicKeys) == 0 {
		return errors.New("no public keys found in the input")
	}
	_, err = io.WriteString(stdout, strings.Join(publicKeys, "\n")+"\n")
	return err
}

func runDecrypt(args []string, stdin io.Reader, stdout io.Writer) error {
	data, err := readSource(args[1], stdin)
	if err != nil {
		return err
	}
	result, err := DecryptBytes(data, args[0])
	if err != nil {
		return err
	}
	return writeTarget(args[2], result, decryptedFileMode, stdout)
}

func runEncrypt(args []string, stdin io.Reader, stdout io.Writer) error {
	data, err := readSource(args[1], stdin)
	if err != nil {
		return err
	}
	result, err := EncryptBytes(data, args[0])
	if err != nil {
		return err
	}
	return writeTarget(args[2], result, encryptedFileMode, stdout)
}

func readSource(source string, stdin io.Reader) ([]byte, error) {
	if source == stdio {
		return io.ReadAll(stdin)
	}
	data, err := os.ReadFile(source)
	return data, hideSecretKey(err)
}

// writeTarget creates a missing target with the given mode. An existing file
// keeps its permissions.
func writeTarget(target string, data []byte, mode fs.FileMode, stdout io.Writer) error {
	if target == stdio {
		_, err := stdout.Write(data)
		return err
	}
	return hideSecretKey(os.WriteFile(target, data, mode))
}

// hideSecretKey removes the path from a file error when a secret key was given
// in place of a file.
func hideSecretKey(err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) && containsSecretKey(pathErr.Path) {
		return fmt.Errorf("%s file named like a secret key: %w", pathErr.Op, pathErr.Err)
	}
	return err
}

func containsSecretKey(arg string) bool {
	return strings.Contains(strings.ToUpper(arg), "AGE-SECRET-KEY-")
}
