package skv

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"os"
	"slices"
)

// All modifications of the data file go through SKV.commit, which guarantees
// that an operation is either applied completely or not at all:
//
//  1. The WAL records which areas of the file are about to be written.
//  2. The new records are written and synced. The old ones are still intact.
//  3. If old records must be erased, the WAL records their positions. From
//     this point on the operation is committed.
//  4. The old records are flagged as deleted and the file is synced.
//  5. The WAL is truncated.
//
// After a crash before step 3 the written areas are wiped (undo); after it the
// old records are erased (redo). See SKV.recoverRegions.

const ioBufferSize = 64 * 1024

// Points of commit at which the tests simulate a crash
const (
	stepWritten = "written" // new records written, maybe partially
	stepErased  = "erased"  // committed, old records maybe partially erased
	stepDone    = "done"
)

func (s *SKV) step(name string) {
	if s.stepHook != nil {
		s.stepHook(name)
	}
}

// encodedRecord is a record ready to be written: everything but the CRC
type encodedRecord struct {
	head    []byte    // type, key size, key, [original size], data size
	payload []byte    // data, unless it comes from reader
	reader  io.Reader // source of the data for streamed records
	size    uint64    // total size on disk, including the CRC
}

// putOp is a record to be stored by commit
type putOp struct {
	key    string // plain (decrypted) key
	record *encodedRecord
	data   []byte // plain data, used to update the indexes
	reload bool   // data is not available and must be read back for the indexes
}

// appendSize appends a size field using the width that corresponds to baseType
func appendSize(buf []byte, baseType byte, size uint64) []byte {
	switch baseType {
	case Type1Byte:
		return append(buf, byte(size))
	case Type2Bytes:
		return binary.LittleEndian.AppendUint16(buf, uint16(size))
	case Type4Bytes:
		return binary.LittleEndian.AppendUint32(buf, uint32(size))
	default:
		return binary.LittleEndian.AppendUint64(buf, size)
	}
}

// newPutOp encrypts and compresses a key/value pair as configured
func (s *SKV) newPutOp(key, data []byte) (putOp, error) {
	encryptedKey, err := s.encryptor.encryptKey(key)
	if err != nil {
		return putOp{}, fmt.Errorf("key encryption error: %w", err)
	}
	encryptedData, err := s.encryptor.encryptValue(key, data)
	if err != nil {
		return putOp{}, fmt.Errorf("data encryption error: %w", err)
	}
	record, err := s.encodeRecord(encryptedKey, encryptedData)
	if err != nil {
		return putOp{}, err
	}
	return putOp{key: string(key), record: record, data: data}, nil
}

// encodeRecord builds a record from a key and data that are already encrypted
func (s *SKV) encodeRecord(key, data []byte) (*encodedRecord, error) {
	if len(key) > 255 {
		return nil, fmt.Errorf("encrypted key too long (max 255 bytes, got %d)", len(key))
	}
	payload, compression, err := compress(data, s.compressionType)
	if err != nil {
		return nil, fmt.Errorf("compression error: %w", err)
	}

	// Both the stored and the original size must fit in the size fields
	baseType := getRecordType(uint64(max(len(payload), len(data))))
	recordType := setCompressionType(baseType, compression)

	head := append([]byte{recordType, byte(len(key))}, key...)
	if compression != CompressionNone {
		head = appendSize(head, baseType, uint64(len(data)))
	}
	head = appendSize(head, baseType, uint64(len(payload)))

	return &encodedRecord{
		head:    head,
		payload: payload,
		size:    calculateRecordSize(byte(len(key)), uint64(len(payload)), recordType),
	}, nil
}

