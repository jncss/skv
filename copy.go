package skv

import (
	"bytes"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
)

// CopyTo copies all the records to a new database, which can have different
// compression, encryption or password. It fails if the file already exists.
//
// Use it to change the password, or to move a database encrypted by v0.8 or
// earlier to the current encryption.
func (s *SKV) CopyTo(name string, opts *Options) (err error) {
	const batchBytes = 8 * 1024 * 1024
	const batchRecords = 1000

	name = withExtension(name)
	if err := createExclusive(name); err != nil {
		return err
	}
	dst, err := OpenWithOptions(name, opts)
	if err != nil {
		os.Remove(name)
		return err
	}
	defer func() {
		if closeErr := dst.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			os.Remove(name)
		}
	}()

	dst.mu.Lock()
	defer dst.mu.Unlock()

	var batch []putOp
	var size uint64
	flush := func() error {
		err := dst.commit(batch, nil)
		batch, size = nil, 0
		return err
	}
	err = s.ForEach(func(key, value []byte) error {
		op, err := dst.newPutOp(key, value)
		if err != nil {
			return fmt.Errorf("error copying key %q: %w", key, err)
		}
		batch = append(batch, op)
		size += op.record.size
		if size >= batchBytes || len(batch) >= batchRecords {
			return flush()
		}
		return nil
	})
	if err != nil {
		return err
	}
	return flush()
}

// createExclusive creates an empty file, failing if it already exists
func createExclusive(name string) error {
	file, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("error creating file: %w", err)
	}
	return file.Close()
}

// RecoverStats is the result of RecoverFile
type RecoverStats struct {
	Records      int   // Active records copied, including repeated keys
	SkippedBytes int64 // Bytes that do not belong to any valid record
}

// RecoverFile extracts the records with a valid CRC from a damaged file and
// writes them to a new one. Records are copied as they are, so the new file has
// the same encryption and password as the original, which are not needed here.
func RecoverFile(damaged, recovered string) (RecoverStats, error) {
	var stats RecoverStats
	content, err := os.ReadFile(damaged)
	if err != nil {
		return stats, fmt.Errorf("error reading file: %w", err)
	}

	var records bytes.Buffer
	var encryption []byte
	for rest := content[min(len(content), HeaderSize):]; len(rest) > 0; {
		if rest[0] == PaddingByte {
			rest = rest[1:]
			continue
		}
		key, data, size, ok := parseRecord(rest)
		if !ok || (len(key) == 0 && (len(data) != encryptionInfoSize || data[0] != encryptionVersion)) {
			stats.SkippedBytes++
			rest = rest[1:]
			continue
		}
		if len(key) == 0 {
			if encryption == nil {
				encryption = data
			}
		} else if !isDeleted(rest[0]) {
			stats.Records++
			records.Write(rest[:size])
		}
		rest = rest[size:]
	}

	recovered = withExtension(recovered)
	if err := createExclusive(recovered); err != nil {
		return stats, err
	}
	output := append(fileHeader(encryption), records.Bytes()...)
	if err := os.WriteFile(recovered, output, 0644); err != nil {
		os.Remove(recovered)
		return stats, fmt.Errorf("error writing file: %w", err)
	}
	return stats, nil
}

