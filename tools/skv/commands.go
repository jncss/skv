package main

import (
	"encoding/hex"
	"fmt"
	"os"
	"strings"

	"github.com/jncss/skv"
)

// Global flags
var hexDump bool
var compressionType string = "none"
var encryptionType string = "none"
var encryptionPassword string = ""

// parseFlags parses global flags from args
func parseFlags() []string {
	remaining := []string{os.Args[0]}
	for i := 1; i < len(os.Args); i++ {
		arg := os.Args[i]
		if arg == "--hex" || arg == "-x" {
			hexDump = true
		} else if arg == "--compression" || arg == "-c" {
			if i+1 < len(os.Args) {
				i++ // Move to next arg
				compressionType = os.Args[i]
			} else {
				fmt.Fprintln(os.Stderr, "Error: --compression requires an argument (none, snappy, lz4)")
				os.Exit(1)
			}
		} else if arg == "--encryption" || arg == "-e" {
			if i+1 < len(os.Args) {
				i++ // Move to next arg
				encryptionType = os.Args[i]
			} else {
				fmt.Fprintln(os.Stderr, "Error: --encryption requires an argument (none, aes, simplecipher)")
				os.Exit(1)
			}
		} else if arg == "--password" || arg == "-p" {
			if i+1 < len(os.Args) {
				i++ // Move to next arg
				encryptionPassword = os.Args[i]
			} else {
				fmt.Fprintln(os.Stderr, "Error: --password requires an argument")
				os.Exit(1)
			}
		} else {
			remaining = append(remaining, arg)
		}
	}
	return remaining
}

// getCompressionOption returns the compression option based on the flag
func getCompressionOption() skv.CompressionType {
	switch compressionType {
	case "none":
		return skv.CompressionNone
	case "snappy":
		return skv.CompressionSnappy
	case "lz4":
		return skv.CompressionLZ4
	default:
		fmt.Fprintf(os.Stderr, "Invalid compression type: %s (use none, snappy, or lz4)\n", compressionType)
		os.Exit(1)
		return skv.CompressionNone
	}
}

// getEncryptionOption returns the encryption option based on the flag
func getEncryptionOption() skv.EncryptionType {
	return parseEncryption(encryptionType)
}

func parseEncryption(name string) skv.EncryptionType {
	switch name {
	case "none":
		return skv.EncryptionNone
	case "aes":
		return skv.EncryptionAES
	case "simplecipher":
		return skv.EncryptionSimpleCipher
	default:
		fmt.Fprintf(os.Stderr, "Invalid encryption type: %s (use none, aes, or simplecipher)\n", name)
		os.Exit(1)
		return skv.EncryptionNone
	}
}

// openDatabase opens a database with the configured compression and encryption
func openDatabase(path string) (*skv.SKV, error) {
	encryption := getEncryptionOption()

	// Validate password if encryption is enabled
	if encryption != skv.EncryptionNone && encryptionPassword == "" {
		fmt.Fprintln(os.Stderr, "Error: --password is required when using encryption")
		os.Exit(1)
	}

	return skv.OpenWithOptions(path, &skv.Options{
		Compression:        getCompressionOption(),
		Encryption:         encryption,
		EncryptionPassword: encryptionPassword,
	})
}

// formatHex formats a string as hexdump
func formatHex(s string) string {
	data := []byte(s)
	if len(data) == 0 {
		return "(empty)"
	}

	var builder strings.Builder
	for i := 0; i < len(data); i += 16 {
		// Offset
		builder.WriteString(fmt.Sprintf("%08x  ", i))

		// Hex bytes
		end := i + 16
		if end > len(data) {
			end = len(data)
		}

		for j := i; j < i+16; j++ {
			if j < end {
				builder.WriteString(fmt.Sprintf("%02x ", data[j]))
			} else {
				builder.WriteString("   ")
			}
			if j == i+7 {
				builder.WriteString(" ")
			}
		}

		// ASCII representation
		builder.WriteString(" |")
		for j := i; j < end; j++ {
			if data[j] >= 32 && data[j] <= 126 {
				builder.WriteByte(data[j])
			} else {
				builder.WriteByte('.')
			}
		}
		builder.WriteString("|")

		if i+16 < len(data) {
			builder.WriteString("\n")
		}
	}

	return builder.String()
}

// formatHexCompact formats a string as compact hex (like "48656c6c6f")
func formatHexCompact(s string) string {
	return hex.EncodeToString([]byte(s))
}

