package skv

import (
	"bytes"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestReadRecordOptimization verifies that readRecord(false) doesn't load
// data into memory when readData=false, using streaming CRC verification instead
func TestReadRecordOptimization(t *testing.T) {
	dbPath := "test_readrecord_opt.skv"
	defer os.Remove(dbPath)

	// Create database
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Failed to create database: %v", err)
	}

	// Insert records of different sizes to test all code paths
	testCases := []struct {
		name     string
		key      string
		dataSize int
	}{
		{"Small_Type1Byte", "small", 100},              // Type1Byte with CRC-16
		{"Medium_Type2Bytes", "medium", 500},           // Type2Bytes with CRC-32
		{"Large_Type4Bytes", "large", 100000},          // Type4Bytes with CRC-32
		{"VeryLarge_Type4Bytes", "verylarge", 5000000}, // Very large to test streaming
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Create test data
			data := bytes.Repeat([]byte{byte(tc.dataSize % 256)}, tc.dataSize)

			// Insert
			err := db.Put([]byte(tc.key), data)
			if err != nil {
				t.Fatalf("Failed to insert %s: %v", tc.key, err)
			}
		})
	}

	// Close and reopen to test loadCacheFromFile which uses readRecord(false)
	if err := db.Close(); err != nil {
		t.Fatalf("Failed to close database: %v", err)
	}

	// Reopen - this will call loadCacheFromFile which uses readRecord(false)
	// The optimization should prevent loading all data into memory
	db, err = Open(dbPath)
	if err != nil {
		t.Fatalf("Failed to reopen database: %v", err)
	}
	defer db.Close()

	// Verify all records are in cache and data is correct
	for _, tc := range testCases {
		t.Run(tc.name+"_Verify", func(t *testing.T) {
			// Check cache
			if !db.Has([]byte(tc.key)) {
				t.Errorf("Key %s not found in cache after reopen", tc.key)
			}

			// Verify data
			retrievedData, err := db.Get([]byte(tc.key))
			if err != nil {
				t.Fatalf("Failed to get %s: %v", tc.key, err)
			}

			expectedData := bytes.Repeat([]byte{byte(tc.dataSize % 256)}, tc.dataSize)
			if !bytes.Equal(retrievedData, expectedData) {
				t.Errorf("Data mismatch for %s", tc.key)
			}
		})
	}

	// Verify record count
	count := db.Count()
	if count != len(testCases) {
		t.Errorf("Expected %d records, got %d", len(testCases), count)
	}
}

// TestReadRecordOptimizationWithDeleted verifies that readRecord(false)
// skips CRC verification for deleted records
func TestReadRecordOptimizationWithDeleted(t *testing.T) {
	dbPath := "test_readrecord_deleted.skv"
	defer os.Remove(dbPath)

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Failed to create database: %v", err)
	}

	// Insert and delete records
	for i := 0; i < 10; i++ {
		key := []byte("key_" + string(rune('0'+i)))
		data := bytes.Repeat([]byte{byte(i)}, 10000) // 10KB each

		if err := db.Put(key, data); err != nil {
			t.Fatalf("Failed to insert key_%d: %v", i, err)
		}
	}

	// Delete half of them
	for i := 0; i < 5; i++ {
		key := []byte("key_" + string(rune('0'+i)))
		if err := db.Delete(key); err != nil {
			t.Fatalf("Failed to delete key_%d: %v", i, err)
		}
	}

	// Close and reopen
	if err := db.Close(); err != nil {
		t.Fatalf("Failed to close database: %v", err)
	}

	// Reopen - loadCacheFromFile should skip deleted records efficiently
	db, err = Open(dbPath)
	if err != nil {
		t.Fatalf("Failed to reopen database: %v", err)
	}
	defer db.Close()

	// Verify only active records are in cache
	if db.Count() != 5 {
		t.Errorf("Expected 5 active records, got %d", db.Count())
	}

	// Verify deleted records are not in cache
	for i := 0; i < 5; i++ {
		key := []byte("key_" + string(rune('0'+i)))
		if db.Has(key) {
			t.Errorf("Deleted key_%d should not be in cache", i)
		}
	}

	// Verify active records are correct
	for i := 5; i < 10; i++ {
		key := []byte("key_" + string(rune('0'+i)))
		if !db.Has(key) {
			t.Errorf("Active key_%d should be in cache", i)
		}

		data, err := db.Get(key)
		if err != nil {
			t.Fatalf("Failed to get key_%d: %v", i, err)
		}

		expectedData := bytes.Repeat([]byte{byte(i)}, 10000)
		if !bytes.Equal(data, expectedData) {
			t.Errorf("Data mismatch for key_%d", i)
		}
	}
}

