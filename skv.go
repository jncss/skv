package skv

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"
	"unicode/utf8"
)

// File header constants
const (
	HeaderMagic  = "SKV" // Magic bytes to identify SKV files
	HeaderSize   = 6     // Total header size: 3 bytes magic + 3 bytes version
	VersionMajor = 0     // Major version number
	VersionMinor = 9     // Minor version number
	VersionPatch = 5     // Patch version number
)

// Record type based on the size of the data field
const (
	Type1Byte  byte = 0x01 // Data size in 1 byte (max 255 bytes)
	Type2Bytes byte = 0x02 // Data size in 2 bytes (max 64KB)
	Type4Bytes byte = 0x04 // Data size in 4 bytes (max 4GB)
	Type8Bytes byte = 0x08 // Data size in 8 bytes

	// Deleted flag (bit 7)
	DeletedFlag byte = 0x80 // When this bit is set, the record is deleted

	// Compression flags (bits 5-6)
	// Bit pattern: 0x00 = none, 0x20 = snappy, 0x40 = lz4
	CompressedFlag   byte = 0x60 // Mask for compression bits (bits 5-6)
	CompressedNone   byte = 0x00 // No compression
	CompressedSnappy byte = 0x20 // Snappy compression (bit 5)
	CompressedLZ4    byte = 0x40 // LZ4 compression (bit 6)

	// Padding byte for filling small gaps
	PaddingByte byte = 0x80 // Used to fill gaps too small for a deleted record

	// Minimum record size (type + key_size + key(1) + data_size)
	MinRecordSize = 4 // Minimum size for a valid record
)

// isDeleted checks if a type has the deleted bit set
func isDeleted(recordType byte) bool {
	return (recordType & DeletedFlag) != 0
}

// getBaseType returns the base type without the deleted bit and compression bits
func getBaseType(recordType byte) byte {
	return recordType & ^(DeletedFlag | CompressedFlag)
}

// getCompressionType extracts the compression type from the record type byte
func getCompressionType(recordType byte) CompressionType {
	compressionBits := recordType & CompressedFlag
	switch compressionBits {
	case CompressedSnappy:
		return CompressionSnappy
	case CompressedLZ4:
		return CompressionLZ4
	default:
		return CompressionNone
	}
}

// setCompressionType sets the compression bits in the record type byte
func setCompressionType(recordType byte, compressionType CompressionType) byte {
	// Clear compression bits first
	recordType = recordType & ^CompressedFlag
	// Set new compression bits
	switch compressionType {
	case CompressionSnappy:
		return recordType | CompressedSnappy
	case CompressionLZ4:
		return recordType | CompressedLZ4
	default:
		return recordType
	}
}

// getRecordType determines the record type based on data size
func getRecordType(dataSize uint64) byte {
	switch {
	case dataSize <= 0xFF: // 255 bytes
		return Type1Byte
	case dataSize <= 0xFFFF: // 64KB
		return Type2Bytes
	case dataSize <= 0xFFFFFFFF: // 4GB
		return Type4Bytes
	default:
		return Type8Bytes
	}
}

// calculateRecordSize calculates the total size of a record
// Returns: total size including type, key_size, key, data_size, and data
func calculateRecordSize(keySize byte, dataSize uint64, recordType byte) uint64 {
	baseType := getBaseType(recordType)
	compressionType := getCompressionType(recordType)
	var dataSizeFieldSize uint64
	var crcSize uint64

	switch baseType {
	case Type1Byte:
		dataSizeFieldSize = 1
		crcSize = 2 // CRC-16
	case Type2Bytes:
		dataSizeFieldSize = 2
		crcSize = 4 // CRC-32
	case Type4Bytes:
		dataSizeFieldSize = 4
		crcSize = 4 // CRC-32
	case Type8Bytes:
		dataSizeFieldSize = 8
		crcSize = 4 // CRC-32
	default:
		dataSizeFieldSize = 1
		crcSize = 2 // CRC-16
	}

	// type (1) + key_size (1) + key + [original_size if compressed] + data_size_field + data + crc
	totalSize := 1 + 1 + uint64(keySize)
	if compressionType != CompressionNone {
		totalSize += dataSizeFieldSize // Add original_size field
	}
	totalSize += dataSizeFieldSize + dataSize + crcSize

	return totalSize
}

// crc16Hash implements hash.Hash for CRC-16-CCITT
type crc16Hash struct {
	crc uint16
}

// newCRC16Hash creates a new CRC-16 hash
func newCRC16Hash() *crc16Hash {
	return &crc16Hash{crc: 0xFFFF}
}

func (h *crc16Hash) Write(p []byte) (n int, err error) {
	for _, b := range p {
		h.crc ^= uint16(b) << 8
		for i := 0; i < 8; i++ {
			if h.crc&0x8000 != 0 {
				h.crc = (h.crc << 1) ^ 0x1021
			} else {
				h.crc = h.crc << 1
			}
		}
	}
	return len(p), nil
}

func (h *crc16Hash) Sum(b []byte) []byte {
	s := h.Sum16()
	return append(b, byte(s>>8), byte(s))
}

func (h *crc16Hash) Sum16() uint16 {
	return h.crc
}

func (h *crc16Hash) Reset() {
	h.crc = 0xFFFF
}

func (h *crc16Hash) Size() int {
	return 2
}

func (h *crc16Hash) BlockSize() int {
	return 1
}

// calculateCRC16 calculates CRC-16 for the given data
func calculateCRC16(data []byte) uint16 {
	h := newCRC16Hash()
	h.Write(data)
	return h.Sum16()
}

// calculateCRC32 calculates CRC-32 for the given data using IEEE polynomial
func calculateCRC32(data []byte) uint32 {
	return crc32.ChecksumIEEE(data)
}

// Size of the blocks read by skipPadding. There is usually no padding between
// records, so the first block is small; the next ones grow up to the maximum.
const (
	minPaddingBlock    = 512
	maxPaddingBlock    = 256 * 1024
	paddingBlockGrowth = 8
)

// skipPaddingBytes skips any padding bytes (0x80) at the current file position
// Returns the number of padding bytes skipped, and io.EOF at the end of the file
// Must be called with s.mu locked
func (s *SKV) skipPaddingBytes() (int64, error) {
	return skipPadding(s.file, s.paddingBuf[:])
}

// skipPadding implements skipPaddingBytes. buf is used to read the first block
func skipPadding(file io.ReadSeeker, buf []byte) (int64, error) {
	var total int64
	for {
		n, err := file.Read(buf)
		padding := countPadding(buf[:n])
		total += int64(padding)
		if padding < n {
			// Go back to the first byte that is not padding
			if _, err := file.Seek(int64(padding-n), io.SeekCurrent); err != nil {
				return total, fmt.Errorf("error seeking back: %w", err)
			}
			return total, nil
		}
		if err != nil || n == 0 {
			return total, err
		}
		if n == len(buf) && n < maxPaddingBlock {
			buf = make([]byte, min(n*paddingBlockGrowth, maxPaddingBlock))
		}
	}
}

// countPadding returns the number of padding bytes at the beginning of buf
func countPadding(buf []byte) int {
	const paddingWord = uint64(PaddingByte) * 0x0101010101010101
	i := 0
	for len(buf)-i >= 8 && binary.LittleEndian.Uint64(buf[i:]) == paddingWord {
		i += 8
	}
	for i < len(buf) && buf[i] == PaddingByte {
		i++
	}
	return i
}

// findBestFreeSpace finds the best free space for a record of the given size
// Returns the index in freeSpace slice, or -1 if no suitable space found
// Strategy: find smallest space that fits (best fit)
func (s *SKV) findBestFreeSpace(neededSize uint64) int {
	bestIdx := -1
	var bestSize uint64 = ^uint64(0) // Max uint64

	for i, free := range s.freeSpace {
		if free.size >= neededSize && free.size < bestSize {
			bestIdx = i
			bestSize = free.size
		}
	}

	return bestIdx
}

// findAdjacentFreeSpaces finds free spaces that are adjacent to the given position and size
// Returns the indices of previous and next adjacent free spaces (-1 if not found)
func (s *SKV) findAdjacentFreeSpaces(position int64, size uint64) (prevIdx, nextIdx int) {
	prevIdx = -1
	nextIdx = -1
	endPosition := position + int64(size)

	for i, free := range s.freeSpace {
		freeEnd := free.position + int64(free.size)

		// Check if this free space ends exactly where our position starts
		if freeEnd == position {
			prevIdx = i
		}

		// Check if this free space starts exactly where our record ends
		if free.position == endPosition {
			nextIdx = i
		}
	}

	return prevIdx, nextIdx
}