// handlePut stores a new key-value pair
func handlePut() {
	if len(os.Args) != 5 {
		fmt.Fprintln(os.Stderr, "Usage: skv put <database> <key> <value>")
		os.Exit(1)
	}

	dbPath := os.Args[2]
	key := os.Args[3]
	value := os.Args[4]

	db, err := openDatabase(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	err = db.PutString(key, value)
	if err != nil {
		if err == skv.ErrKeyExists {
			fmt.Fprintf(os.Stderr, "Error: Key '%s' already exists. Use 'update' to modify it.\n", key)
		} else {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		}
		os.Exit(1)
	}

	fmt.Printf("✓ Stored key '%s'\n", key)
}

// handleGet retrieves a value
func handleGet() {
	if len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "Usage: skv get <database> <key>")
		os.Exit(1)
	}

	dbPath := os.Args[2]
	key := os.Args[3]

	db, err := openDatabase(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	value, err := db.GetString(key)
	if err != nil {
		if err == skv.ErrKeyNotFound {
			fmt.Fprintf(os.Stderr, "Error: Key '%s' not found\n", key)
		} else {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		}
		os.Exit(1)
	}

	if hexDump {
		fmt.Println(formatHex(value))
	} else {
		fmt.Print(value)
	}
}

// handleUpdate updates an existing key
func handleUpdate() {
	if len(os.Args) != 5 {
		fmt.Fprintln(os.Stderr, "Usage: skv update <database> <key> <value>")
		os.Exit(1)
	}

	dbPath := os.Args[2]
	key := os.Args[3]
	value := os.Args[4]

	db, err := openDatabase(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	err = db.UpdateString(key, value)
	if err != nil {
		if err == skv.ErrKeyNotFound {
			fmt.Fprintf(os.Stderr, "Error: Key '%s' not found. Use 'put' to create it.\n", key)
		} else {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		}
		os.Exit(1)
	}

	fmt.Printf("✓ Updated key '%s'\n", key)
}

// handleDelete deletes a key
func handleDelete() {
	if len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "Usage: skv delete <database> <key>")
		os.Exit(1)
	}

	dbPath := os.Args[2]
	key := os.Args[3]

	db, err := openDatabase(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	err = db.DeleteString(key)
	if err != nil {
		if err == skv.ErrKeyNotFound {
			fmt.Fprintf(os.Stderr, "Error: Key '%s' not found\n", key)
		} else {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		}
		os.Exit(1)
	}

	fmt.Printf("✓ Deleted key '%s'\n", key)
}

// handleExists checks if a key exists
func handleExists() {
	if len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "Usage: skv exists <database> <key>")
		os.Exit(1)
	}

	dbPath := os.Args[2]
	key := os.Args[3]

	db, err := openDatabase(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	exists := db.ExistsString(key)
	fmt.Println(exists)
}

// handleCount counts active keys
func handleCount() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "Usage: skv count <database>")
		os.Exit(1)
	}

	dbPath := os.Args[2]

	db, err := openDatabase(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	count := db.Count()
	fmt.Println(count)
}

// handleKeys lists all keys
func handleKeys() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "Usage: skv keys <database>")
		os.Exit(1)
	}

	dbPath := os.Args[2]

	db, err := openDatabase(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	keys, err := db.KeysString()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error getting keys: %v\n", err)
		os.Exit(1)
	}

	for _, key := range keys {
		if hexDump {
			fmt.Println(formatHex(key))
		} else {
			fmt.Println(key)
		}
	}
}

// handleClear removes all keys
func handleClear() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "Usage: skv clear <database>")
		os.Exit(1)
	}

	dbPath := os.Args[2]

	db, err := openDatabase(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	err = db.Clear()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error clearing database: %v\n", err)
		os.Exit(1)
	}

	fmt.Println("✓ Database cleared")
}

// handleForEach iterates over all key-value pairs
func handleForEach() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "Usage: skv foreach <database>")
		os.Exit(1)
	}

	dbPath := os.Args[2]

	db, err := openDatabase(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	err = db.ForEachString(func(key string, value string) error {
		if hexDump {
			fmt.Println("Key:")
			fmt.Println(formatHex(key))
			fmt.Println("Value:")
			fmt.Println(formatHex(value))
			fmt.Println()
		} else {
			fmt.Printf("%s=%s\n", key, value)
		}
		return nil
	})

	if err != nil {
		fmt.Fprintf(os.Stderr, "Error iterating: %v\n", err)
		os.Exit(1)
	}
}

