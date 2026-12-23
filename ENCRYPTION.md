# Encryption in SKV

SKV can encrypt both keys and values with a password:

- **AES**: AES-256-GCM. Use this one to protect data.
- **SimpleCipher**: only obfuscation. It is not secure, whatever the password.

The password is checked when the database is opened: with a wrong one, `Open` returns
`ErrWrongPassword`; without encryption options, `ErrEncrypted`.

## Quick Start

### Without Encryption (Default)
```go
db, err := skv.Open("mydb.skv")
```

### With AES Encryption
```go
opts := &skv.Options{
    Encryption:         skv.EncryptionAES,
    EncryptionPassword: "my-secret-password",
}
db, err := skv.OpenWithOptions("mydb.skv", opts)
```

### With SimpleCipher Encryption
```go
opts := &skv.Options{
    Encryption:         skv.EncryptionSimpleCipher,
    EncryptionPassword: "my-secret-password",
}
db, err := skv.OpenWithOptions("mydb.skv", opts)
```

## Encryption + Compression

Encryption and compression work together seamlessly. The order is:

**Write**: `Original Data → Encrypt → Compress → Write to disk`  
**Read**: `Read from disk → Decompress → Decrypt → Original Data`

```go
opts := &skv.Options{
    Encryption:         skv.EncryptionAES,
    EncryptionPassword: "my-secret-password",
    Compression:        skv.CompressionSnappy,  // or CompressionLZ4
}
db, err := skv.OpenWithOptions("mydb.skv", opts)
```

## Encryption Types

### EncryptionNone (Default)
No encryption is applied. Data is stored in plaintext.

### EncryptionAES (Recommended)
- **AES-256-GCM** with a random nonce for each key and value
- The key is derived from the password with PBKDF2-HMAC-SHA256 (600,000 iterations) and a random salt
- Modified data is detected, as well as values moved to another key
- File sizes, the number of records and the approximate size of each one are not hidden, nor is
  the replacement of the whole file, or of a record by an older version of the same record

### EncryptionSimpleCipher
- Custom XOR-based cipher with FNV-1a hash
- Lightweight and fast
- Base64 encoding
- **Best for**: Data obfuscation, testing, learning
- **⚠️ Warning**: Not suitable for high-security applications

## How It Works

### Key and Value Encryption

Both keys and values are encrypted separately using the same password:

```go
// Simplified internal flow
encryptedKey   := encrypt(key, password)
encryptedValue := encrypt(value, password)
// Store: [encryptedKey, encryptedValue]
```

### Size Overhead

- **AES**: 28 bytes for each key and 28 for each value
- **SimpleCipher**: ~33% (Base64) + 4 bytes

### Key Size Limit

A key can have up to 255 bytes once encrypted: 227 bytes with AES.

## Databases from v0.8 and earlier

They still work with the same options, but keep their original encryption until they are
copied. It is weak: the password was used directly as the key, changes are not detected, and
neither is a wrong password. **Move them to the current encryption**:

```go
old, err := skv.OpenWithOptions("old.skv", &skv.Options{
    Encryption: skv.EncryptionAES, EncryptionPassword: "old-password"})
// ...
err = old.CopyTo("new.skv", &skv.Options{
    Encryption: skv.EncryptionAES, EncryptionPassword: "new-password"})
```

or `skv -e aes -p old-password copy old.skv new.skv --to-encryption aes --to-password new-password`.
Check the new file before deleting the old one. The same method changes the password of any
database, encrypts a plain one, or decrypts it.

## Security Considerations

### AES (Recommended for Production)

✅ **Use for**:
- Sensitive personal data
- Financial information
- API keys and tokens
- Production databases

**Best Practices**:
- Use strong, random passwords (16+ characters)
- Store passwords securely (environment variables, key vaults)
- Use different passwords for different databases
- Never hardcode passwords in source code

### SimpleCipher (Use with Caution)

⚠️ **Warning**: This is a custom encryption algorithm that has NOT been audited by security experts.

✅ **Suitable for**:
- Learning and experimentation
- Simple data obfuscation
- Non-sensitive testing data
- Personal projects

❌ **NOT suitable for**:
- Sensitive production data
- Personal or financial information
- Compliance requirements (GDPR, HIPAA, etc.)
- Any application requiring security guarantees

## Examples

### Basic Usage

```go
package main

import (
    "log"
    "github.com/jncss/skv"
)

func main() {
    opts := &skv.Options{
        Encryption:         skv.EncryptionAES,  // AES encryption
        EncryptionPassword: "super-secret-password",
    }
    
    db, err := skv.OpenWithOptions("secure.skv", opts)
    if err != nil {
        log.Fatal(err)
    }
    defer db.Close()
    
    // Store encrypted data
    db.Put([]byte("username"), []byte("alice"))
    db.Put([]byte("password"), []byte("secret123"))
    
    // Retrieve decrypted data
    username, _ := db.Get([]byte("username"))
    log.Printf("Username: %s", username)
}
```

### With Environment Variable Password

```go
import "os"

password := os.Getenv("DB_PASSWORD")
if password == "" {
    log.Fatal("DB_PASSWORD environment variable not set")
}

opts := &skv.Options{
    Encryption:         skv.EncryptionAES,
    EncryptionPassword: password,
}

db, err := skv.OpenWithOptions("secure.skv", opts)
```

### Multiple Databases with Different Passwords