// coalesceFreeSpaces merges adjacent free spaces into a single free space
// and adds the result to the freeSpace list
// If the resulting free space extends to the end of the file, truncate the file instead
func (s *SKV) coalesceFreeSpaces(position int64, size uint64) {
	prevIdx, nextIdx := s.findAdjacentFreeSpaces(position, size)

	// Calculate the merged free space
	mergedPosition := position
	mergedSize := size

	// Track indices to remove (we need to remove from highest to lowest to avoid index shifting)
	indicesToRemove := []int{}

	// Merge with previous free space if found
	if prevIdx >= 0 {
		prev := s.freeSpace[prevIdx]
		mergedPosition = prev.position
		mergedSize += prev.size
		indicesToRemove = append(indicesToRemove, prevIdx)
	}

	// Merge with next free space if found
	if nextIdx >= 0 {
		next := s.freeSpace[nextIdx]
		mergedSize += next.size
		indicesToRemove = append(indicesToRemove, nextIdx)
	}

	// Remove old free spaces (remove from highest index first to avoid shifting issues)
	sort.Sort(sort.Reverse(sort.IntSlice(indicesToRemove)))
	for _, idx := range indicesToRemove {
		s.freeSpace = append(s.freeSpace[:idx], s.freeSpace[idx+1:]...)
	}

	s.addFreeSpace(FreeSpace{position: mergedPosition, size: mergedSize})
}

// addFreeSpace adds a free space that is not adjacent to any other to the list,
// or truncates the file if it extends to the end
func (s *SKV) addFreeSpace(space FreeSpace) {
	fileInfo, err := s.file.Stat()
	if err == nil {
		fileSize := fileInfo.Size()
		end := space.position + int64(space.size)

		if end >= fileSize {
			// Free space is at the end of the file - truncate instead of keeping as free space
			if err := s.file.Truncate(space.position); err == nil {
				if err := s.file.Sync(); err == nil {
					s.logger.Debug("Truncated file after delete",
						Field{Key: "new_size", Value: space.position},
						Field{Key: "freed_bytes", Value: space.size})
					return // Don't add to freeSpace list
				}
			}
			// If truncate fails, fall through and add to freeSpace list
		}
	}

	s.freeSpace = append(s.freeSpace, space)
}

// FreeSpace represents a deleted record that can be reused
type FreeSpace struct {
	position int64  // File position of the free space
	size     uint64 // Total size of the free space (including padding)
}

// SKV represents a key/value database
type SKV struct {
	file            *os.File
	filePath        string
	cache           map[string]int64   // Cache: key -> file position
	stale           map[string][]int64 // Superseded records that are still active in the file
	encryption      []byte             // Content of the encryption record, nil if the file has none
	encryptionType  EncryptionType
	password        string            // Needed to restore backups of other databases
	readOnly        bool              // The file cannot be modified (AuditFile)
	stepHook        func(string)      // Used by the tests to simulate crashes
	failed          error             // Set when the file can only be fixed by reopening it
	freeSpace       []FreeSpace       // List of free spaces (deleted records)
	indexes         map[string]*Index // Secondary indexes
	wal             *WAL              // Write-ahead log for durability
	compressionType CompressionType   // Compression algorithm to use for new records
	encryptor       encryptor         // Encryptor for encrypting keys and values
	logger          Logger            // Logger for structured logging
	txCounter       uint64            // Transaction counter for generating unique transaction IDs
	mu              sync.RWMutex      // Mutex for thread-safe operations

	paddingBuf [minPaddingBlock]byte // Used by skipPaddingBytes
}

// Options configures the behavior of an SKV database
type Options struct {
	// Compression specifies the compression algorithm to use for new records
	// Default: CompressionNone (no compression)
	// Available: CompressionSnappy, CompressionLZ4
	Compression CompressionType

	// Encryption specifies the encryption algorithm to use for keys and values
	// Default: EncryptionNone (no encryption)
	// Available: EncryptionAES, EncryptionSimpleCipher
	Encryption EncryptionType

	// EncryptionPassword is the password used for encryption/decryption
	// Required if Encryption is not EncryptionNone
	EncryptionPassword string

	// Logger specifies the logger to use for structured logging
	// Default: NullLogger() (no logging, zero overhead)
	// Available: NewJSONLogger(), NewTextLogger()
	Logger Logger
}

// DefaultOptions returns the default options for opening an SKV database
func DefaultOptions() *Options {
	return &Options{
		Compression:        CompressionNone,
		Encryption:         EncryptionNone,
		EncryptionPassword: "",
		Logger:             NullLogger(),
	}
}

// Open opens or creates a .skv file and returns an SKV object
func Open(name string) (*SKV, error) {
	return OpenWithOptions(name, DefaultOptions())
}

// withExtension adds the .skv extension if the name doesn't have it
func withExtension(name string) string {
	if filepath.Ext(name) != ".skv" {
		name += ".skv"
	}
	return name
}

// OpenWithOptions opens or creates a .skv file with custom options
func OpenWithOptions(name string, opts *Options) (*SKV, error) {
	if opts == nil {
		opts = DefaultOptions()
	}
	// Fill in missing fields with defaults, without modifying the caller's options
	copied := *opts
	opts = &copied
	if opts.Logger == nil {
		opts.Logger = NullLogger()
	}
	name = withExtension(name)

	// The directory must exist: OpenWAL would create it
	if _, err := os.Stat(filepath.Dir(name)); err != nil {
		return nil, fmt.Errorf("error opening file %s: %w", name, err)
	}

	// Open WAL file (same name with .wal extension), which locks the database.
	// The data file must not be opened before: it could be replaced by Compact in
	// another process, and in Windows having it open would make Compact fail
	walPath := name + ".wal"
	wal, err := OpenWAL(walPath, opts.Logger)
	if err != nil {
		return nil, fmt.Errorf("error opening WAL: %w", err)
	}

	// Open or create the file with read/write permissions
	file, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE, 0644)
	if err != nil {
		wal.Close()
		return nil, fmt.Errorf("error opening file %s: %w", name, err)
	}

	skv := &SKV{
		file:            file,
		filePath:        name,
		cache:           make(map[string]int64),
		freeSpace:       make([]FreeSpace, 0),
		indexes:         make(map[string]*Index),
		wal:             wal,
		compressionType: opts.Compression,
		logger:          opts.Logger,
	}

	// Check if file is new or existing
	info, err := file.Stat()
	if err != nil {
		file.Close()
		wal.Close()
		return nil, fmt.Errorf("error getting file info: %w", err)
	}

	if info.Size() == 0 {
		// New file - write header
		if err := skv.writeHeader(); err != nil {
			file.Close()
			wal.Close()
			return nil, fmt.Errorf("error writing header: %w", err)
		}
		if err := skv.setupEncryption(opts); err != nil {
			file.Close()
			wal.Close()
			return nil, fmt.Errorf("error setting up encryption: %w", err)
		}
		// A leftover WAL belongs to a file that no longer exists
		if err := wal.Truncate(); err != nil {
			file.Close()
			wal.Close()
			return nil, err
		}
	} else {
		// Existing file - verify header
		if err := skv.verifyHeader(); err != nil {
			file.Close()
			wal.Close()
			return nil, fmt.Errorf("error verifying header: %w", err)
		}

		if err := skv.setupEncryption(opts); err != nil {
			file.Close()
			wal.Close()
			return nil, fmt.Errorf("error setting up encryption: %w", err)
		}

		// Build cache by scanning the file, recovering interrupted operations
		if err := skv.load(); err != nil {
			file.Close()
			wal.file.Close() // Keep the WAL: it may be needed to recover
			return nil, err
		}
	}

	return skv, nil
}

// writeHeader writes the SKV file header (magic bytes + version) and the
// encryption records, if any
func (s *SKV) writeHeader() error {
	header := fileHeader(s.encryption)

	// Write header at the beginning of the file
	if _, err := s.file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("error seeking to start: %w", err)
	}
	if _, err := s.file.Write(header); err != nil {
		return fmt.Errorf("error writing header: %w", err)
	}
	if err := s.file.Sync(); err != nil {
		return fmt.Errorf("error syncing header: %w", err)
	}
	return nil
}

// verifyHeader verifies the SKV file header
func (s *SKV) verifyHeader() error {
	header := make([]byte, HeaderSize)

	// Read header from the beginning of the file
	if _, err := s.file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("error seeking to start: %w", err)
	}

	if _, err := io.ReadFull(s.file, header); err != nil {
		return fmt.Errorf("error reading header: %w", err)
	}

	// Verify magic bytes
	if string(header[0:3]) != HeaderMagic {
		return fmt.Errorf("invalid SKV file: expected magic bytes %q, got %q", HeaderMagic, string(header[0:3]))
	}

	// Do not touch files that may have features unknown to this version
	if major, minor := int(header[3]), int(header[4]); major > VersionMajor || (major == VersionMajor && minor > VersionMinor) {
		return fmt.Errorf("file was created by SKV v%d.%d.%d, which is newer than this version", major, minor, header[5])
	}

	// Header is valid - file position is now after header, ready to read records
	return nil
}

