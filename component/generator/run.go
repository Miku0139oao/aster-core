package generator

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/Miku0139oao/aster-core/common/utils"
	"github.com/Miku0139oao/aster-core/component/ech"
	"github.com/Miku0139oao/aster-core/transport/sudoku"
	"github.com/Miku0139oao/aster-core/transport/vless/encryption"

	"github.com/gofrs/uuid/v5"
)

// maxServerNameLength is the longest public name an ECH config can hold.
const maxServerNameLength = 255

// errArguments is returned by a generate function whose arguments do not match
// its usage. Run replaces it with the usage message.
var errArguments = errors.New("invalid arguments")

type command struct {
	name string
	// args lists the arguments after the name as the usage message shows them.
	args  string
	about string
	// generate receives the arguments after the name.
	generate func(args []string, out *bytes.Buffer) error
}

func (c command) synopsis() string {
	return strings.TrimSpace(c.name + " " + c.args)
}

var commands = []command{
	{"uuid", "", "random UUID", generateUUID},
	{"ss-password", "<128|256|512>", "random Shadowsocks password of that many bits", generateShadowsocksPassword},
	{"reality-keypair", "", "REALITY key pair", generateX25519KeyPair(base64.RawURLEncoding)},
	{"wg-keypair", "", "WireGuard key pair", generateX25519KeyPair(base64.StdEncoding)},
	{"ech-keypair", "<plain_server_name>", "ECH config and key", generateECHKeyPair},
	{"vless-mlkem768", "[seed]", "VLESS encryption settings using ML-KEM-768", generateVlessMLKEM768},
	{"vless-x25519", "[private_key]", "VLESS encryption settings using X25519", generateVlessX25519},
	{"sudoku-keypair", "", "Sudoku key pair", generateSudokuKeyPair},
}

// Kinds lists the first argument values Run accepts, in the order the usage
// message shows them.
func Kinds() []string {
	kinds := make([]string, 0, len(commands))
	for _, c := range commands {
		kinds = append(kinds, c.name)
	}
	return kinds
}

// Run executes the generate command with the arguments that follow its name.
// The result is written to stdout only. Missing or unknown arguments are
// reported as *utils.UsageError.
func Run(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 {
		return &utils.UsageError{Message: usage()}
	}
	index := slices.IndexFunc(commands, func(c command) bool { return c.name == args[0] })
	if index < 0 {
		return unknownKindError(args[0])
	}
	c := commands[index]
	var out bytes.Buffer
	err := c.generate(args[1:], &out)
	if errors.Is(err, errArguments) {
		return &utils.UsageError{Message: "usage: aster-core generate " + c.synopsis()}
	}
	if err != nil {
		return err
	}
	_, err = stdout.Write(out.Bytes())
	return err
}

func usage() string {
	var b strings.Builder
	b.WriteString("usage: aster-core generate <kind>\n\nkinds:")
	for _, c := range commands {
		fmt.Fprintf(&b, "\n  %-32s %s", c.synopsis(), c.about)
	}
	return b.String()
}

func unknownKindError(name string) error {
	message := fmt.Sprintf("unknown kind %q", name)
	if closest := utils.ClosestName(name, Kinds()); closest != "" {
		message += fmt.Sprintf(" (did you mean %q?)", closest)
	}
	return &utils.UsageError{Message: message + "\n" + usage()}
}

func generateUUID(_ []string, out *bytes.Buffer) error {
	newUUID, err := uuid.NewV4()
	if err != nil {
		return err
	}
	fmt.Fprintln(out, newUUID.String())
	return nil
}

func generateShadowsocksPassword(args []string, out *bytes.Buffer) error {
	if len(args) != 1 {
		return errArguments
	}
	bits, err := strconv.Atoi(args[0])
	if err != nil || (bits != 128 && bits != 256 && bits != 512) {
		return errArguments
	}
	password, err := GenShadowsocksPassword(bits)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, password)
	return nil
}

func generateX25519KeyPair(encoding *base64.Encoding) func([]string, *bytes.Buffer) error {
	return func(_ []string, out *bytes.Buffer) error {
		privateKey, err := GenX25519PrivateKey()
		if err != nil {
			return err
		}
		fmt.Fprintln(out, "PrivateKey: "+encoding.EncodeToString(privateKey.Bytes()))
		fmt.Fprintln(out, "PublicKey: "+encoding.EncodeToString(privateKey.PublicKey().Bytes()))
		return nil
	}
}

func generateECHKeyPair(args []string, out *bytes.Buffer) error {
	if len(args) < 1 {
		return errArguments
	}
	if len(args[0]) > maxServerNameLength {
		return fmt.Errorf("plain server name is longer than %d bytes", maxServerNameLength)
	}
	configBase64, keyPem, err := ech.GenECHConfig(args[0])
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "Config:", configBase64)
	fmt.Fprintln(out, "Key:", keyPem)
	return nil
}

func generateVlessMLKEM768(args []string, out *bytes.Buffer) error {
	var seed string
	if len(args) > 0 {
		seed = args[0]
	}
	seedBase64, clientBase64, hash32Base64, err := encryption.GenMLKEM768(seed)
	if err != nil {
		if seed != "" { // the original error does not name the expected encoding
			return fmt.Errorf("invalid ML-KEM-768 seed: expected %d bytes in unpadded base64url", encryption.MLKEM768SeedLength)
		}
		return err
	}
	fmt.Fprintln(out, "Seed: "+seedBase64)
	fmt.Fprintln(out, "Client: "+clientBase64)
	fmt.Fprintln(out, "Hash32: "+hash32Base64)
	writeLazyConfig(out, seedBase64, clientBase64)
	return nil
}

func generateVlessX25519(args []string, out *bytes.Buffer) error {
	var privateKey string
	if len(args) > 0 {
		privateKey = args[0]
	}
	privateKeyBase64, passwordBase64, hash32Base64, err := encryption.GenX25519(privateKey)
	if err != nil {
		if privateKey != "" { // the original error does not name the expected encoding
			return fmt.Errorf("invalid X25519 private key: expected %d bytes in unpadded base64url", encryption.X25519PrivateKeySize)
		}
		return err
	}
	fmt.Fprintln(out, "PrivateKey: "+privateKeyBase64)
	fmt.Fprintln(out, "Password: "+passwordBase64)
	fmt.Fprintln(out, "Hash32: "+hash32Base64)
	writeLazyConfig(out, privateKeyBase64, passwordBase64)
	return nil
}

func writeLazyConfig(out *bytes.Buffer, server, client string) {
	fmt.Fprintln(out, "-----------------------")
	fmt.Fprintln(out, "      Lazy-Config      ")
	fmt.Fprintln(out, "-----------------------")
	fmt.Fprintf(out, "[Server] decryption: \"mlkem768x25519plus.native.600s.%s\"\n", server)
	fmt.Fprintf(out, "[Client] encryption: \"mlkem768x25519plus.native.0rtt.%s\"\n", client)
}

func generateSudokuKeyPair(_ []string, out *bytes.Buffer) error {
	privateKey, publicKey, err := sudoku.GenKeyPair()
	if err != nil {
		return err
	}
	// Output: Available Private Key for client, Master Public Key for server
	fmt.Fprintln(out, "PrivateKey: "+privateKey)
	fmt.Fprintln(out, "PublicKey: "+publicKey)
	return nil
}