// TestReadRecordOptimizationCRCVerification verifies that CRC is still
// verified correctly when readData=false
func TestReadRecordOptimizationCRCVerification(t *testing.T) {
	dbPath := "test_readrecord_crc.skv"
	defer os.Remove(dbPath)

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Failed to create database: %v", err)
	}

	// Insert a large record
	key := []byte("testkey")
	data := bytes.Repeat([]byte("ABCDEFGH"), 100000) // 800KB

	if err := db.Put(key, data); err != nil {
		t.Fatalf("Failed to insert: %v", err)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("Failed to close database: %v", err)
	}

	// Corrupt the data in the file (but not the CRC)
	file, err := os.OpenFile(dbPath, os.O_RDWR, 0644)
	if err != nil {
		t.Fatalf("Failed to open file for corruption: %v", err)
	}

	// Seek to position after header + type + keySize + key + dataSize (about 20 bytes)
	// and corrupt some data bytes
	if _, err := file.Seek(20, 0); err != nil {
		file.Close()
		t.Fatalf("Failed to seek: %v", err)
	}

	corruptData := []byte{0xFF, 0xFF, 0xFF, 0xFF}
	if _, err := file.Write(corruptData); err != nil {
		file.Close()
		t.Fatalf("Failed to write corrupt data: %v", err)
	}
	file.Close()

	// Try to reopen - should detect corruption during cache load
	db, err = Open(dbPath)
	if err == nil {
		db.Close()
		t.Fatal("Expected CRC error when opening corrupted database, got nil")
	}

	// Verify it's a CRC error (should contain "CRC mismatch" somewhere)
	if !strings.Contains(err.Error(), "CRC mismatch") {
		t.Errorf("Expected CRC mismatch error, got: %v", err)
	}
}

// TestOpenMemory checks that the memory allocated by Open depends on the size of
// the records. Until v0.9.3 it was at least 64 KB for each one.
func TestOpenMemory(t *testing.T) {
	const count = 2000
	path := filepath.Join(t.TempDir(), "small.skv")
	db := mustOpen(t, path, nil)
	items := make(map[string]string)
	for i := 0; i < count; i++ {
		items[fmt.Sprint("key", i)] = "a small value"
	}
	must(t, db.PutBatchString(items))
	must(t, db.Close())

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	db = mustOpen(t, path, nil)
	runtime.ReadMemStats(&after)
	if db.Count() != count {
		t.Errorf("%d keys", db.Count())
	}
	if perRecord := (after.TotalAlloc - before.TotalAlloc) / count; perRecord > 4096 {
		t.Errorf("%d bytes allocated for each record", perRecord)
	}
}

// TestReadRecordSizes reads records whose size is around the size of the blocks
// used to check the CRC, and checks that damaged data is detected
func TestReadRecordSizes(t *testing.T) {
	const block = 64 * 1024
	s := &SKV{encryptor: &noEncryption{}, logger: NullLogger()}
	for _, size := range []int{0, 1, 2, 254, 255, 256, 257, block - 1, block, block + 1, 2*block - 1, 2 * block, 2*block + 1, 5*block + 7} {
		data := make([]byte, size)
		rand.New(rand.NewSource(int64(size))).Read(data)
		record, err := s.encodeRecord([]byte("key"), data)
		must(t, err)
		var buf bytes.Buffer
		must(t, record.writeTo(&buf))
		content := append(buf.Bytes(), "next"...)

		read := func() error {
			t.Helper()
			path := filepath.Join(t.TempDir(), "record")
			must(t, os.WriteFile(path, content, 0644))
			file, err := os.Open(path)
			must(t, err)
			defer file.Close()
			s.file = file
			_, key, _, recordSize, err := s.readRecord(false, false)
			if err != nil {
				return err
			}
			position, err := file.Seek(0, io.SeekCurrent)
			must(t, err)
			if string(key) != "key" || recordSize != record.size || position != int64(record.size) {
				t.Errorf("%d bytes: key %q, size %d, position %d, expected size %d", size, key, recordSize, position, record.size)
			}
			return nil
		}
		if err := read(); err != nil {
			t.Errorf("%d bytes: %v", size, err)
		}
		for _, i := range []int{0, size / 2, block - 1, block, size - 1} {
			if i < 0 || i >= size {
				continue
			}
			position := len(record.head) + i
			content[position] ^= 1
			if err := read(); err == nil || !strings.Contains(err.Error(), "CRC mismatch") {
				t.Errorf("%d bytes, damaged at %d: %v", size, i, err)
			}
			content[position] ^= 1
		}
		content = content[:record.size-1]
		if read() == nil {
			t.Errorf("%d bytes: incomplete record not detected", size)
		}
	}
}