// Close closes the database file and removes the WAL file if it's empty
func (s *SKV) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	var closeErr error

	// Close WAL (removes file if empty)
	if s.wal != nil {
		if err := s.wal.Close(); err != nil {
			closeErr = fmt.Errorf("error closing WAL: %w", err)
		}
	}

	// Close main file
	if s.file != nil {
		if err := s.file.Close(); err != nil {
			if closeErr != nil {
				return fmt.Errorf("%w; also error closing file: %v", closeErr, err)
			}
			return err
		}
	}

	return closeErr
}

// CloseWithCompact compacts the database before closing to remove deleted records
// This is useful to optimize the file size when closing the database
func (s *SKV) CloseWithCompact() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.file == nil {
		return nil
	}

	// Compact the database to remove deleted records
	// Note: compactInternal is called without lock since we already have it
	if err := s.compactInternal(); err != nil {
		// Even if compact fails, try to close files
		if s.wal != nil {
			s.wal.Close()
		}
		if s.file != nil {
			s.file.Close()
		}
		return fmt.Errorf("error compacting before close: %w", err)
	}

	// Close WAL (removes file if empty)
	var closeErr error
	if s.wal != nil {
		if err := s.wal.Close(); err != nil {
			closeErr = fmt.Errorf("error closing WAL: %w", err)
		}
	}

	// Close main file
	if err := s.file.Close(); err != nil {
		if closeErr != nil {
			return fmt.Errorf("%w; also error closing file: %v", closeErr, err)
		}
		return err
	}

	return closeErr
}

// readRecord reads a complete record from the current file position
// If readData is false, the data portion is skipped for efficiency
// If skipEncryption is true, returns encrypted data as-is without decryption (for backup)
// Returns: recordType, key, data, recordSize, error
func (s *SKV) readRecord(readData bool, skipEncryption bool) (recordType byte, key []byte, data []byte, recordSize uint64, err error) {
	// Buffer to accumulate record bytes for CRC verification
	var recordBuf []byte

	// Read type
	typeBuf := make([]byte, 1)
	if _, err := io.ReadFull(s.file, typeBuf); err != nil {
		if err == io.EOF {
			return 0, nil, nil, 0, io.EOF // Return EOF directly
		}
		return 0, nil, nil, 0, fmt.Errorf("error reading type: %w", err)
	}
	recordType = typeBuf[0]
	recordBuf = append(recordBuf, typeBuf...)

	// Read key size
	keySizeBuf := make([]byte, 1)
	if _, err := io.ReadFull(s.file, keySizeBuf); err != nil {
		return 0, nil, nil, 0, fmt.Errorf("error reading key size: %w", err)
	}
	keySize := keySizeBuf[0]
	recordBuf = append(recordBuf, keySizeBuf...)

	// Read encrypted key
	encryptedKey := make([]byte, keySize)
	if _, err := io.ReadFull(s.file, encryptedKey); err != nil {
		return 0, nil, nil, 0, fmt.Errorf("error reading key: %w", err)
	}
	recordBuf = append(recordBuf, encryptedKey...)

	// Decrypt key (unless skipEncryption is true). The encryption record has no key
	if skipEncryption || keySize == 0 {
		key = encryptedKey
	} else {
		key, err = s.encryptor.decryptKey(encryptedKey)
		if err != nil {
			return 0, nil, nil, 0, fmt.Errorf("error decrypting key: %w", err)
		}
	}

	// Get compression type from record type
	baseType := getBaseType(recordType)
	compressionType := getCompressionType(recordType)

	// Read original size if compressed
	var originalSize uint64
	var originalSizeBuf []byte
	if compressionType != CompressionNone {
		switch baseType {
		case Type1Byte:
			originalSizeBuf = make([]byte, 1)
			if _, err := io.ReadFull(s.file, originalSizeBuf); err != nil {
				return 0, nil, nil, 0, fmt.Errorf("error reading original size: %w", err)
			}
			originalSize = uint64(originalSizeBuf[0])
		case Type2Bytes:
			originalSizeBuf = make([]byte, 2)
			if _, err := io.ReadFull(s.file, originalSizeBuf); err != nil {
				return 0, nil, nil, 0, fmt.Errorf("error reading original size: %w", err)
			}
			originalSize = uint64(binary.LittleEndian.Uint16(originalSizeBuf))
		case Type4Bytes:
			originalSizeBuf = make([]byte, 4)
			if _, err := io.ReadFull(s.file, originalSizeBuf); err != nil {
				return 0, nil, nil, 0, fmt.Errorf("error reading original size: %w", err)
			}
			originalSize = uint64(binary.LittleEndian.Uint32(originalSizeBuf))
		case Type8Bytes:
			originalSizeBuf = make([]byte, 8)
			if _, err := io.ReadFull(s.file, originalSizeBuf); err != nil {
				return 0, nil, nil, 0, fmt.Errorf("error reading original size: %w", err)
			}
			originalSize = binary.LittleEndian.Uint64(originalSizeBuf)
		default:
			return 0, nil, nil, 0, fmt.Errorf("unknown record type: 0x%02X", recordType)
		}
		recordBuf = append(recordBuf, originalSizeBuf...)
	}

	// Read data size
	var dataSize uint64
	var dataSizeBuf []byte

	switch baseType {
	case Type1Byte:
		dataSizeBuf = make([]byte, 1)
		if _, err := io.ReadFull(s.file, dataSizeBuf); err != nil {
			return 0, nil, nil, 0, fmt.Errorf("error reading data size: %w", err)
		}
		dataSize = uint64(dataSizeBuf[0])
	case Type2Bytes:
		dataSizeBuf = make([]byte, 2)
		if _, err := io.ReadFull(s.file, dataSizeBuf); err != nil {
			return 0, nil, nil, 0, fmt.Errorf("error reading data size: %w", err)
		}
		dataSize = uint64(binary.LittleEndian.Uint16(dataSizeBuf))
	case Type4Bytes:
		dataSizeBuf = make([]byte, 4)
		if _, err := io.ReadFull(s.file, dataSizeBuf); err != nil {
			return 0, nil, nil, 0, fmt.Errorf("error reading data size: %w", err)
		}
		dataSize = uint64(binary.LittleEndian.Uint32(dataSizeBuf))
	case Type8Bytes:
		dataSizeBuf = make([]byte, 8)
		if _, err := io.ReadFull(s.file, dataSizeBuf); err != nil {
			return 0, nil, nil, 0, fmt.Errorf("error reading data size: %w", err)
		}
		dataSize = binary.LittleEndian.Uint64(dataSizeBuf)
	default:
		return 0, nil, nil, 0, fmt.Errorf("unknown record type: 0x%02X", recordType)
	}
	recordBuf = append(recordBuf, dataSizeBuf...)

	// Calculate total record size
	recordSize = calculateRecordSize(keySize, dataSize, recordType)

	// Optimization: If we don't need the data and only need to verify CRC,
	// we can use incremental CRC to avoid loading all data into memory
	if !readData && dataSize > 0 {
		// Skip verification for deleted records
		if !isDeleted(recordType) {
			// Use incremental CRC verification without loading data into memory
			var hasher hash.Hash
			if baseType == Type1Byte {
				hasher = newCRC16Hash()
			} else {
				hasher = crc32.NewIEEE()
			}

			// Write header to hasher (type, keySize, key, dataSize)
			hasher.Write(recordBuf)

			// Stream data through hasher in chunks without keeping in memory
			const chunkSize = 64 * 1024
			remaining := dataSize
			chunk := make([]byte, min(dataSize, chunkSize))

			for remaining > 0 {
				toRead := remaining
				if toRead > chunkSize {
					toRead = chunkSize
				}

				n, err := io.ReadFull(s.file, chunk[:toRead])
				if err != nil {
					return 0, nil, nil, 0, fmt.Errorf("error reading data chunk: %w", err)
				}
				hasher.Write(chunk[:n])
				remaining -= uint64(n)
			}

			// Read and verify CRC
			if baseType == Type1Byte {
				crcBuf := make([]byte, 2)
				if _, err := io.ReadFull(s.file, crcBuf); err != nil {
					return 0, nil, nil, 0, fmt.Errorf("error reading CRC: %w", err)
				}
				storedCRC := binary.LittleEndian.Uint16(crcBuf)
				h := hasher.(*crc16Hash)
				calculatedCRC := h.Sum16()
				if storedCRC != calculatedCRC {
					return 0, nil, nil, 0, fmt.Errorf("CRC mismatch: expected 0x%04X, got 0x%04X (record may be corrupted)", storedCRC, calculatedCRC)
				}
			} else {
				crcBuf := make([]byte, 4)
				if _, err := io.ReadFull(s.file, crcBuf); err != nil {
					return 0, nil, nil, 0, fmt.Errorf("error reading CRC: %w", err)
				}
				storedCRC := binary.LittleEndian.Uint32(crcBuf)
				h := hasher.(hash.Hash32)
				calculatedCRC := h.Sum32()
				if storedCRC != calculatedCRC {
					return 0, nil, nil, 0, fmt.Errorf("CRC mismatch: expected 0x%08X, got 0x%08X (record may be corrupted)", storedCRC, calculatedCRC)
				}
			}
		} else {
			// Deleted record - skip data and CRC without verification
			skipBytes := dataSize
			if baseType == Type1Byte {
				skipBytes += 2 // CRC-16
			} else {
				skipBytes += 4 // CRC-32
			}
			if _, err := s.file.Seek(int64(skipBytes), io.SeekCurrent); err != nil {
				return 0, nil, nil, 0, fmt.Errorf("error skipping data and CRC: %w", err)
			}
		}

		// Data not requested and not read
		data = nil

	} else {
		// readData=true or dataSize=0: read data normally
		tempData := make([]byte, dataSize)
		if dataSize > 0 {
			if _, err := io.ReadFull(s.file, tempData); err != nil {
				return 0, nil, nil, 0, fmt.Errorf("error reading data: %w", err)
			}
		}
		recordBuf = append(recordBuf, tempData...)

		// Only return data if requested
		if readData {
			// Decompress if necessary
			if compressionType != CompressionNone && dataSize > 0 {
				decompressed, err := decompress(tempData, compressionType, int(originalSize))
				if err != nil {
					return 0, nil, nil, 0, fmt.Errorf("error decompressing data: %w", err)
				}
				data = decompressed
			} else {
				data = tempData
			}

			// Decrypt data after decompression (unless skipEncryption is true)
			if skipEncryption || keySize == 0 {
				// Keep data as-is (encrypted) for backup
			} else {
				decryptedData, err := s.encryptor.decryptValue(key, data)
				if err != nil {
					return 0, nil, nil, 0, fmt.Errorf("error decrypting data: %w", err)
				}
				data = decryptedData
			}
		}

		// Read and verify CRC (skip verification for deleted records since type byte was modified)
		if baseType == Type1Byte {
			// CRC-16
			crcBuf := make([]byte, 2)
			if _, err := io.ReadFull(s.file, crcBuf); err != nil {
				return 0, nil, nil, 0, fmt.Errorf("error reading CRC: %w", err)
			}
			// Only verify CRC for active records
			if !isDeleted(recordType) {
				storedCRC := binary.LittleEndian.Uint16(crcBuf)
				calculatedCRC := calculateCRC16(recordBuf)
				if storedCRC != calculatedCRC {
					return 0, nil, nil, 0, fmt.Errorf("CRC mismatch: expected 0x%04X, got 0x%04X (record may be corrupted)", storedCRC, calculatedCRC)
				}
			}
		} else {
			// CRC-32
			crcBuf := make([]byte, 4)
			if _, err := io.ReadFull(s.file, crcBuf); err != nil {
				return 0, nil, nil, 0, fmt.Errorf("error reading CRC: %w", err)
			}
			// Only verify CRC for active records
			if !isDeleted(recordType) {
				storedCRC := binary.LittleEndian.Uint32(crcBuf)
				calculatedCRC := calculateCRC32(recordBuf)
				if storedCRC != calculatedCRC {
					return 0, nil, nil, 0, fmt.Errorf("CRC mismatch: expected 0x%08X, got 0x%08X (record may be corrupted)", storedCRC, calculatedCRC)
				}
			}
		}
	}

	return recordType, key, data, recordSize, nil
}

