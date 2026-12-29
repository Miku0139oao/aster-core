package age

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Miku0139oao/aster-core/common/utils"

	"github.com/metacubex/age"
	"github.com/metacubex/age/armor"
)

const FileHeader = armor.Header

// The parse errors of the age package quote their input, which can be a secret
// key even where a public key is expected. These replace them.
var (
	errInvalidSecretKey = errors.New("invalid age secret key")
	errInvalidPublicKey = errors.New("invalid age public key")
)

var globalSecretKeys []string

// parseIdentities parse age-secret-key to age.Identity
func parseIdentities(secretKey string) ([]age.Identity, error) {
	identities, err := age.ParseIdentities(strings.NewReader(secretKey))
	if err != nil {
		return nil, errInvalidSecretKey
	}
	return identities, nil
}

// parseRecipients parse age-public-key to age.Recipient
func parseRecipients(publicKey string) ([]age.Recipient, error) {
	recipients, err := age.ParseRecipients(strings.NewReader(publicKey))
	if err != nil {
		return nil, errInvalidPublicKey
	}
	return recipients, nil
}

// convertToRecipient convert age.Identity to age.Recipient
func convertToRecipient(identity age.Identity) (age.Recipient, error) {
	switch identity := identity.(type) {
	case *age.X25519Identity:
		return identity.Recipient(), nil
	case *age.HybridIdentity:
		return identity.Recipient(), nil
	default:
		return nil, fmt.Errorf("unexpected identity type: %T", identity)
	}
}

// ToPublicKeys convert age-secret-key to age-public-key
func ToPublicKeys(secretKeys ...string) (publicKeys []string, err error) {
	for _, secretKey := range secretKeys {
		identities, err := parseIdentities(secretKey)
		if err != nil {
			return nil, err
		}
		for _, identity := range identities {
			recipient, err := convertToRecipient(identity)
			if err != nil {
				return nil, err
			}
			publicKeys = append(publicKeys, fmt.Sprint(recipient))
		}
	}
	return
}

// SetGlobalSecretKeys set global secret keys, which will be used when decrypting
func SetGlobalSecretKeys(secretKeys ...string) {
	globalSecretKeys = append(globalSecretKeys[:0], secretKeys...)
}

// VeritySecretKeys check if the secret key is valid
func VeritySecretKeys(secretKeys ...string) error {
	for _, secretKey := range secretKeys {
		if _, err := parseIdentities(secretKey); err != nil {
			return err
		}
	}
	return nil
}

// VerityPublicKeys check if the public key is valid
func VerityPublicKeys(publicKeys ...string) error {
	for _, publicKey := range publicKeys {
		if _, err := parseRecipients(publicKey); err != nil {
			return err
		}
	}
	return nil
}

// DecryptBytes decrypt age armor format encrypted data
// if not the age armor format, return original data
func DecryptBytes(data []byte, secretKeys ...string) ([]byte, error) {
	if !strings.HasPrefix(string(data), FileHeader) { // not age armor format
		return data, nil
	}
	var identities []age.Identity
	for _, secretKey := range secretKeys {
		if secretKey == "" { // e.g. a proxy-provider without its own age-secret-key
			continue // the empty key must be skipped so the global secret keys are still used.
		}
		identity, err := parseIdentities(secretKey)
		if err != nil {
			return nil, err
		}
		identities = append(identities, identity...)
	}
	for _, secretKey := range globalSecretKeys {
		identity, err := parseIdentities(secretKey)
		if err != nil {
			return nil, err
		}
		identities = append(identities, identity...)
	}

	r, err := age.Decrypt(armor.NewReader(bytes.NewReader(data)), identities...)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

// EncryptBytes encrypt data with age armor format
func EncryptBytes(data []byte, publicKeys ...string) ([]byte, error) {
	var recipients []age.Recipient
	for _, publicKey := range publicKeys {
		recipient, err := parseRecipients(publicKey)
		if err != nil {
			return nil, err
		}
		recipients = append(recipients, recipient...)
	}
	buf := &bytes.Buffer{}
	armorWriter := armor.NewWriter(buf)
	w, err := age.Encrypt(armorWriter, recipients...)
	if err != nil {
		return nil, err
	}
	_, err = w.Write(data)
	if err != nil {
		return nil, err
	}
	err = w.Close()
	if err != nil {
		return nil, err
	}
	err = armorWriter.Close()
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// GenX25519KeyPair generate x25519 recipient type age-secret-key and age-public-key
func GenX25519KeyPair() (secretKey string, publicKey string, err error) {
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		return "", "", err
	}
	return identity.String(), identity.Recipient().String(), nil
}

// GenHybridKeyPair generate mlkem768-x25519 hybrid post-quantum recipient type age-secret-key and age-public-key
func GenHybridKeyPair() (secretKey string, publicKey string, err error) {
	identity, err := age.GenerateHybridIdentity()
	if err != nil {
		return "", "", err
	}
	return identity.String(), identity.Recipient().String(), nil
}

// Main runs the age command on the standard streams. It exits with status 2 when
// the arguments are wrong and with status 1 on any other error.
func Main(args []string) {
	err := Run(args, os.Stdin, os.Stdout)
	if err == nil {
		return
	}
	fmt.Fprintln(os.Stderr, err)
	var usageErr *utils.UsageError
	if errors.As(err, &usageErr) {
		os.Exit(2)
	}
	os.Exit(1)
}