// parseRecord decodes the record at the beginning of buf, checking its CRC. The
// key and the data are returned as they are stored
func parseRecord(buf []byte) (key, data []byte, size uint64, ok bool) {
	if len(buf) < 2 {
		return nil, nil, 0, false
	}
	recordType := buf[0]
	baseType := getBaseType(recordType)
	var width uint64
	switch baseType {
	case Type1Byte, Type2Bytes, Type4Bytes, Type8Bytes:
		width = uint64(baseType)
	default:
		return nil, nil, 0, false
	}
	if recordType&CompressedFlag == CompressedFlag {
		return nil, nil, 0, false // Unknown compression
	}

	keyEnd := 2 + uint64(buf[1])
	sizeStart := keyEnd
	if getCompressionType(recordType) != CompressionNone {
		sizeStart += width
	}
	dataStart := sizeStart + width
	if dataStart > uint64(len(buf)) {
		return nil, nil, 0, false
	}
	var dataSize uint64
	for i := dataStart; i > sizeStart; i-- {
		dataSize = dataSize<<8 | uint64(buf[i-1])
	}
	if dataSize > uint64(len(buf)) {
		return nil, nil, 0, false
	}
	size = calculateRecordSize(buf[1], dataSize, recordType)
	if size > uint64(len(buf)) {
		return nil, nil, 0, false
	}

	// The CRC was calculated before setting the deleted flag
	dataEnd := dataStart + dataSize
	first := []byte{recordType &^ DeletedFlag}
	if baseType == Type1Byte {
		h := newCRC16Hash()
		h.Write(first)
		h.Write(buf[1:dataEnd])
		ok = uint16(buf[dataEnd])|uint16(buf[dataEnd+1])<<8 == h.Sum16()
	} else {
		h := crc32.NewIEEE()
		h.Write(first)
		h.Write(buf[1:dataEnd])
		var stored uint32
		for i := 3; i >= 0; i-- {
			stored = stored<<8 | uint32(buf[dataEnd+uint64(i)])
		}
		ok = stored == h.Sum32()
	}
	return buf[2:keyEnd], buf[dataStart:dataEnd], size, ok
}

// fileHeader returns the beginning of a file: the header and, if the database
// is encrypted, the encryption records
func fileHeader(encryption []byte) []byte {
	header := []byte(HeaderMagic)
	header = append(header, VersionMajor, VersionMinor, VersionPatch)
	if encryption == nil {
		return header
	}
	record := append([]byte{Type1Byte, 0, byte(len(encryption))}, encryption...)
	crc := calculateCRC16(record)
	record = append(record, byte(crc), byte(crc>>8))
	return append(header, bytes.Repeat(record, encryptionInfoCopies)...)
}

// readEncryptionInfo returns the content of the encryption record of the file,
// or nil if it doesn't have one
func (s *SKV) readEncryptionInfo() ([]byte, error) {
	buf := make([]byte, len(fileHeader(make([]byte, encryptionInfoSize)))-HeaderSize)
	n, err := s.file.ReadAt(buf, HeaderSize)
	if n == 0 && err != nil {
		return nil, nil // Empty database
	}
	recordSize := len(buf) / encryptionInfoCopies
	for start := 0; start+recordSize <= n; start += recordSize {
		if key, data, _, ok := parseRecord(buf[start:n]); ok && len(key) == 0 {
			return data, nil
		}
	}
	return nil, nil
}

// setupEncryption configures the encryption of the file according to opts. The
// header must have been written or verified
func (s *SKV) setupEncryption(opts *Options) error {
	var err error
	if opts.Encryption != EncryptionNone && opts.EncryptionPassword == "" {
		return fmt.Errorf("password required for %s encryption", opts.Encryption)
	}
	s.encryptionType = opts.Encryption
	s.password = opts.EncryptionPassword

	if s.encryption, err = s.readEncryptionInfo(); err != nil {
		return err
	}
	if s.encryption != nil {
		s.encryptor, err = openEncryptionInfo(s.encryption, opts.Encryption, opts.EncryptionPassword)
		return err
	}
	if opts.Encryption == EncryptionNone {
		s.encryptor = &noEncryption{}
		return nil
	}

	info, err := s.file.Stat()
	if err != nil {
		return fmt.Errorf("error getting file info: %w", err)
	}
	if info.Size() > HeaderSize {
		s.logger.Warn("Database uses the encryption of v0.8 or earlier, which is weak and cannot detect a wrong password; see CopyTo")
		s.encryptor, err = legacyEncryptor(opts.Encryption, opts.EncryptionPassword)
		return err
	}
	if s.readOnly {
		return errors.New("database is empty")
	}
	if s.encryption, s.encryptor, err = newEncryptionInfo(opts.Encryption, opts.EncryptionPassword); err != nil {
		return err
	}
	return s.writeHeader()
}