// PutCtx stores a new key with its value with context support
// Returns ErrKeyExists if the key already exists
// Returns ctx.Err() if context is cancelled
func (s *SKV) PutCtx(ctx context.Context, key []byte, data []byte) error {
	startTime := time.Now()

	// Check context before acquiring lock
	if err := ctx.Err(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Check context after acquiring lock
	if err := ctx.Err(); err != nil {
		return err
	}

	if len(key) == 0 {
		return fmt.Errorf("key cannot be empty")
	}
	if len(key) > 255 {
		return fmt.Errorf("key too long (max 255 bytes)")
	}

	// Check if the key already exists in cache
	if _, exists := s.cache[string(key)]; exists {
		return ErrKeyExists
	}

	op, err := s.newPutOp(key, data)
	if err == nil {
		err = s.commit([]putOp{op}, nil)
	}
	if err != nil {
		s.logger.Error("Put failed",
			Field{Key: "key", Value: string(key)},
			Field{Key: "data_size", Value: len(data)},
			Field{Key: "error", Value: err.Error()},
			Field{Key: "duration_ms", Value: time.Since(startTime).Milliseconds()},
		)
		return err
	}

	s.logger.Debug("Put successful",
		Field{Key: "key", Value: string(key)},
		Field{Key: "data_size", Value: len(data)},
		Field{Key: "compression", Value: s.compressionType.String()},
		Field{Key: "position", Value: s.cache[string(key)]},
		Field{Key: "duration_ms", Value: time.Since(startTime).Milliseconds()},
	)

	return nil
}

// Put stores a new key with its value
// Returns ErrKeyExists if the key already exists
func (s *SKV) Put(key []byte, data []byte) error {
	return s.PutCtx(context.Background(), key, data)
}

// UpdateCtx modifies the value of an existing key with context support
// Returns ErrKeyNotFound if the key doesn't exist
// Returns ctx.Err() if context is cancelled
func (s *SKV) UpdateCtx(ctx context.Context, key []byte, data []byte) error {
	startTime := time.Now()

	// Check context before acquiring lock
	if err := ctx.Err(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Check context after acquiring lock
	if err := ctx.Err(); err != nil {
		return err
	}

	if len(key) == 0 {
		return fmt.Errorf("key cannot be empty")
	}

	// Check if the key exists in cache
	if _, exists := s.cache[string(key)]; !exists {
		return ErrKeyNotFound
	}

	op, err := s.newPutOp(key, data)
	if err == nil {
		err = s.commit([]putOp{op}, nil)
	}
	if err != nil {
		s.logger.Error("Update failed",
			Field{Key: "key", Value: string(key)},
			Field{Key: "data_size", Value: len(data)},
			Field{Key: "error", Value: err.Error()},
			Field{Key: "duration_ms", Value: time.Since(startTime).Milliseconds()},
		)
		return err
	}

	s.logger.Debug("Update successful",
		Field{Key: "key", Value: string(key)},
		Field{Key: "data_size", Value: len(data)},
		Field{Key: "position", Value: s.cache[string(key)]},
		Field{Key: "duration_ms", Value: time.Since(startTime).Milliseconds()},
	)

	return nil
}

// Update modifies the value of an existing key
// Returns ErrKeyNotFound if the key doesn't exist
func (s *SKV) Update(key []byte, data []byte) error {
	return s.UpdateCtx(context.Background(), key, data)
}

// rebuildCache scans the entire file and builds the cache
//
// Deleted records are only free space: they say nothing about other records of
// the same key, which can be before or after them because space is reused.
func (s *SKV) rebuildCache() error {
	s.cache = make(map[string]int64)
	s.stale = make(map[string][]int64)
	s.freeSpace = make([]FreeSpace, 0)

	err := s.scan(func(position int64, recordType byte, key []byte, extent uint64) error {
		if isDeleted(recordType) {
			// Records come in order: only the last free space can be adjacent
			if last := len(s.freeSpace) - 1; last >= 0 && s.freeSpace[last].position+int64(s.freeSpace[last].size) == position {
				s.freeSpace[last].size += extent
			} else {
				s.freeSpace = append(s.freeSpace, FreeSpace{position, extent})
			}
			return nil
		}
		// Files written by v0.8.0 and earlier can have several active records for
		// a key. The last one is used and the others are erased with it.
		keyStr := string(key)
		if previous, exists := s.cache[keyStr]; exists {
			s.stale[keyStr] = append(s.stale[keyStr], previous)
		}
		s.cache[keyStr] = position
		return nil
	})
	if err != nil {
		return err
	}
	if len(s.stale) > 0 {
		s.logger.Warn("Some keys have more than one active record; see AuditFile",
			Field{Key: "keys", Value: len(s.stale)})
	}
	// The last free space can be at the end of the file
	if last := len(s.freeSpace) - 1; last >= 0 {
		space := s.freeSpace[last]
		s.freeSpace = s.freeSpace[:last]
		s.addFreeSpace(space)
	}
	return nil
}

// ErrKeyNotFound is returned when the key is not found
var ErrKeyNotFound = errors.New("key not found")

// ErrLocked is returned when the database is already open, by this or another process
var ErrLocked = errors.New("database is already open")

// ErrKeyExists is returned when trying to insert a key that already exists
var ErrKeyExists = errors.New("key already exists")

// GetCtx retrieves the value associated with a key with context support
// Returns ErrKeyNotFound if the key doesn't exist or is deleted
// Returns ctx.Err() if context is cancelled
func (s *SKV) GetCtx(ctx context.Context, key []byte) ([]byte, error) {
	startTime := time.Now()

	// Check context before acquiring lock
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Check context after acquiring lock
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if len(key) == 0 {
		return nil, fmt.Errorf("key cannot be empty")
	}

	// Check cache for position
	position, found := s.cache[string(key)]
	if !found {
		s.logger.Debug("Get failed: key not found",
			Field{Key: "key", Value: string(key)},
			Field{Key: "duration_ms", Value: time.Since(startTime).Milliseconds()},
		)
		return nil, ErrKeyNotFound
	}

	// Read from file at cached position
	if _, err := s.file.Seek(position, io.SeekStart); err != nil {
		s.logger.Error("Get failed: seek error",
			Field{Key: "key", Value: string(key)},
			Field{Key: "error", Value: err.Error()},
			Field{Key: "duration_ms", Value: time.Since(startTime).Milliseconds()},
		)
		return nil, fmt.Errorf("error seeking to position: %w", err)
	}

	// Read the record
	_, _, data, _, err := s.readRecord(true, false)
	if err != nil {
		s.logger.Error("Get failed: read error",
			Field{Key: "key", Value: string(key)},
			Field{Key: "error", Value: err.Error()},
			Field{Key: "duration_ms", Value: time.Since(startTime).Milliseconds()},
		)
		return nil, err
	}

	s.logger.Debug("Get successful",
		Field{Key: "key", Value: string(key)},
		Field{Key: "data_size", Value: len(data)},
		Field{Key: "cache_hit", Value: true},
		Field{Key: "duration_ms", Value: time.Since(startTime).Milliseconds()},
	)

	return data, nil
}

// Get retrieves the value associated with a key
// Returns ErrKeyNotFound if the key doesn't exist or is deleted
func (s *SKV) Get(key []byte) ([]byte, error) {
	return s.GetCtx(context.Background(), key)
}

// DeleteCtx deletes a key by setting the deleted bit in its record with context support
// Returns ctx.Err() if context is cancelled
func (s *SKV) DeleteCtx(ctx context.Context, key []byte) error {
	startTime := time.Now()

	// Check context before acquiring lock
	if err := ctx.Err(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Check context after acquiring lock
	if err := ctx.Err(); err != nil {
		return err
	}

	if len(key) == 0 {
		return fmt.Errorf("key cannot be empty")
	}

	err := ErrKeyNotFound
	if _, exists := s.cache[string(key)]; exists {
		err = s.commit(nil, []string{string(key)})
	}
	if err != nil {
		s.logger.Error("Delete failed",
			Field{Key: "key", Value: string(key)},
			Field{Key: "error", Value: err.Error()},
			Field{Key: "duration_ms", Value: time.Since(startTime).Milliseconds()},
		)
		return err
	}

	s.logger.Debug("Delete successful",
		Field{Key: "key", Value: string(key)},
		Field{Key: "duration_ms", Value: time.Since(startTime).Milliseconds()},
	)

	return nil
}

// Delete deletes a key by setting the deleted bit in its record
func (s *SKV) Delete(key []byte) error {
	return s.DeleteCtx(context.Background(), key)
}

// Stats contains statistics about the database
type Stats struct {
	TotalRecords    int     // Total number of records
	ActiveRecords   int     // Number of active records (not deleted)
	DeletedRecords  int     // Number of deleted records
	FileSize        int64   // Total file size in bytes
	HeaderSize      int64   // Size of file header in bytes
	DataSize        int64   // Size of all data (active + deleted records) in bytes
	WastedSpace     int64   // Space occupied by deleted records in bytes
	PaddingBytes    int64   // Space occupied by padding bytes
	WastedPercent   float64 // Percentage of wasted space (deleted + padding)
	Efficiency      float64 // Percentage of space used by active records
	AverageKeySize  float64 // Average key size in bytes
	AverageDataSize float64 // Average data value size in bytes
}

// Verify checks the file integrity and returns statistics
func (s *SKV) Verify() (*Stats, error) {
	startTime := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()

	stats := &Stats{
		HeaderSize: HeaderSize,
	}

	// Get file size
	fileInfo, err := s.file.Stat()
	if err != nil {
		return nil, fmt.Errorf("error getting file info: %w", err)
	}
	stats.FileSize = fileInfo.Size()

	// Skip the header (all SKV files must have a header)
	if _, err := s.file.Seek(HeaderSize, io.SeekStart); err != nil {
		return nil, fmt.Errorf("error seeking past header: %w", err)
	}

	var totalKeySize int64
	var totalDataSize int64    // Uncompressed data size for averages
	var activeRecordSize int64 // On-disk size of active records (compressed)

	// Read all records in the file
	for {
		// Skip any padding bytes
		paddingCount, err := s.skipPaddingBytes()
		if err != nil {
			if err == io.EOF {
				// Add final padding before breaking
				stats.PaddingBytes += paddingCount
				break
			}
			return nil, fmt.Errorf("error skipping padding: %w", err)
		}
		stats.PaddingBytes += paddingCount

		// Check if we're at EOF after skipping padding
		posAfterPadding, _ := s.file.Seek(0, io.SeekCurrent)
		if posAfterPadding >= stats.FileSize {
			break
		}

		// Read record metadata and data
		recordType, key, data, recordSize, err := s.readRecord(true, false)
		if err != nil {
			if err == io.EOF {
				break // End of file
			}
			// Any other error indicates corruption (e.g., truncated record, CRC mismatch, invalid format)
			return nil, fmt.Errorf("database corruption detected at position 0x%x: %w", posAfterPadding, err)
		}

		if len(key) == 0 {
			stats.HeaderSize += int64(recordSize) // Encryption record
			continue
		}

		// Count the record
		stats.TotalRecords++
		totalKeySize += int64(len(key))
		totalDataSize += int64(len(data)) // Uncompressed size

		if isDeleted(recordType) {
			stats.DeletedRecords++
			stats.WastedSpace += int64(recordSize)
		} else {
			stats.ActiveRecords++
			activeRecordSize += int64(recordSize) // On-disk size (compressed + metadata)
		}
	}

	// Calculate data size (all records, excluding header and padding)
	stats.DataSize = stats.FileSize - stats.HeaderSize - stats.PaddingBytes

	// Calculate wasted space percentage and efficiency
	usableSpace := stats.FileSize - stats.HeaderSize
	if usableSpace > 0 {
		totalWasted := stats.WastedSpace + stats.PaddingBytes
		stats.WastedPercent = (float64(totalWasted) / float64(usableSpace)) * 100.0
		// Efficiency = percentage of disk space used by active records (compressed)
		stats.Efficiency = (float64(activeRecordSize) / float64(usableSpace)) * 100.0
	}

	// Calculate averages
	if stats.TotalRecords > 0 {
		stats.AverageKeySize = float64(totalKeySize) / float64(stats.TotalRecords)
		stats.AverageDataSize = float64(totalDataSize) / float64(stats.TotalRecords)
	}

	s.logger.Info("Verify completed",
		Field{Key: "file_size", Value: stats.FileSize},
		Field{Key: "total_records", Value: stats.TotalRecords},
		Field{Key: "active_records", Value: stats.ActiveRecords},
		Field{Key: "deleted_records", Value: stats.DeletedRecords},
		Field{Key: "wasted_percent", Value: fmt.Sprintf("%.2f", stats.WastedPercent)},
		Field{Key: "efficiency", Value: fmt.Sprintf("%.2f", stats.Efficiency)},
		Field{Key: "duration_ms", Value: time.Since(startTime).Milliseconds()},
	)

	return stats, nil
}

// CompactCtx removes deleted records by creating a new file with only active records with context support
// For keys that appear multiple times, only the last occurrence is kept
// Returns ctx.Err() if context is cancelled
func (s *SKV) CompactCtx(ctx context.Context) error {
	// Check context before acquiring lock
	if err := ctx.Err(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Check context after acquiring lock
	if err := ctx.Err(); err != nil {
		return err
	}

	return s.compactInternalCtx(ctx)
}

// Compact removes deleted records by creating a new file with only active records
// For keys that appear multiple times, only the last occurrence is kept
func (s *SKV) Compact() error {
	return s.CompactCtx(context.Background())
}

// compactInternalCtx is the internal implementation of Compact with context support
// Used by CompactCtx and CloseWithCompact
//
// This function uses a safe atomic approach:
// 1. Write compacted data to a temporary file
// 2. Sync the temporary file to disk
// 3. Close the original file
// 4. Atomically rename temp file over original (OS atomic operation)
// 5. Reopen the file
//
// This ensures that if there's any failure during compaction, the original
// file remains intact and no data is lost.
func (s *SKV) compactInternalCtx(ctx context.Context) error {
	if err := s.checkUsable(); err != nil {
		return err
	}
	startTime := time.Now()

	// Get initial stats
	initialSize, _ := s.file.Stat()
	var beforeBytes int64 = 0
	if initialSize != nil {
		beforeBytes = initialSize.Size()
	}

	// Create temporary file in the same directory as the database
	// (important for atomic rename to work on all platforms)
	tmpFile, err := os.CreateTemp(filepath.Dir(s.filePath), ".skv-compact-*.tmp")
	if err != nil {
		return fmt.Errorf("error creating temporary file: %w", err)
	}
	tmpFilename := tmpFile.Name()

	// Ensure temp file is cleaned up on error
	defer func() {
		// Only remove if it still exists (won't exist after successful rename)
		if _, err := os.Stat(tmpFilename); err == nil {
			os.Remove(tmpFilename)
		}
	}()

	// Write header to temp file
	if _, err := tmpFile.Write(fileHeader(s.encryption)); err != nil {
		tmpFile.Close()
		s.logger.Error("Compact failed during header write",
			Field{Key: "error", Value: err.Error()},
			Field{Key: "duration_ms", Value: time.Since(startTime).Milliseconds()},
		)
		return fmt.Errorf("error writing header to temp file: %w", err)
	}

	// Process records one by one using streaming approach
	newCache := make(map[string]int64)

	for keyStr, position := range s.cache {
		// Check context periodically
		if err := ctx.Err(); err != nil {
			tmpFile.Close()
			return err
		}

		// Copy the record as it is, keeping its encryption and compression
		record, err := s.recordAt(position)
		if err != nil {
			tmpFile.Close()
			return err
		}
		pos, err := tmpFile.Seek(0, io.SeekCurrent)
		if err != nil {
			tmpFile.Close()
			return fmt.Errorf("error getting position in temp file: %w", err)
		}
		// CopyN allocates a buffer for the size of the record, up to 32 KB
		size := int64(record.size)
		if _, err := io.CopyN(tmpFile, io.NewSectionReader(s.file, position, size), size); err != nil {
			tmpFile.Close()
			return fmt.Errorf("error copying record: %w", err)
		}

		newCache[keyStr] = pos
	}

	// Sync temp file to ensure all data is written to disk
	if err := tmpFile.Sync(); err != nil {
		tmpFile.Close()
		return fmt.Errorf("error syncing temp file: %w", err)
	}

	// Close temp file
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("error closing temp file: %w", err)
	}

	// Close original file
	if err := s.file.Close(); err != nil {
		return fmt.Errorf("error closing original file: %w", err)
	}

	// Atomically rename temp file over original
	// This is an atomic operation on all major platforms
	if err := os.Rename(tmpFilename, s.filePath); err != nil {
		// Critical error: try to reopen original file
		if f, reopenErr := os.OpenFile(s.filePath, os.O_RDWR, 0644); reopenErr == nil {
			s.file = f
		}
		return fmt.Errorf("error renaming temp file (original file may still be intact): %w", err)
	}

	// Reopen the file
	f, err := os.OpenFile(s.filePath, os.O_RDWR, 0644)
	if err != nil {
		return fmt.Errorf("error reopening file after compact: %w", err)
	}
	s.file = f

	// Update cache with new positions
	s.cache = newCache
	s.stale = make(map[string][]int64)

	// Clear free space list (compaction eliminates all deleted records)
	s.freeSpace = make([]FreeSpace, 0)

	// Get final stats
	finalSize, _ := s.file.Stat()
	var afterBytes int64 = 0
	if finalSize != nil {
		afterBytes = finalSize.Size()
	}

	savedBytes := beforeBytes - afterBytes
	savedPercent := float64(0)
	if beforeBytes > 0 {
		savedPercent = (float64(savedBytes) / float64(beforeBytes)) * 100.0
	}

	s.logger.Info("Compact completed",
		Field{Key: "before_bytes", Value: beforeBytes},
		Field{Key: "after_bytes", Value: afterBytes},
		Field{Key: "saved_bytes", Value: savedBytes},
		Field{Key: "saved_percent", Value: fmt.Sprintf("%.2f", savedPercent)},
		Field{Key: "active_records", Value: len(s.cache)},
		Field{Key: "duration_ms", Value: time.Since(startTime).Milliseconds()},
	)

	return nil
}

// compactInternal is the internal implementation of Compact without locking
// Used by CloseWithCompact to avoid deadlock
func (s *SKV) compactInternal() error {
	return s.compactInternalCtx(context.Background())
}

// Keys returns a list of all active keys in the database
func (s *SKV) Keys() ([][]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Convert cache keys to slice
	keys := make([][]byte, 0, len(s.cache))
	for keyStr := range s.cache {
		keys = append(keys, []byte(keyStr))
	}

	return keys, nil
}

// String-based convenience functions

// PutString stores a new key-value pair using strings
func (s *SKV) PutString(key string, value string) error {
	return s.Put([]byte(key), []byte(value))
}

// UpdateString updates an existing key with a new value using strings
func (s *SKV) UpdateString(key string, value string) error {
	return s.Update([]byte(key), []byte(value))
}

// GetString retrieves the value for a key using strings
func (s *SKV) GetString(key string) (string, error) {
	value, err := s.Get([]byte(key))
	if err != nil {
		return "", err
	}
	return string(value), nil
}

// DeleteString deletes a key using a string
func (s *SKV) DeleteString(key string) error {
	return s.Delete([]byte(key))
}

// KeysString returns a list of all active keys as strings
func (s *SKV) KeysString() ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	keys := make([]string, 0, len(s.cache))
	for keyStr := range s.cache {
		keys = append(keys, keyStr)
	}
	return keys, nil
}

// Exists checks if a key exists in the database
func (s *SKV) Exists(key []byte) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	_, exists := s.cache[string(key)]
	return exists
}

// Has is an alias for Exists (more idiomatic name)
func (s *SKV) Has(key []byte) bool {
	return s.Exists(key)
}

// ExistsString checks if a key exists using a string
func (s *SKV) ExistsString(key string) bool {
	return s.Exists([]byte(key))
}

// HasString is an alias for ExistsString
func (s *SKV) HasString(key string) bool {
	return s.ExistsString(key)
}

// Count returns the number of active keys in the database
func (s *SKV) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return len(s.cache)
}