// newStreamOp builds a record whose data is read from reader while writing it
func (s *SKV) newStreamOp(key []byte, reader io.Reader, size uint64) (putOp, error) {
	if !s.isPlain() {
		// Encryption works on whole values, so the data has to be loaded
		data, err := io.ReadAll(io.LimitReader(reader, int64(size)))
		if err != nil {
			return putOp{}, fmt.Errorf("error reading data: %w", err)
		}
		if err := checkStreamLength(reader, uint64(len(data)), size); err != nil {
			return putOp{}, err
		}
		return s.newPutOp(key, data)
	}

	recordType := getRecordType(size)
	head := append([]byte{recordType, byte(len(key))}, key...)
	return putOp{
		key: string(key),
		record: &encodedRecord{
			head:   appendSize(head, recordType, size),
			reader: reader,
			size:   calculateRecordSize(byte(len(key)), size, recordType),
		},
		reload: true,
	}, nil
}

// isPlain reports whether the database has no encryption
func (s *SKV) isPlain() bool {
	_, plain := s.encryptor.(*noEncryption)
	return plain
}

// checkStreamLength verifies that a reader provided exactly the expected data
func checkStreamLength(reader io.Reader, got, expected uint64) error {
	if got < expected {
		return fmt.Errorf("reader provided less data than specified size: expected %d, got %d", expected, got)
	}
	if n, err := reader.Read(make([]byte, 1)); err == nil && n > 0 {
		return fmt.Errorf("reader provided more data than specified size: expected %d bytes", expected)
	}
	return nil
}

// writeTo writes the record followed by its CRC
func (r *encodedRecord) writeTo(w io.Writer) error {
	small := getBaseType(r.head[0]) == Type1Byte
	var hasher hash.Hash = crc32.NewIEEE()
	if small {
		hasher = newCRC16Hash()
	}

	buffered := bufio.NewWriterSize(w, int(min(r.size, ioBufferSize)))
	out := io.MultiWriter(buffered, hasher)

	if _, err := out.Write(r.head); err != nil {
		return fmt.Errorf("error writing record header: %w", err)
	}
	if r.reader == nil {
		if _, err := out.Write(r.payload); err != nil {
			return fmt.Errorf("error writing data: %w", err)
		}
	} else {
		crcSize := uint64(4)
		if small {
			crcSize = 2
		}
		dataSize := r.size - uint64(len(r.head)) - crcSize
		n, err := io.CopyN(out, r.reader, int64(dataSize))
		if err != nil && err != io.EOF {
			return fmt.Errorf("error copying data: %w", err)
		}
		if err := checkStreamLength(r.reader, uint64(n), dataSize); err != nil {
			return err
		}
	}

	var crc []byte
	if h, ok := hasher.(hash.Hash32); ok {
		crc = binary.LittleEndian.AppendUint32(nil, h.Sum32())
	} else {
		crc = binary.LittleEndian.AppendUint16(nil, hasher.(*crc16Hash).Sum16())
	}
	if _, err := buffered.Write(crc); err != nil {
		return fmt.Errorf("error writing CRC: %w", err)
	}
	if err := buffered.Flush(); err != nil {
		return fmt.Errorf("error writing record: %w", err)
	}
	return nil
}

// writePadding fills an area of the file with padding bytes
func (s *SKV) writePadding(position int64, size uint64) error {
	chunk := make([]byte, min(size, ioBufferSize))
	for i := range chunk {
		chunk[i] = PaddingByte
	}
	for size > 0 {
		n := min(size, uint64(len(chunk)))
		if _, err := s.file.WriteAt(chunk[:n], position); err != nil {
			return fmt.Errorf("error writing padding: %w", err)
		}
		position += int64(n)
		size -= n
	}
	return nil
}

// oldRecord is an active record that commit has to erase
type oldRecord struct {
	position   int64
	size       uint64
	recordType byte
}

// checkUsable returns an error if a previous failure left the file in a state
// that only the recovery done by Open can fix
func (s *SKV) checkUsable() error {
	if s.failed != nil {
		return fmt.Errorf("database must be reopened after a failed write: %w", s.failed)
	}
	return nil
}

