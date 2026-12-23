package skv

// EncryptionType represents the type of encryption algorithm to use
type EncryptionType int

const (
	// EncryptionNone means no encryption is applied
	EncryptionNone EncryptionType = iota
	// EncryptionAES uses AES-256-GCM with a key derived from the password.
	// Databases created by v0.8 and earlier keep using their original encryption
	EncryptionAES
	// EncryptionSimpleCipher uses the simplecipher library with custom cipher.
	// It is only obfuscation: use EncryptionAES to protect data
	EncryptionSimpleCipher
)

// String returns the string representation of the encryption type
func (e EncryptionType) String() string {
	switch e {
	case EncryptionNone:
		return "none"
	case EncryptionAES:
		return "aes"
	case EncryptionSimpleCipher:
		return "simplecipher"
	default:
		return "unknown"
	}
}

// encryptor is an internal interface for encryption operations. Values are
// encrypted together with the plain key they belong to
type encryptor interface {
	encryptKey(key []byte) ([]byte, error)
	decryptKey(data []byte) ([]byte, error)
	encryptValue(key, value []byte) ([]byte, error)
	decryptValue(key, data []byte) ([]byte, error)
}

// noEncryption is a no-op encryptor
type noEncryption struct{}

func (*noEncryption) encryptKey(key []byte) ([]byte, error)        { return key, nil }
func (*noEncryption) decryptKey(data []byte) ([]byte, error)       { return data, nil }
func (*noEncryption) encryptValue(_, value []byte) ([]byte, error) { return value, nil }
func (*noEncryption) decryptValue(_, data []byte) ([]byte, error)  { return data, nil }