// Clear removes all keys from the database by truncating the file
func (s *SKV) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.checkUsable(); err != nil {
		return err
	}

	// Truncate the file to 0 bytes
	if err := s.file.Truncate(0); err != nil {
		return fmt.Errorf("error truncating file: %w", err)
	}

	// Seek to the beginning
	if _, err := s.file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("error seeking to start: %w", err)
	}

	// Write header to the empty file
	if err := s.writeHeader(); err != nil {
		return fmt.Errorf("error writing header: %w", err)
	}

	// Clear the cache and free space list
	s.cache = make(map[string]int64)
	s.stale = make(map[string][]int64)
	s.freeSpace = make([]FreeSpace, 0)
	for _, idx := range s.indexes {
		idx.mu.Lock()
		idx.index = make(map[string][]string)
		idx.mu.Unlock()
	}

	return nil
}

// GetOrDefault retrieves the value for a key, returning a default value if not found
func (s *SKV) GetOrDefault(key []byte, defaultValue []byte) []byte {
	value, err := s.Get(key)
	if err != nil {
		return defaultValue
	}
	return value
}

// GetOrDefaultString retrieves the value for a key as string, returning a default if not found
func (s *SKV) GetOrDefaultString(key string, defaultValue string) string {
	value, err := s.GetString(key)
	if err != nil {
		return defaultValue
	}
	return value
}