// recordAt checks the record at the given position and returns its extent
func (s *SKV) recordAt(position int64) (oldRecord, error) {
	if _, err := s.file.Seek(position, io.SeekStart); err != nil {
		return oldRecord{}, fmt.Errorf("error seeking to record position: %w", err)
	}
	recordType, _, _, size, err := s.readRecord(false, true)
	if err != nil {
		return oldRecord{}, fmt.Errorf("error reading record: %w", err)
	}
	return oldRecord{position, size, recordType}, nil
}

// commit atomically stores the given records and deletes the given keys.
// Existing records with the same keys are replaced. Keys must not be repeated.
// Must be called with s.mu locked
func (s *SKV) commit(puts []putOp, deletes []string) error {
	if err := s.checkUsable(); err != nil {
		return err
	}
	if len(puts) == 0 && len(deletes) == 0 {
		return nil
	}

	// Find the records to erase
	keys := slices.Clone(deletes)
	for _, op := range puts {
		keys = append(keys, op.key)
	}
	var old []oldRecord
	for _, key := range keys {
		positions := s.stale[key]
		if position, exists := s.cache[key]; exists {
			positions = append(slices.Clone(positions), position)
		}
		for _, position := range positions {
			record, err := s.recordAt(position)
			if err != nil {
				return err
			}
			old = append(old, record)
		}
	}

	// Choose where to write each record
	info, err := s.file.Stat()
	if err != nil {
		return fmt.Errorf("error getting file info: %w", err)
	}
	fileSize := info.Size()
	end := fileSize
	positions := make([]int64, len(puts))
	var slots []FreeSpace // reused free spaces
	padding := make([]uint64, len(puts))
	for i, op := range puts {
		if idx := s.findBestFreeSpace(op.record.size); idx >= 0 {
			slot := s.freeSpace[idx]
			s.freeSpace = slices.Delete(s.freeSpace, idx, idx+1)
			slots = append(slots, slot)
			positions[i] = slot.position
			padding[i] = slot.size - op.record.size
		} else {
			positions[i] = end
			end += int64(op.record.size)
		}
	}

	// Write the new records
	if len(puts) > 0 {
		if err := s.wal.logRegions(fileSize, slots); err != nil {
			return s.undo(fileSize, slots, fmt.Errorf("error logging to WAL: %w", err))
		}
		for i, op := range puts {
			if _, err := s.file.Seek(positions[i], io.SeekStart); err != nil {
				return s.undo(fileSize, slots, fmt.Errorf("error seeking to record position: %w", err))
			}
			if err := op.record.writeTo(s.file); err != nil {
				return s.undo(fileSize, slots, err)
			}
			if err := s.writePadding(positions[i]+int64(op.record.size), padding[i]); err != nil {
				return s.undo(fileSize, slots, err)
			}
		}
		s.step(stepWritten)
		if err := s.file.Sync(); err != nil {
			return s.undo(fileSize, slots, fmt.Errorf("error syncing to disk: %w", err))
		}
	}

	// Erase the old ones. Erasing a single record is atomic by itself.
	erasing := len(old) > 0
	if erasing && len(puts)+len(old) > 1 {
		if err := s.wal.logErase(old); err != nil {
			return s.undo(fileSize, slots, fmt.Errorf("error logging to WAL: %w", err))
		}
	}
	if erasing {
		for _, record := range old {
			if _, err := s.file.WriteAt([]byte{record.recordType | DeletedFlag}, record.position); err != nil {
				s.failed = fmt.Errorf("error marking record as deleted: %w", err)
				return s.failed
			}
		}
		s.step(stepErased)
		if err := s.file.Sync(); err != nil {
			s.failed = fmt.Errorf("error syncing to disk: %w", err)
			return s.failed
		}
	}
	if err := s.wal.Truncate(); err != nil {
		if !erasing {
			return s.undo(fileSize, slots, err)
		}
		s.failed = err
		return err
	}

	// The operation is durable: update the in-memory state
	for _, key := range keys {
		if _, exists := s.cache[key]; exists {
			delete(s.cache, key)
			s.removeFromIndexes(key)
		}
		delete(s.stale, key)
	}
	for i, op := range puts {
		s.cache[op.key] = positions[i]
		if len(s.indexes) == 0 {
			continue
		}
		data := op.data
		if op.reload {
			if _, err := s.file.Seek(positions[i], io.SeekStart); err == nil {
				_, _, data, _, err = s.readRecord(true, false)
				if err != nil {
					s.logger.Warn("Record stored but not indexed",
						Field{Key: "key", Value: op.key},
						Field{Key: "error", Value: err.Error()})
					continue
				}
			}
		}
		s.updateIndexes([]byte(op.key), data)
	}
	for _, record := range old {
		s.release(record)
	}
	s.step(stepDone)
	return nil
}