```go
// User database
userOpts := &skv.Options{
    Encryption:         skv.EncryptionAES,
    EncryptionPassword: os.Getenv("USER_DB_PASSWORD"),
}
userDB, _ := skv.OpenWithOptions("users.skv", userOpts)

// Config database  
configOpts := &skv.Options{
    Encryption:         skv.EncryptionAES,
    EncryptionPassword: os.Getenv("CONFIG_DB_PASSWORD"),
}
configDB, _ := skv.OpenWithOptions("config.skv", configOpts)
```

## Backup and Restore with Encryption

**IMPORTANT**: Backup files preserve encryption state!

### How It Works

When you backup an encrypted database:
- ✅ Keys and values remain **encrypted** in the JSON file
- ✅ Encrypted data is encoded as Base64 in the JSON
- ✅ **Nobody can read the backup without the password**
- ✅ The backup file is secure even if stolen

The first record also contains the encryption parameters (`encryption`), which are needed to
restore it and are not secret.

### Creating Encrypted Backups

```go
// Open encrypted database
opts := &skv.Options{
    Encryption:         skv.EncryptionAES,
    EncryptionPassword: "secret123",
}
db, _ := skv.OpenWithOptions("secure.skv", opts)

// Put some data
db.Put([]byte("api_key"), []byte("sk_live_abc123..."))
db.Put([]byte("token"), []byte("bearer_xyz..."))

// Create backup - data stays encrypted!
db.Backup("backup.json")
db.Close()
```

The `backup.json` file contains **encrypted data only** - safe to store or transfer.

### Restoring Encrypted Backups

To restore, you **must use the same encryption password**:

```go
// Open database with SAME password
opts := &skv.Options{
    Encryption:         skv.EncryptionAES,
    EncryptionPassword: "secret123",  // Must match!
}
db, _ := skv.OpenWithOptions("restored.skv", opts)

// Restore from backup
db.Restore("backup.json")

// Data is now available (decrypted)
apiKey, _ := db.Get([]byte("api_key"))
fmt.Println(string(apiKey))  // sk_live_abc123...
```

### Security Notes

✅ **Backup files are secure**: Encrypted data stays encrypted in JSON  
✅ **Password required**: Cannot restore without the correct password  
✅ **No plaintext exposure**: Sensitive data never appears in backup files  
⚠️ **Same password required**: Backup and restore must use the same password  
⚠️ **Store backups safely**: While encrypted, still protect backup files  

### Wrong Password During Restore

If you try to restore with the wrong password:

```go
err := db.Restore("backup.json")
// errors.Is(err, skv.ErrWrongPassword), and nothing is restored
```

### Best Practices

1. **Same password for backup and restore**: Use identical encryption settings
2. **Test restores**: Verify backups can be restored successfully
3. **Secure backup storage**: Even encrypted backups should be protected
4. **Document passwords**: Keep secure record of which password was used
5. **Regular backups**: Encrypted databases can become unreadable if corrupted

## Error Handling

### Wrong Password

The password is checked when opening the database:

```go
// Wrong password
wrongOpts := &skv.Options{
    Encryption:         skv.EncryptionAES,
    EncryptionPassword: "WRONG-PASSWORD",
}

db, err := skv.OpenWithOptions("encrypted.skv", wrongOpts)
// errors.Is(err, skv.ErrWrongPassword)
```

### No Password Provided

```go
opts := &skv.Options{
    Encryption:         skv.EncryptionAES,
    EncryptionPassword: "", // Empty!
}

db, err := skv.OpenWithOptions("db.skv", opts)
// Returns error: "password required for aes encryption"
```

## File Format

Encrypted files have an encryption record after the header, stored twice in case one gets
damaged. It is a normal record with an empty key, whose data is:

| Field | Size |
|-------|------|
| Version (1) | 1 byte |
| Cipher (1 = AES-256-GCM, 2 = SimpleCipher) | 1 byte |
| PBKDF2 iterations, little endian | 4 bytes |
| Salt | 16 bytes |
| Password check | 32 bytes |

**If both copies are lost the data cannot be decrypted**, so keep backups.

## Performance

Opening takes about 0.1 s because of the key derivation. Compression is applied after
encryption, so **it has no effect with AES**.

## Testing

Run encryption tests:

```bash
go test -v -run TestEncryption
```

## See Also

- [SimpleCipher Documentation](https://github.com/jncss/simplecipher)
- [Example: 12-encryption](../examples/12-encryption/)
- [Compression Documentation](./COMPRESSION.md)

## FAQ

**Q: Can I change the encryption password later?**  
A: Copy the database with `CopyTo` or `skv copy`, and delete the old one.

**Q: Can I mix encrypted and non-encrypted data?**  
A: No. All data in a database is either encrypted or not, based on the Options used to open it.

**Q: What happens if I forget the password?**  
A: The data is unrecoverable. Always backup your passwords securely.

**Q: Can I switch between AES and SimpleCipher?**  
A: Only by copying it with `CopyTo` or `skv copy`.

**Q: Does encryption work with transactions?**  
A: Yes. Encryption is transparent to all SKV operations including transactions.

**Q: Does encryption work with indexes?**  
A: Yes, but indexes are kept in memory unencrypted, and **`SaveIndex` writes them to disk in plain text**.

**Q: Does encryption work with WAL?**  
A: Yes. Since v0.8.1 the WAL only contains file positions. Earlier versions wrote keys and values to the WAL **in plain text**, and left them there after a transaction. Opening and closing the database with v0.8.1 removes them.

**Q: Is there a performance difference between encryption types?**  
A: It is not significant. Use AES.