// ForEach iterates over all active keys and values in the database
// The callback function receives each key-value pair
// If the callback returns an error, iteration stops and the error is returned
//
// Note: Iteration order is NOT guaranteed (iterates over internal cache map)
// For ordered iteration, use NewCursor() or AllCursor()
//
// Performance: Values are read on-demand from disk, so memory usage is constant
// regardless of database size (only keys are in memory via cache)
func (s *SKV) ForEach(fn func(key []byte, value []byte) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Iterate over all cached keys
	for _, position := range s.cache {
		// Seek to the record position
		if _, err := s.file.Seek(position, io.SeekStart); err != nil {
			return fmt.Errorf("error seeking to position: %w", err)
		}

		// Read the record
		_, key, data, _, err := s.readRecord(true, false)
		if err != nil {
			return fmt.Errorf("error reading record: %w", err)
		}

		// Call the callback function
		if err := fn(key, data); err != nil {
			return err
		}
	}

	return nil
}

// ForEachString iterates over all active keys and values as strings
func (s *SKV) ForEachString(fn func(key string, value string) error) error {
	return s.ForEach(func(key []byte, value []byte) error {
		return fn(string(key), string(value))
	})
}

// PutBatch stores multiple key-value pairs in a single operation
// The operation is atomic: if any key already exists or there is an error, nothing is stored
func (s *SKV) PutBatch(items map[string][]byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Check if any key already exists
	for key := range items {
		if _, exists := s.cache[key]; exists {
			return fmt.Errorf("key %q already exists: %w", key, ErrKeyExists)
		}
	}

	ops := make([]putOp, 0, len(items))
	for key, data := range items {
		if len(key) == 0 {
			return fmt.Errorf("key cannot be empty")
		}
		if len(key) > 255 {
			return fmt.Errorf("key %q too long (max 255 bytes)", key)
		}
		op, err := s.newPutOp([]byte(key), data)
		if err != nil {
			return fmt.Errorf("error writing key %q: %w", key, err)
		}
		ops = append(ops, op)
	}

	return s.commit(ops, nil)
}