// undo reverts the areas written by commit after an error and returns cause
func (s *SKV) undo(fileSize int64, slots []FreeSpace, cause error) error {
	// The wiped slots are not added again to the free list: they are now padding
	// of the preceding record and will be reclaimed with it
	err := s.wipeRegions(fileSize, slots)
	if err == nil {
		err = s.wal.Truncate()
	}
	if err != nil {
		s.failed = err
		return fmt.Errorf("write failed and rollback failed: %w (rollback: %v)", cause, err)
	}
	return cause
}

// wipeRegions replaces the given areas with padding and removes everything
// after fileSize
func (s *SKV) wipeRegions(fileSize int64, slots []FreeSpace) error {
	info, err := s.file.Stat()
	if err != nil {
		return fmt.Errorf("error getting file info: %w", err)
	}
	for _, slot := range slots {
		if slot.position+int64(slot.size) > info.Size() {
			return fmt.Errorf("region at %d is outside of the file", slot.position)
		}
		if err := s.writePadding(slot.position, slot.size); err != nil {
			return err
		}
	}
	if info.Size() > fileSize {
		if err := s.file.Truncate(fileSize); err != nil {
			return fmt.Errorf("error truncating file: %w", err)
		}
	}
	if err := s.file.Sync(); err != nil {
		return fmt.Errorf("error syncing to disk: %w", err)
	}
	return nil
}

// release adds an erased record, and the padding after it, to the free space
func (s *SKV) release(record oldRecord) {
	size := record.size
	if _, err := s.file.Seek(record.position+int64(size), io.SeekStart); err == nil {
		padding, err := s.skipPaddingBytes()
		if err == nil || err == io.EOF {
			size += uint64(padding)
		}
	}
	s.coalesceFreeSpaces(record.position, size)
}

// scanError is returned when a record cannot be read while scanning the file
type scanError struct {
	position int64
	err      error
}

func (e *scanError) Error() string {
	return fmt.Sprintf("error reading record metadata at position 0x%x: %v", e.position, e.err)
}

func (e *scanError) Unwrap() error { return e.err }

// scan calls fn for every record in the file, in order and including the deleted
// ones. The extent is the size of the record and the padding after it
func (s *SKV) scan(fn func(position int64, recordType byte, key []byte, extent uint64) error) error {
	if _, err := s.file.Seek(HeaderSize, io.SeekStart); err != nil {
		return fmt.Errorf("error seeking past header: %w", err)
	}
	_, paddingErr := s.skipPaddingBytes()
	for {
		if paddingErr == io.EOF {
			return nil
		}
		if paddingErr != nil {
			return paddingErr
		}
		position, err := s.file.Seek(0, io.SeekCurrent)
		if err != nil {
			return fmt.Errorf("error getting current position: %w", err)
		}
		recordType, key, _, size, err := s.readRecord(false, false)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return &scanError{position, err}
		}
		var padding int64
		padding, paddingErr = s.skipPaddingBytes()
		if len(key) == 0 {
			continue // Encryption record
		}
		if err := fn(position, recordType, key, size+uint64(padding)); err != nil {
			return err
		}
	}
}

