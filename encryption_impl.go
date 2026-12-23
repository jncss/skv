package skv

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/jncss/easyaes"
	"github.com/jncss/simplecipher"
)

var (
	// ErrWrongPassword is returned when the password does not match the database
	ErrWrongPassword = errors.New("wrong password")

	// ErrEncrypted is returned when opening an encrypted database without encryption
	ErrEncrypted = errors.New("database is encrypted")
)

// Since v0.9.0, encrypted files start with an encryption record: a record with
// an empty key, which is not valid for user data. Its content is:
//
//	version (1) + cipher (1) + PBKDF2 iterations (4) + salt (16) + check (32)
//
// It is stored twice, because without the salt the data is unrecoverable.
const (
	encryptionVersion    = 1
	encryptionSaltSize   = 16
	encryptionCheckSize  = 32
	encryptionInfoSize   = 1 + 1 + 4 + encryptionSaltSize + encryptionCheckSize
	encryptionInfoCopies = 2
	maxKDFIterations     = 100_000_000 // Protection against corrupted or malicious files
)

// kdfIterations is the PBKDF2 cost of new databases. The tests reduce it
var kdfIterations = 600_000

// newEncryptionInfo creates the encryption record of a new database
func newEncryptionInfo(encType EncryptionType, password string) ([]byte, encryptor, error) {
	info := make([]byte, 0, encryptionInfoSize)
	info = append(info, encryptionVersion, byte(encType))
	info = binary.LittleEndian.AppendUint32(info, uint32(kdfIterations))
	salt := make([]byte, encryptionSaltSize)
	if _, err := rand.Read(salt); err != nil {
		return nil, nil, fmt.Errorf("error generating salt: %w", err)
	}
	info = append(info, salt...)

	key, check, err := deriveKeys(info, password)
	if err != nil {
		return nil, nil, err
	}
	enc, err := newCipher(encType, key, password)
	return append(info, check...), enc, err
}

// openEncryptionInfo checks the password and returns the encryptor of a database
func openEncryptionInfo(info []byte, encType EncryptionType, password string) (encryptor, error) {
	if len(info) != encryptionInfoSize || info[0] != encryptionVersion {
		return nil, errors.New("unsupported encryption format")
	}
	stored := EncryptionType(info[1])
	if encType == EncryptionNone {
		return nil, fmt.Errorf("%w with %s", ErrEncrypted, stored)
	}
	if encType != stored {
		return nil, fmt.Errorf("%w with %s, not %s", ErrEncrypted, stored, encType)
	}
	key, check, err := deriveKeys(info, password)
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare(check, info[encryptionInfoSize-encryptionCheckSize:]) != 1 {
		return nil, ErrWrongPassword
	}
	return newCipher(encType, key, password)
}

// deriveKeys returns the encryption key and the value used to check the password
func deriveKeys(info []byte, password string) (key, check []byte, err error) {
	iterations := binary.LittleEndian.Uint32(info[2:])
	if iterations == 0 || iterations > maxKDFIterations {
		return nil, nil, errors.New("invalid encryption parameters")
	}
	salt := info[6 : 6+encryptionSaltSize]
	master, err := pbkdf2.Key(sha256.New, password, salt, int(iterations), 32)
	if err != nil {
		return nil, nil, fmt.Errorf("error deriving key: %w", err)
	}
	if key, err = hkdf.Expand(sha256.New, master, "skv encryption key", 32); err != nil {
		return nil, nil, fmt.Errorf("error deriving key: %w", err)
	}
	if check, err = hkdf.Expand(sha256.New, master, "skv password check", encryptionCheckSize); err != nil {
		return nil, nil, fmt.Errorf("error deriving key: %w", err)
	}
	return key, check, nil
}

func newCipher(encType EncryptionType, key []byte, password string) (encryptor, error) {
	if encType != EncryptionAES {
		return legacyEncryptor(encType, password)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &gcmEncryptor{gcm}, nil
}

// gcmEncryptor uses AES-256-GCM. Values are bound to their key, so records
// cannot be modified or exchanged without being detected
type gcmEncryptor struct {
	gcm cipher.AEAD
}

func keyContext() []byte             { return []byte("k") }
func valueContext(key []byte) []byte { return append([]byte("v"), key...) }

func (e *gcmEncryptor) encryptKey(key []byte) ([]byte, error) {
	return e.gcm.Seal(nil, nil, key, keyContext()), nil
}

func (e *gcmEncryptor) decryptKey(data []byte) ([]byte, error) {
	return e.gcm.Open(nil, nil, data, keyContext())
}

func (e *gcmEncryptor) encryptValue(key, value []byte) ([]byte, error) {
	return e.gcm.Seal(nil, nil, value, valueContext(key)), nil
}

func (e *gcmEncryptor) decryptValue(key, data []byte) ([]byte, error) {
	return e.gcm.Open(nil, nil, data, valueContext(key))
}

// textEncryptor adapts the string functions of easyaes and simplecipher
type textEncryptor struct {
	encrypt func(text string) (string, error)
	decrypt func(text string) (string, error)
}

// legacyEncryptor returns the encryption used by v0.8 and earlier. SimpleCipher
// is still used by new databases
func legacyEncryptor(encType EncryptionType, password string) (encryptor, error) {
	switch encType {
	case EncryptionAES:
		return &textEncryptor{
			encrypt: func(text string) (string, error) { return easyaes.EncryptStringB64(password, text) },
			decrypt: func(text string) (string, error) { return easyaes.DecryptStringB64(password, text) },
		}, nil
	case EncryptionSimpleCipher:
		return &textEncryptor{
			encrypt: func(text string) (string, error) { return simplecipher.EncryptStringB64(text, password), nil },
			decrypt: func(text string) (string, error) { return simplecipher.DecryptStringB64(text, password) },
		}, nil
	default:
		return nil, fmt.Errorf("unknown encryption type: %d", encType)
	}
}

func (e *textEncryptor) encryptKey(key []byte) ([]byte, error) {
	text, err := e.encrypt(string(key))
	return []byte(text), err
}

func (e *textEncryptor) decryptKey(data []byte) (result []byte, err error) {
	// These libraries panic if the data is too short, e.g. because it is not encrypted
	defer func() {
		if r := recover(); r != nil {
			result, err = nil, fmt.Errorf("decryption failed: %v", r)
		}
	}()
	text, err := e.decrypt(string(data))
	return []byte(text), err
}

func (e *textEncryptor) encryptValue(_, value []byte) ([]byte, error) { return e.encryptKey(value) }

func (e *textEncryptor) decryptValue(_, data []byte) ([]byte, error) { return e.decryptKey(data) }