// PutBatchString stores multiple key-value pairs using strings
func (s *SKV) PutBatchString(items map[string]string) error {
	byteItems := make(map[string][]byte, len(items))
	for key, value := range items {
		byteItems[key] = []byte(value)
	}
	return s.PutBatch(byteItems)
}

// GetBatch retrieves multiple keys at once
// Returns a map with the values for existing keys
// Missing keys are not included in the result map
func (s *SKV) GetBatch(keys [][]byte) (map[string][]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	result := make(map[string][]byte, len(keys))

	for _, key := range keys {
		keyStr := string(key)
		position, found := s.cache[keyStr]
		if !found {
			continue // Skip missing keys
		}

		// Seek to the record position
		if _, err := s.file.Seek(position, io.SeekStart); err != nil {
			return nil, fmt.Errorf("error seeking to position: %w", err)
		}

		// Read the record
		_, _, data, _, err := s.readRecord(true, false)
		if err != nil {
			return nil, fmt.Errorf("error reading record: %w", err)
		}

		result[keyStr] = data
	}

	return result, nil
}

// BackupRecord represents a single key-value pair in the backup
type BackupRecord struct {
	Key      string `json:"key"`
	KeyB64   string `json:"key_b64,omitempty"`   // Used instead of Key when the key is not valid UTF-8
	Value    string `json:"value,omitempty"`     // Used when data is valid UTF-8 string
	ValueB64 string `json:"value_b64,omitempty"` // Used when data is binary (base64 encoded)
	IsBinary bool   `json:"is_binary"`           // True if ValueB64 is used

	// Encryption parameters, only in the first record of an encrypted backup
	Encryption string `json:"encryption,omitempty"`
}

// Backup creates a JSON backup of all key-value pairs in the database
// IMPORTANT: Keys and values are stored as-is (encrypted if encryption is enabled)
// The backup preserves the encryption state - encrypted data stays encrypted
func (s *SKV) Backup(filename string) error {
	s.mu.Lock() // Reading moves the file position, so it must be exclusive
	defer s.mu.Unlock()

	records := make([]BackupRecord, 0, len(s.cache))

	// Iterate through all cached keys
	for key, position := range s.cache {
		// Seek to the record position
		if _, err := s.file.Seek(position, io.SeekStart); err != nil {
			return fmt.Errorf("error seeking to position for key %q: %w", key, err)
		}

		// Read the record WITHOUT decryption (skipEncryption=true)
		// This preserves encrypted data as-is
		_, keyBytes, data, _, err := s.readRecord(true, true)
		if err != nil {
			return fmt.Errorf("error reading record for key %q: %w", key, err)
		}

		record := BackupRecord{
			Key: string(keyBytes),
		}
		if !utf8.Valid(keyBytes) {
			record.Key = ""
			record.KeyB64 = base64.StdEncoding.EncodeToString(keyBytes)
		}

		// Decide how to encode the value
		if len(data) <= 256 && utf8.Valid(data) {
			// Try to store as string if it's valid UTF-8 and small enough
			record.Value = string(data)
			record.IsBinary = false
		} else {
			// Store as base64
			record.ValueB64 = base64.StdEncoding.EncodeToString(data)
			record.IsBinary = true
		}

		records = append(records, record)
	}

	if s.encryption != nil && len(records) > 0 {
		records[0].Encryption = base64.StdEncoding.EncodeToString(s.encryption)
	}

	// Create the backup file
	file, err := os.Create(filename)
	if err != nil {
		return fmt.Errorf("error creating backup file: %w", err)
	}
	defer file.Close()

	// Encode to JSON with indentation for readability
	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(records); err != nil {
		return fmt.Errorf("error encoding backup to JSON: %w", err)
	}

	return nil
}

// Restore loads key-value pairs from a JSON backup file
// If the backup was created from an encrypted database, this database must use the same
// encryption and password. Otherwise it returns ErrWrongPassword or ErrEncrypted
// This will overwrite existing keys with the same name
// The operation is atomic: if there is an error, nothing is restored
// The database is not cleared before restore - existing keys not in the backup remain
func (s *SKV) Restore(filename string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Open the backup file
	file, err := os.Open(filename)
	if err != nil {
		return fmt.Errorf("error opening backup file: %w", err)
	}
	defer file.Close()

	// Decode JSON
	var records []BackupRecord
	decoder := json.NewDecoder(file)
	if err := decoder.Decode(&records); err != nil {
		return fmt.Errorf("error decoding backup JSON: %w", err)
	}

	source, err := s.backupEncryptor(records)
	if err != nil {
		return err
	}

	// Prepare all records. If a key is repeated, the last one is used
	ops := make(map[string]putOp, len(records))
	for _, record := range records {
		var data []byte

		if record.IsBinary {
			// Decode from base64
			data, err = base64.StdEncoding.DecodeString(record.ValueB64)
			if err != nil {
				return fmt.Errorf("error decoding base64 for key %q: %w", record.Key, err)
			}
		} else {
			// Use string value directly
			data = []byte(record.Value)
		}

		key := []byte(record.Key)
		if record.KeyB64 != "" {
			key, err = base64.StdEncoding.DecodeString(record.KeyB64)
			if err != nil {
				return fmt.Errorf("error decoding base64 key: %w", err)
			}
		}
		if len(key) == 0 {
			return fmt.Errorf("key cannot be empty")
		}

		key, err := source.decryptKey(key)
		if err != nil {
			return fmt.Errorf("error decrypting key: %w", err)
		}
		if data, err = source.decryptValue(key, data); err != nil {
			return fmt.Errorf("error decrypting value of key %q: %w", key, err)
		}
		op, err := s.newPutOp(key, data)
		if err != nil {
			return fmt.Errorf("error restoring key %q: %w", key, err)
		}
		ops[op.key] = op
	}

	return s.commit(slices.Collect(maps.Values(ops)), nil)
}

// backupEncryptor returns the encryptor needed to read a backup. Its salt can be
// different from the one of this database
func (s *SKV) backupEncryptor(records []BackupRecord) (encryptor, error) {
	if s.isPlain() {
		if len(records) > 0 && records[0].Encryption != "" {
			return nil, fmt.Errorf("error reading backup: %w", ErrEncrypted)
		}
		return s.encryptor, nil
	}
	if len(records) == 0 || records[0].Encryption == "" {
		return legacyEncryptor(s.encryptionType, s.password) // Created by v0.8 or earlier
	}
	info, err := base64.StdEncoding.DecodeString(records[0].Encryption)
	if err != nil {
		return nil, fmt.Errorf("error decoding encryption parameters: %w", err)
	}
	source, err := openEncryptionInfo(info, s.encryptionType, s.password)
	if err != nil {
		return nil, fmt.Errorf("error reading backup: %w", err)
	}
	return source, nil
}

// GetBatchString retrieves multiple keys using strings
// Returns a map with the values for existing keys
// Missing keys are not included in the result map
func (s *SKV) GetBatchString(keys []string) (map[string]string, error) {
	byteKeys := make([][]byte, len(keys))
	for i, key := range keys {
		byteKeys[i] = []byte(key)
	}

	byteResult, err := s.GetBatch(byteKeys)
	if err != nil {
		return nil, err
	}

	result := make(map[string]string, len(byteResult))
	for key, value := range byteResult {
		result[key] = string(value)
	}

	return result, nil
}

// PutFile stores a file from disk into the database
// The file contents are read and stored as the value for the given key
// Returns error if file cannot be read or if key already exists
func (s *SKV) PutFile(key string, filePath string) error {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("error reading file %s: %w", filePath, err)
	}
	return s.Put([]byte(key), data)
}

// GetFile retrieves a value from the database and writes it to a file
// Creates the file if it doesn't exist, overwrites if it does
// Returns error if key not found or if file cannot be written
func (s *SKV) GetFile(key string, filePath string) error {
	data, err := s.Get([]byte(key))
	if err != nil {
		return err
	}

	err = os.WriteFile(filePath, data, 0644)
	if err != nil {
		return fmt.Errorf("error writing file %s: %w", filePath, err)
	}

	return nil
}

// UpdateFile updates an existing key with the contents of a file
// Returns error if file cannot be read or if key doesn't exist
func (s *SKV) UpdateFile(key string, filePath string) error {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("error reading file %s: %w", filePath, err)
	}
	return s.Update([]byte(key), data)
}