// load builds the in-memory state of an existing file, recovering any operation
// that was interrupted by a crash
func (s *SKV) load() error {
	entries, err := s.wal.readPending()
	if err != nil {
		return fmt.Errorf("error recovering from WAL: %w", err)
	}
	if err := s.recoverRegions(entries); err != nil {
		return fmt.Errorf("error recovering from WAL: %w", err)
	}
	pending := legacyOperations(entries)

	err = s.rebuildCache()
	var scanErr *scanError
	if errors.As(err, &scanErr) && s.isTornWrite(scanErr.position, pending) {
		s.logger.Warn("Discarding record left incomplete by a crash",
			Field{Key: "position", Value: scanErr.position})
		if err := s.file.Truncate(scanErr.position); err != nil {
			return fmt.Errorf("error discarding incomplete record: %w", err)
		}
		err = s.rebuildCache()
	}
	if err != nil {
		return fmt.Errorf("error building cache: %w", err)
	}

	if err := s.replayLegacy(pending); err != nil {
		return fmt.Errorf("error recovering from WAL: %w", err)
	}
	return s.wal.Truncate()
}

// recoverRegions completes or reverts an operation interrupted by a crash
func (s *SKV) recoverRegions(entries []*WALEntry) error {
	var regions, erase *WALEntry
	for _, entry := range entries {
		switch entry.OpType {
		case walOpRegions:
			regions, erase = entry, nil
		case walOpErase:
			erase = entry
		}
	}

	switch {
	case erase != nil: // Committed: erase the old records
		for data := erase.Data; len(data) >= 8; data = data[8:] {
			position := int64(binary.LittleEndian.Uint64(data))
			recordType := make([]byte, 1)
			if _, err := s.file.ReadAt(recordType, position); err != nil {
				return fmt.Errorf("error reading record type: %w", err)
			}
			if _, err := s.file.WriteAt([]byte{recordType[0] | DeletedFlag}, position); err != nil {
				return fmt.Errorf("error marking record as deleted: %w", err)
			}
		}
		return s.file.Sync()

	case regions != nil && len(regions.Data) >= 8: // Not committed: remove what was written
		var slots []FreeSpace
		for data := regions.Data[8:]; len(data) >= 16; data = data[16:] {
			slots = append(slots, FreeSpace{
				position: int64(binary.LittleEndian.Uint64(data)),
				size:     binary.LittleEndian.Uint64(data[8:]),
			})
		}
		return s.wipeRegions(int64(binary.LittleEndian.Uint64(regions.Data)), slots)
	}
	return nil
}

// legacyOperation is the outcome for a key of the operations logged by versions
// up to v0.8.0, which stored keys and values in the WAL
type legacyOperation struct {
	entry   *WALEntry
	applied bool // the data file already had the change (committed transaction)
}

// legacyOperations returns the last pending operation of each key
func legacyOperations(entries []*WALEntry) map[string]legacyOperation {
	pending := make(map[string]legacyOperation)
	var tx []*WALEntry
	inTx := false
	for _, entry := range entries {
		switch entry.OpType {
		case WALOpBeginTx:
			tx, inTx = nil, true
		case WALOpCommitTx:
			for _, op := range tx {
				pending[string(op.Key)] = legacyOperation{op, true}
			}
			tx, inTx = nil, false
		case WALOpRollbackTx:
			tx, inTx = nil, false
		case WALOpPut, WALOpDelete:
			if inTx {
				tx = append(tx, entry)
			} else {
				pending[string(entry.Key)] = legacyOperation{entry, false}
			}
		case WALOpCommit:
			return pending
		}
	}
	return pending
}