// handlePutFile stores file contents
func handlePutFile() {
	if len(os.Args) != 5 {
		fmt.Fprintln(os.Stderr, "Usage: skv putfile <database> <key> <filepath>")
		os.Exit(1)
	}

	dbPath := os.Args[2]
	key := os.Args[3]
	filePath := os.Args[4]

	db, err := openDatabase(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	err = db.PutFile(key, filePath)
	if err != nil {
		if err == skv.ErrKeyExists {
			fmt.Fprintf(os.Stderr, "Error: Key '%s' already exists. Use 'updatefile' to modify it.\n", key)
		} else {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		}
		os.Exit(1)
	}

	// Get file size for feedback
	info, _ := os.Stat(filePath)
	fmt.Printf("✓ Stored file '%s' under key '%s' (%d bytes)\n", filePath, key, info.Size())
}

// handleGetFile retrieves value to file
func handleGetFile() {
	if len(os.Args) != 5 {
		fmt.Fprintln(os.Stderr, "Usage: skv getfile <database> <key> <filepath>")
		os.Exit(1)
	}

	dbPath := os.Args[2]
	key := os.Args[3]
	filePath := os.Args[4]

	db, err := openDatabase(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	err = db.GetFile(key, filePath)
	if err != nil {
		if err == skv.ErrKeyNotFound {
			fmt.Fprintf(os.Stderr, "Error: Key '%s' not found\n", key)
		} else {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		}
		os.Exit(1)
	}

	info, _ := os.Stat(filePath)
	fmt.Printf("✓ Retrieved to '%s' (%d bytes)\n", filePath, info.Size())
}

// handleUpdateFile updates with file contents
func handleUpdateFile() {
	if len(os.Args) != 5 {
		fmt.Fprintln(os.Stderr, "Usage: skv updatefile <database> <key> <filepath>")
		os.Exit(1)
	}

	dbPath := os.Args[2]
	key := os.Args[3]
	filePath := os.Args[4]

	db, err := openDatabase(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	err = db.UpdateFile(key, filePath)
	if err != nil {
		if err == skv.ErrKeyNotFound {
			fmt.Fprintf(os.Stderr, "Error: Key '%s' not found. Use 'putfile' to create it.\n", key)
		} else {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		}
		os.Exit(1)
	}

	info, _ := os.Stat(filePath)
	fmt.Printf("✓ Updated key '%s' with file '%s' (%d bytes)\n", key, filePath, info.Size())
}

// handlePutStream streams file to database
func handlePutStream() {
	if len(os.Args) != 5 {
		fmt.Fprintln(os.Stderr, "Usage: skv putstream <database> <key> <filepath>")
		os.Exit(1)
	}

	dbPath := os.Args[2]
	key := os.Args[3]
	filePath := os.Args[4]

	db, err := openDatabase(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	// Open file
	file, err := os.Open(filePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening file: %v\n", err)
		os.Exit(1)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error getting file info: %v\n", err)
		os.Exit(1)
	}

	err = db.PutStreamString(key, file, info.Size())
	if err != nil {
		if err == skv.ErrKeyExists {
			fmt.Fprintf(os.Stderr, "Error: Key '%s' already exists. Use 'updatestream' to modify it.\n", key)
		} else {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		}
		os.Exit(1)
	}

	fmt.Printf("✓ Streamed file '%s' to key '%s' (%d bytes)\n", filePath, key, info.Size())
}

// handleGetStream streams value to file
func handleGetStream() {
	if len(os.Args) != 5 {
		fmt.Fprintln(os.Stderr, "Usage: skv getstream <database> <key> <filepath>")
		os.Exit(1)
	}

	dbPath := os.Args[2]
	key := os.Args[3]
	filePath := os.Args[4]

	db, err := openDatabase(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	// Create output file
	file, err := os.Create(filePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error creating file: %v\n", err)
		os.Exit(1)
	}
	defer file.Close()

	n, err := db.GetStreamString(key, file)
	if err != nil {
		if err == skv.ErrKeyNotFound {
			fmt.Fprintf(os.Stderr, "Error: Key '%s' not found\n", key)
		} else {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		}
		os.Exit(1)
	}

	fmt.Printf("✓ Streamed to '%s' (%d bytes)\n", filePath, n)
}

// handleUpdateStream updates via streaming
func handleUpdateStream() {
	if len(os.Args) != 5 {
		fmt.Fprintln(os.Stderr, "Usage: skv updatestream <database> <key> <filepath>")
		os.Exit(1)
	}

	dbPath := os.Args[2]
	key := os.Args[3]
	filePath := os.Args[4]

	db, err := openDatabase(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	// Open file
	file, err := os.Open(filePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening file: %v\n", err)
		os.Exit(1)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error getting file info: %v\n", err)
		os.Exit(1)
	}

	err = db.UpdateStreamString(key, file, info.Size())
	if err != nil {
		if err == skv.ErrKeyNotFound {
			fmt.Fprintf(os.Stderr, "Error: Key '%s' not found. Use 'putstream' to create it.\n", key)
		} else {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		}
		os.Exit(1)
	}

	fmt.Printf("✓ Updated key '%s' via streaming (%d bytes)\n", key, info.Size())
}

// handlePutBatch stores multiple key-value pairs
func handlePutBatch() {
	if len(os.Args) < 4 || (len(os.Args)-3)%2 != 0 {
		fmt.Fprintln(os.Stderr, "Usage: skv putbatch <database> <key1> <value1> <key2> <value2> ...")
		os.Exit(1)
	}

	dbPath := os.Args[2]

	db, err := openDatabase(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	// Build batch map
	batch := make(map[string]string)
	for i := 3; i < len(os.Args); i += 2 {
		key := os.Args[i]
		value := os.Args[i+1]
		batch[key] = value
	}

	err = db.PutBatchString(batch)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("✓ Stored %d key-value pairs\n", len(batch))
}

// handleGetBatch retrieves multiple keys
func handleGetBatch() {
	if len(os.Args) < 4 {
		fmt.Fprintln(os.Stderr, "Usage: skv getbatch <database> <key1> <key2> <key3> ...")
		os.Exit(1)
	}

	dbPath := os.Args[2]
	keys := os.Args[3:]

	db, err := openDatabase(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	result, err := db.GetBatchString(keys)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	for key, value := range result {
		if hexDump {
			fmt.Println("Key:")
			fmt.Println(formatHex(key))
			fmt.Println("Value:")
			fmt.Println(formatHex(value))
			fmt.Println()
		} else {
			fmt.Printf("%s=%s\n", key, value)
		}
	}
}

// handleBackup creates JSON backup
func handleBackup() {
	if len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "Usage: skv backup <database> <json-file>")
		os.Exit(1)
	}

	dbPath := os.Args[2]
	backupPath := os.Args[3]

	db, err := openDatabase(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	err = db.Backup(backupPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error creating backup: %v\n", err)
		os.Exit(1)
	}

	info, _ := os.Stat(backupPath)
	count := db.Count()
	fmt.Printf("✓ Backup created: %s (%d keys, %d bytes)\n", backupPath, count, info.Size())
}

// handleRestore restores from JSON backup
func handleRestore() {
	if len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "Usage: skv restore <database> <json-file>")
		os.Exit(1)
	}

	dbPath := os.Args[2]
	backupPath := os.Args[3]

	db, err := openDatabase(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	err = db.Restore(backupPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error restoring backup: %v\n", err)
		os.Exit(1)
	}

	count := db.Count()
	fmt.Printf("✓ Restored from backup (%d keys)\n", count)
}

// handleVerify checks database integrity
func handleVerify() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "Usage: skv verify <database>")
		os.Exit(1)
	}

	dbPath := os.Args[2]

	db, err := openDatabase(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	stats, err := db.Verify()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error verifying database: %v\n", err)
		os.Exit(1)
	}

	fmt.Println("Database Statistics:")
	fmt.Println("====================")
	fmt.Printf("Total Records:    %d\n", stats.TotalRecords)
	fmt.Printf("Active Records:   %d\n", stats.ActiveRecords)
	fmt.Printf("Deleted Records:  %d\n", stats.DeletedRecords)
	fmt.Println()
	fmt.Printf("File Size:        %d bytes (%.2f MB)\n", stats.FileSize, float64(stats.FileSize)/1024/1024)
	fmt.Printf("Header Size:      %d bytes\n", stats.HeaderSize)
	fmt.Printf("Data Size:        %d bytes (%.2f MB)\n", stats.DataSize, float64(stats.DataSize)/1024/1024)
	fmt.Printf("Wasted Space:     %d bytes (%.2f MB)\n", stats.WastedSpace, float64(stats.WastedSpace)/1024/1024)
	fmt.Printf("Padding Bytes:    %d bytes\n", stats.PaddingBytes)
	fmt.Println()
	fmt.Printf("Wasted Percent:   %.2f%%\n", stats.WastedPercent)
	fmt.Printf("Efficiency:       %.2f%%\n", stats.Efficiency)
	fmt.Println()
	fmt.Printf("Avg Key Size:     %.2f bytes\n", stats.AverageKeySize)
	fmt.Printf("Avg Data Size:    %.2f bytes\n", stats.AverageDataSize)
	fmt.Println()

	if stats.WastedPercent > 30 {
		fmt.Println("⚠ Warning: Wasted space > 30%. Consider running 'skv compact' to optimize.")
	} else {
		fmt.Println("✓ Database health: Good")
	}
}

// handleCompact removes deleted records
func handleCompact() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "Usage: skv compact <database>")
		os.Exit(1)
	}

	dbPath := os.Args[2]

	db, err := openDatabase(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening database: %v\n", err)
		os.Exit(1)
	}

	// Get stats before compaction
	statsBefore, _ := db.Verify()
	sizeBefore := statsBefore.FileSize

	err = db.Compact()
	if err != nil {
		db.Close()
		fmt.Fprintf(os.Stderr, "Error compacting database: %v\n", err)
		os.Exit(1)
	}

	// Get stats after compaction
	statsAfter, _ := db.Verify()
	sizeAfter := statsAfter.FileSize

	db.Close()

	saved := sizeBefore - sizeAfter
	savedPercent := float64(saved) / float64(sizeBefore) * 100

	fmt.Println("✓ Database compacted")
	fmt.Printf("Size before: %d bytes (%.2f MB)\n", sizeBefore, float64(sizeBefore)/1024/1024)
	fmt.Printf("Size after:  %d bytes (%.2f MB)\n", sizeAfter, float64(sizeAfter)/1024/1024)
	fmt.Printf("Saved:       %d bytes (%.2f MB, %.1f%%)\n", saved, float64(saved)/1024/1024, savedPercent)
}