// PutStream stores a new key by reading its value from an io.Reader
// This is useful for large values that shouldn't be loaded entirely into memory
// The size parameter must be the exact number of bytes that will be read from the reader
// Returns ErrKeyExists if the key already exists
func (s *SKV) PutStream(key []byte, reader io.Reader, size int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(key) == 0 {
		return fmt.Errorf("key cannot be empty")
	}
	if len(key) > 255 {
		return fmt.Errorf("key too long (max 255 bytes)")
	}
	if size < 0 {
		return fmt.Errorf("size cannot be negative")
	}

	// Check if the key already exists in cache
	if _, exists := s.cache[string(key)]; exists {
		return ErrKeyExists
	}

	op, err := s.newStreamOp(key, reader, uint64(size))
	if err == nil {
		err = s.commit([]putOp{op}, nil)
	}
	if err != nil {
		s.logger.Warn("PutStream failed",
			Field{Key: "key", Value: string(key)},
			Field{Key: "error", Value: err.Error()},
		)
		return err
	}

	s.logger.Debug("PutStream successful",
		Field{Key: "key", Value: string(key)},
		Field{Key: "size", Value: size},
		Field{Key: "position", Value: s.cache[string(key)]},
	)

	return nil
}

// PutStreamString is a convenience wrapper for PutStream using string keys
func (s *SKV) PutStreamString(key string, reader io.Reader, size int64) error {
	return s.PutStream([]byte(key), reader, size)
}

// UpdateStream updates an existing key by reading its new value from an io.Reader
// This is useful for large values that shouldn't be loaded entirely into memory
// The size parameter must be the exact number of bytes that will be read from the reader
// Returns ErrKeyNotFound if the key doesn't exist
func (s *SKV) UpdateStream(key []byte, reader io.Reader, size int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(key) == 0 {
		return fmt.Errorf("key cannot be empty")
	}
	if size < 0 {
		return fmt.Errorf("size cannot be negative")
	}

	// Check if the key exists in cache
	if _, exists := s.cache[string(key)]; !exists {
		return ErrKeyNotFound
	}

	op, err := s.newStreamOp(key, reader, uint64(size))
	if err == nil {
		err = s.commit([]putOp{op}, nil)
	}
	if err != nil {
		s.logger.Warn("UpdateStream failed",
			Field{Key: "key", Value: string(key)},
			Field{Key: "error", Value: err.Error()},
		)
		return err
	}

	s.logger.Debug("UpdateStream successful",
		Field{Key: "key", Value: string(key)},
		Field{Key: "size", Value: size},
		Field{Key: "position", Value: s.cache[string(key)]},
	)

	return nil
}

// UpdateStreamString is a convenience wrapper for UpdateStream using string keys
func (s *SKV) UpdateStreamString(key string, reader io.Reader, size int64) error {
	return s.UpdateStream([]byte(key), reader, size)
}

// GetStream retrieves the value for a key and writes it to an io.Writer
// This is useful for large values that shouldn't be loaded entirely into memory
// Returns the number of bytes written and any error encountered
func (s *SKV) GetStream(key []byte, writer io.Writer) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(key) == 0 {
		return 0, fmt.Errorf("key cannot be empty")
	}

	// Check cache for position
	position, found := s.cache[string(key)]
	if !found {
		return 0, ErrKeyNotFound
	}

	// Seek to the record position
	if _, err := s.file.Seek(position, io.SeekStart); err != nil {
		return 0, fmt.Errorf("error seeking to position: %w", err)
	}

	// Read record type
	typeBuf := make([]byte, 1)
	if _, err := io.ReadFull(s.file, typeBuf); err != nil {
		return 0, fmt.Errorf("error reading type: %w", err)
	}
	recordType := typeBuf[0]

	// Encrypted or compressed values have to be loaded to decode them
	if !s.isPlain() || getCompressionType(recordType) != CompressionNone {
		if _, err := s.file.Seek(position, io.SeekStart); err != nil {
			return 0, fmt.Errorf("error seeking to position: %w", err)
		}
		_, _, data, _, err := s.readRecord(true, false)
		if err != nil {
			return 0, err
		}
		n, err := writer.Write(data)
		if err != nil {
			return int64(n), fmt.Errorf("error writing to stream: %w", err)
		}
		return int64(n), nil
	}

	// Initialize streaming CRC calculation based on record type
	baseType := getBaseType(recordType)
	var hasher16 *crc16Hash
	var hasher32 hash.Hash32
	if baseType == Type1Byte {
		hasher16 = newCRC16Hash()
		hasher16.Write(typeBuf)
	} else {
		hasher32 = crc32.NewIEEE()
		hasher32.Write(typeBuf)
	}

	// Helper function to read and update CRC
	readAndHash := func(buf []byte) error {
		if _, err := io.ReadFull(s.file, buf); err != nil {
			return err
		}
		if hasher16 != nil {
			hasher16.Write(buf)
		} else {
			hasher32.Write(buf)
		}
		return nil
	}

	// Read key size
	keySizeBuf := make([]byte, 1)
	if err := readAndHash(keySizeBuf); err != nil {
		return 0, fmt.Errorf("error reading key size: %w", err)
	}
	keySize := keySizeBuf[0]

	// Read the key (need it for CRC)
	keyData := make([]byte, keySize)
	if err := readAndHash(keyData); err != nil {
		return 0, fmt.Errorf("error reading key: %w", err)
	}

	// Read data size
	var dataSize uint64
	var dataSizeBuf []byte

	switch baseType {
	case Type1Byte:
		dataSizeBuf = make([]byte, 1)
		if err := readAndHash(dataSizeBuf); err != nil {
			return 0, fmt.Errorf("error reading data size: %w", err)
		}
		dataSize = uint64(dataSizeBuf[0])
	case Type2Bytes:
		dataSizeBuf = make([]byte, 2)
		if err := readAndHash(dataSizeBuf); err != nil {
			return 0, fmt.Errorf("error reading data size: %w", err)
		}
		dataSize = uint64(binary.LittleEndian.Uint16(dataSizeBuf))
	case Type4Bytes:
		dataSizeBuf = make([]byte, 4)
		if err := readAndHash(dataSizeBuf); err != nil {
			return 0, fmt.Errorf("error reading data size: %w", err)
		}
		dataSize = uint64(binary.LittleEndian.Uint32(dataSizeBuf))
	case Type8Bytes:
		dataSizeBuf = make([]byte, 8)
		if err := readAndHash(dataSizeBuf); err != nil {
			return 0, fmt.Errorf("error reading data size: %w", err)
		}
		dataSize = binary.LittleEndian.Uint64(dataSizeBuf)
	default:
		return 0, fmt.Errorf("unknown record type: 0x%02X", recordType)
	}

	// Stream the data in chunks to avoid loading everything into memory
	const bufferSize = 64 * 1024 // 64KB buffer
	var totalWritten int64
	remaining := dataSize

	for remaining > 0 {
		chunkSize := bufferSize
		if remaining < bufferSize {
			chunkSize = int(remaining)
		}

		chunk := make([]byte, chunkSize)
		if err := readAndHash(chunk); err != nil {
			return totalWritten, fmt.Errorf("error reading data chunk: %w", err)
		}

		written, err := writer.Write(chunk)
		if err != nil {
			return totalWritten, fmt.Errorf("error writing to stream: %w", err)
		}

		totalWritten += int64(written)
		remaining -= uint64(chunkSize)
	}

	// Read and verify CRC
	if baseType == Type1Byte {
		// CRC-16
		crcBuf := make([]byte, 2)
		if _, err := io.ReadFull(s.file, crcBuf); err != nil {
			return totalWritten, fmt.Errorf("error reading CRC: %w", err)
		}
		storedCRC := binary.LittleEndian.Uint16(crcBuf)
		calculatedCRC := hasher16.Sum16()
		if storedCRC != calculatedCRC {
			return totalWritten, fmt.Errorf("CRC mismatch: expected 0x%04X, got 0x%04X (record may be corrupted)", storedCRC, calculatedCRC)
		}
	} else {
		// CRC-32
		crcBuf := make([]byte, 4)
		if _, err := io.ReadFull(s.file, crcBuf); err != nil {
			return totalWritten, fmt.Errorf("error reading CRC: %w", err)
		}
		storedCRC := binary.LittleEndian.Uint32(crcBuf)
		calculatedCRC := hasher32.Sum32()
		if storedCRC != calculatedCRC {
			return totalWritten, fmt.Errorf("CRC mismatch: expected 0x%08X, got 0x%08X (record may be corrupted)", storedCRC, calculatedCRC)
		}
	}

	return totalWritten, nil
}

// GetStreamString is a convenience wrapper for GetStream using string keys
func (s *SKV) GetStreamString(key string, writer io.Writer) (int64, error) {
	return s.GetStream([]byte(key), writer)
}