// isTornWrite reports whether the unreadable data at the end of the file can be
// the incomplete record of a pending operation. It is deliberately strict:
// anything longer is corruption and must not be discarded.
func (s *SKV) isTornWrite(position int64, pending map[string]legacyOperation) bool {
	info, err := s.file.Stat()
	if err != nil {
		return false
	}
	for _, op := range pending {
		if op.entry.OpType != WALOpPut || op.applied {
			continue
		}
		put, err := s.newPutOp(op.entry.Key, op.entry.Data)
		if err == nil && uint64(info.Size()-position) <= put.record.size {
			return true
		}
	}
	return false
}

// replayLegacy applies the operations left in the WAL by versions up to v0.8.0
func (s *SKV) replayLegacy(pending map[string]legacyOperation) error {
	var puts []putOp
	var deletes []string
	for key, op := range pending {
		_, exists := s.cache[key]
		ambiguous := len(s.stale[key]) > 0
		if op.entry.OpType == WALOpDelete {
			if exists && (!op.applied || ambiguous) {
				deletes = append(deletes, key)
			}
			continue
		}
		// The file already has the changes of a committed transaction, and maybe
		// newer ones. The WAL is only needed if it is not clear which is the value.
		if op.applied && exists && !ambiguous {
			continue
		}
		if len(key) == 0 || len(key) > 255 {
			continue
		}
		put, err := s.newPutOp(op.entry.Key, op.entry.Data)
		if err != nil {
			// The original operation failed for the same reason
			s.logger.Warn("WAL recovery: skipping invalid operation",
				Field{Key: "error", Value: err.Error()})
			continue
		}
		puts = append(puts, put)
	}
	return s.commit(puts, deletes)
}

// KeyVersion is one of the values that a file contains for a key
type KeyVersion struct {
	Position int64  // Position of the record in the file
	Value    []byte // Decrypted and decompressed value
	Current  bool   // Whether this is the value that the database returns
}

// KeyAudit describes a key whose value was affected by the bugs fixed in v0.8.1
type KeyAudit struct {
	Key      []byte
	Versions []KeyVersion // In file order
	// Hidden is true if v0.8.0 and earlier would not find the key after
	// reopening the file, because a deleted record follows the active one
	Hidden bool
}

// AuditFile looks for keys that v0.8.0 and earlier could lose, or for which the
// file has more than one active value. It only reads the file. The database
// must not be open.
//
// Run it before modifying the file with v0.8.1: from this version on, a deleted
// record after the active one is normal, and Hidden has no meaning.
func AuditFile(name string, opts *Options) ([]KeyAudit, error) {
	if opts == nil {
		opts = DefaultOptions()
	}
	file, err := os.Open(withExtension(name))
	if err != nil {
		return nil, fmt.Errorf("error opening file: %w", err)
	}
	defer file.Close()

	s := &SKV{file: file, logger: NullLogger(), readOnly: true}
	if err := s.verifyHeader(); err != nil {
		return nil, err
	}
	if err := s.setupEncryption(opts); err != nil {
		return nil, err
	}

	active := make(map[string][]int64)
	hidden := make(map[string]bool)
	err = s.scan(func(position int64, recordType byte, key []byte, _ uint64) error {
		k := string(key)
		if isDeleted(recordType) {
			hidden[k] = len(active[k]) > 0
		} else {
			active[k] = append(active[k], position)
			hidden[k] = false
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	var result []KeyAudit
	for key, positions := range active {
		if len(positions) < 2 && !hidden[key] {
			continue
		}
		audit := KeyAudit{Key: []byte(key), Hidden: hidden[key]}
		for i, position := range positions {
			if _, err := file.Seek(position, io.SeekStart); err != nil {
				return nil, fmt.Errorf("error seeking to position: %w", err)
			}
			_, _, data, _, err := s.readRecord(true, false)
			if err != nil {
				return nil, fmt.Errorf("error reading record: %w", err)
			}
			audit.Versions = append(audit.Versions, KeyVersion{position, data, i == len(positions)-1})
		}
		result = append(result, audit)
	}
	slices.SortFunc(result, func(a, b KeyAudit) int { return slices.Compare(a.Key, b.Key) })
	return result, nil
}