func handleAudit() {
	if len(os.Args) < 3 {
		fmt.Fprintf(os.Stderr, "Usage: skv audit <database>\n")
		os.Exit(1)
	}

	opts := skv.DefaultOptions()
	opts.Encryption = getEncryptionOption()
	opts.EncryptionPassword = encryptionPassword
	audit, err := skv.AuditFile(os.Args[2], opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error auditing database: %v\n", err)
		os.Exit(1)
	}

	for _, key := range audit {
		problem := "more than one active value"
		if key.Hidden {
			problem = "hidden by v0.8.0 and earlier"
		}
		fmt.Printf("%q: %s\n", key.Key, problem)
		for _, version := range key.Versions {
			mark := " "
			if version.Current {
				mark = "*"
			}
			value := version.Value
			suffix := ""
			if len(value) > 60 {
				value, suffix = value[:60], "..."
			}
			fmt.Printf("  %s 0x%08x  %d bytes  %q%s\n", mark, version.Position, len(version.Value), value, suffix)
		}
	}
	fmt.Printf("%d affected keys (* = value used by v0.8.1)\n", len(audit))
}

func handleCopy() {
	if len(os.Args) < 4 {
		fmt.Fprintf(os.Stderr, "Usage: skv copy <source> <new-database> [--to-encryption <type> --to-password <password>]\n")
		os.Exit(1)
	}
	encryption, password := parseEncryption("none"), ""
	for i := 4; i < len(os.Args); i += 2 {
		if i+1 >= len(os.Args) {
			fmt.Fprintf(os.Stderr, "Error: %s requires an argument\n", os.Args[i])
			os.Exit(1)
		}
		switch os.Args[i] {
		case "--to-encryption":
			encryption = parseEncryption(os.Args[i+1])
		case "--to-password":
			password = os.Args[i+1]
		default:
			fmt.Fprintf(os.Stderr, "Error: unknown option %s\n", os.Args[i])
			os.Exit(1)
		}
	}
	if _, err := os.Stat(os.Args[2]); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	db, err := openDatabase(os.Args[2])
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()
	err = db.CopyTo(os.Args[3], &skv.Options{
		Compression:        getCompressionOption(),
		Encryption:         encryption,
		EncryptionPassword: password,
	})
	if err != nil {
		db.Close()
		fmt.Fprintf(os.Stderr, "Error copying database: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("✓ Copied %d keys to %s (encryption: %s)\n", db.Count(), os.Args[3], encryption)
}

func handleRecover() {
	if len(os.Args) < 4 {
		fmt.Fprintf(os.Stderr, "Usage: skv recover <corrupted.skv> <recovered.skv>\n")
		os.Exit(1)
	}

	stats, err := skv.RecoverFile(os.Args[2], os.Args[3])
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error recovering database: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("✓ Recovery complete\n")
	fmt.Printf("  Total records recovered: %d\n", stats.Records)
	fmt.Printf("  Invalid bytes skipped: %d\n", stats.SkippedBytes)
	fmt.Printf("  Recovered database: %s\n", os.Args[3])
	fmt.Printf("If the original was encrypted, use the same encryption and password to open it\n")
}
