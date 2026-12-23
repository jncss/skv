package skv

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const paddedFileGap = 64 * 1024 * 1024

// createPaddedFile creates a database with a gap of 64 MB between two records:
// a small deleted record followed by padding
func createPaddedFile(tb testing.TB) string {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "padded.skv")
	db, err := Open(path)
	if err != nil {
		tb.Fatal(err)
	}
	defer db.Close()
	for _, err := range []error{
		db.PutString("first", "1"),
		db.Put([]byte("big"), make([]byte, paddedFileGap)),
		db.PutString("last", "2"),
		db.DeleteString("big"),
		db.PutString("small", "reuses the space of big"),
		db.DeleteString("small"),
	} {
		if err != nil {
			tb.Fatal(err)
		}
	}
	return path
}

// TestOpenPaddedFile fails if the padding is read byte by byte, which needs more
// than a minute. The limit is far above the normal time, a fraction of a second.
func TestOpenPaddedFile(t *testing.T) {
	const limit = 10 * time.Second
	path := createPaddedFile(t)

	start := time.Now()
	db := mustOpen(t, path, nil)
	if elapsed := time.Since(start); elapsed > limit {
		t.Fatalf("Open took %v", elapsed)
	}
	wantValue(t, db, "first", "1")
	wantValue(t, db, "last", "2")
	wantMissing(t, db, "big")
	wantMissing(t, db, "small")
	if len(db.freeSpace) != 1 || db.freeSpace[0].size < paddedFileGap {
		t.Errorf("free space: %+v", db.freeSpace)
	}
}

func BenchmarkPaddedFile(b *testing.B) {
	path := createPaddedFile(b)
	b.Run("Open", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			db, err := Open(path)
			if err != nil {
				b.Fatal(err)
			}
			db.Close()
		}
	})
	b.Run("Verify", func(b *testing.B) {
		file, err := os.Open(path)
		if err != nil {
			b.Fatal(err)
		}
		defer file.Close()
		db := &SKV{file: file, encryptor: &noEncryption{}, logger: NullLogger()} // Without the time of Open
		for i := 0; i < b.N; i++ {
			if _, err := db.Verify(); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("AuditFile", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := AuditFile(path, nil); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkOpenSmallRecords measures the most common case: no padding at all
func BenchmarkOpenSmallRecords(b *testing.B) {
	path := filepath.Join(b.TempDir(), "small.skv")
	db, err := Open(path)
	if err != nil {
		b.Fatal(err)
	}
	items := make(map[string]string)
	for i := 0; i < 20000; i++ {
		items[fmt.Sprintf("key%05d", i)] = strings.Repeat("v", i%100)
	}
	if err := db.PutBatchString(items); err != nil {
		b.Fatal(err)
	}
	db.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		db, err := Open(path)
		if err != nil {
			b.Fatal(err)
		}
		db.Close()
	}
}

// oldSkipPaddingBytes is the implementation used until v0.9.1
func oldSkipPaddingBytes(file io.ReadSeeker) (int64, error) {
	var paddingCount int64

	for {
		// Read one byte
		buf := make([]byte, 1)
		n, err := file.Read(buf)
		if err != nil {
			if err == io.EOF && paddingCount > 0 {
				return paddingCount, io.EOF
			}
			if err == io.EOF {
				return 0, io.EOF
			}
			return paddingCount, err
		}
		if n == 0 {
			break
		}

		// If it's not a padding byte, seek back and return
		if buf[0] != PaddingByte {
			if _, err := file.Seek(-1, io.SeekCurrent); err != nil {
				return paddingCount, fmt.Errorf("error seeking back: %w", err)
			}
			break
		}

		paddingCount++
	}

	return paddingCount, nil
}

// checkSkipPadding runs both implementations from the same position and
// returns the number of padding bytes. Both files must have the same content:
// the old implementation is too slow to read from disk in the tests
func checkSkipPadding(t *testing.T, file, oldFile io.ReadSeeker, start int64) int64 {
	t.Helper()
	run := func(file io.ReadSeeker, skip func() (int64, error)) (count, position int64, message string) {
		if _, err := file.Seek(start, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		count, err := skip()
		if err != nil {
			message = err.Error()
		}
		if err == io.EOF {
			message = "io.EOF" // It must not be wrapped
		}
		position, err = file.Seek(0, io.SeekCurrent)
		must(t, err)
		return count, position, message
	}
	db := &SKV{}
	count, position, err := run(file, func() (int64, error) {
		if f, ok := file.(*os.File); ok {
			db.file = f
			return db.skipPaddingBytes()
		}
		return skipPadding(file, db.paddingBuf[:])
	})
	oldCount, oldPosition, oldErr := run(oldFile, func() (int64, error) { return oldSkipPaddingBytes(oldFile) })
	if count != oldCount || position != oldPosition || err != oldErr {
		t.Fatalf("from %d: got (%d, %q) and position %d, expected (%d, %q) and position %d",
			start, count, err, position, oldCount, oldErr, oldPosition)
	}
	return count
}

func createFile(t *testing.T, content []byte) *os.File {
	t.Helper()
	path := filepath.Join(t.TempDir(), "file")
	must(t, os.WriteFile(path, content, 0644))
	file, err := os.Open(path)
	must(t, err)
	t.Cleanup(func() { file.Close() })
	return file
}

// paddingSizes returns sizes around the points where a block ends
func paddingSizes() []int {
	sizes := []int{0, 1, 2, 7, 8, 9, 100}
	end := 0
	for block := minPaddingBlock; end < 3*maxPaddingBlock; block = min(block*paddingBlockGrowth, maxPaddingBlock) {
		end += block
		for _, size := range []int{block, end} {
			sizes = append(sizes, size-1, size, size+1)
		}
	}
	slices.Sort(sizes)
	return slices.Compact(sizes)
}

func TestSkipPaddingSizes(t *testing.T) {
	for _, size := range paddingSizes() {
		padding := bytes.Repeat([]byte{PaddingByte}, size)
		for _, after := range []string{"", "x", "\x81", "x\x80\x80", strings.Repeat("x", 2*minPaddingBlock)} {
			// After something that is not padding, to start at a position other than 0
			content := slices.Concat([]byte("before"), padding, []byte(after))
			file := createFile(t, content)
			if count := checkSkipPadding(t, file, bytes.NewReader(content), 6); count != int64(size) {
				t.Errorf("%d bytes of padding: got %d", size, count)
			}
			file.Close()
		}
	}
}

// TestCountPadding has every possible byte at every position of a word
func TestCountPadding(t *testing.T) {
	for size := 0; size < 26; size++ {
		buf := bytes.Repeat([]byte{PaddingByte}, size)
		if count := countPadding(buf); count != size {
			t.Errorf("%d bytes of padding: got %d", size, count)
		}
		for i := range buf {
			for value := 0; value < 256; value++ {
				if byte(value) == PaddingByte {
					continue
				}
				buf[i] = byte(value)
				if count := countPadding(buf); count != i {
					t.Fatalf("0x%02x at %d of %d: got %d", value, i, size, count)
				}
			}
			buf[i] = PaddingByte
		}
	}
}

func TestSkipPaddingRandom(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for i := 0; i < 60; i++ {
		var content []byte
		var starts []int64
		for j := r.Intn(8); j >= 0; j-- {
			padding := r.Intn(20)
			switch r.Intn(4) {
			case 0:
				padding = r.Intn(3 * minPaddingBlock)
			case 1:
				padding = r.Intn(2 * minPaddingBlock * paddingBlockGrowth)
			}
			data := make([]byte, r.Intn(3)*r.Intn(minPaddingBlock))
			r.Read(data)
			starts = append(starts, int64(len(content)))
			content = append(content, bytes.Repeat([]byte{PaddingByte}, padding)...)
			starts = append(starts, int64(len(content)))
			content = append(content, data...)
		}
		size := int64(len(content))
		starts = append(starts, size, size+1, size+10000) // The end of the file, and after it
		for j := 0; j < 20; j++ {
			starts = append(starts, r.Int63n(size+1))
		}

		file := createFile(t, content)
		for _, start := range starts {
			checkSkipPadding(t, file, bytes.NewReader(content), start)
			// Read errors, and readers that return less than requested
			faulty := &faultyFile{Reader: bytes.NewReader(content), limit: r.Int63n(size + 1), short: r.Intn(700)}
			checkSkipPadding(t, faulty, faulty, start)
		}
		file.Close()
	}
}

// faultyFile fails when reading beyond limit, and returns at most short bytes
type faultyFile struct {
	*bytes.Reader
	limit int64
	short int
}

func (f *faultyFile) Read(buf []byte) (int, error) {
	position := f.Size() - int64(f.Len())
	if position >= f.limit && position < f.Size() {
		return 0, errors.New("disk error")
	}
	if position < f.limit {
		buf = buf[:min(int64(len(buf)), f.limit-position)]
	}
	if f.short > 0 {
		buf = buf[:min(len(buf), f.short)]
	}
	return f.Reader.Read(buf)
}

func (f *faultyFile) Seek(offset int64, whence int) (int64, error) {
	return f.Reader.Seek(offset, whence)
}

func TestSkipPaddingClosedFile(t *testing.T) {
	file := createFile(t, []byte{PaddingByte})
	file.Close()
	count, err := (&SKV{file: file}).skipPaddingBytes()
	oldCount, oldErr := oldSkipPaddingBytes(file)
	if count != oldCount || !errors.Is(err, os.ErrClosed) || err.Error() != oldErr.Error() {
		t.Errorf("got (%d, %v), expected (%d, %v)", count, err, oldCount, oldErr)
	}
}

// scanResult is what Open, Verify and AuditFile are expected to find in a file
type scanResult struct {
	cache     map[string]int64
	freeSpace []FreeSpace
	size      int64 // After Open, which removes the free space at the end
	stats     Stats
	hidden    map[string]int64 // Audited keys and their position
}

// oldScan reads a file using the old implementation
func oldScan(t *testing.T, path string, opts *Options) scanResult {
	t.Helper()
	if opts == nil {
		opts = DefaultOptions()
	}
	file, err := os.Open(path)
	must(t, err)
	defer file.Close()
	info, err := file.Stat()
	must(t, err)
	content, err := os.ReadFile(path)
	must(t, err)
	memory := bytes.NewReader(content) // The old implementation is too slow with files

	db := &SKV{file: file, logger: NullLogger(), readOnly: true}
	must(t, db.verifyHeader())
	must(t, db.setupEncryption(opts))
	position := int64(HeaderSize)

	result := scanResult{cache: map[string]int64{}, size: info.Size(), hidden: map[string]int64{}}
	result.stats.HeaderSize = HeaderSize
	free := false // The last record is deleted
	for {
		_, err := memory.Seek(position, io.SeekStart)
		must(t, err)
		padding, err := oldSkipPaddingBytes(memory)
		result.stats.PaddingBytes += padding
		if free {
			result.freeSpace[len(result.freeSpace)-1].size += uint64(padding)
		}
		if err == io.EOF {
			break
		}
		must(t, err)
		position, err = memory.Seek(0, io.SeekCurrent)
		must(t, err)
		_, err = file.Seek(position, io.SeekStart)
		must(t, err)
		recordType, key, _, size, err := db.readRecord(true, false)
		must(t, err)
		recordPosition := position
		position += int64(size)
		if len(key) == 0 {
			result.stats.HeaderSize += int64(size)
			continue
		}
		result.stats.TotalRecords++
		if !isDeleted(recordType) {
			result.stats.ActiveRecords++
			result.cache[string(key)] = recordPosition
			delete(result.hidden, string(key))
			free = false
			continue
		}
		result.stats.DeletedRecords++
		result.stats.WastedSpace += int64(size)
		if active, exists := result.cache[string(key)]; exists {
			result.hidden[string(key)] = active
		}
		if !free {
			result.freeSpace = append(result.freeSpace, FreeSpace{position: recordPosition})
		}
		result.freeSpace[len(result.freeSpace)-1].size += size
		free = true
	}
	result.stats.FileSize = info.Size()
	result.stats.DataSize = info.Size() - result.stats.HeaderSize - result.stats.PaddingBytes
	if free {
		last := len(result.freeSpace) - 1
		result.size = result.freeSpace[last].position
		result.freeSpace = result.freeSpace[:last]
	}
	return result
}

// checkScan compares AuditFile, Verify and Open with the old implementation
func checkScan(t *testing.T, path string, opts *Options) scanResult {
	t.Helper()
	want := oldScan(t, path, opts)

	audits, err := AuditFile(path, opts)
	must(t, err)
	hidden := map[string]int64{}
	for _, audit := range audits {
		if len(audit.Versions) != 1 || !audit.Hidden {
			t.Errorf("unexpected audit: %+v", audit)
		}
		hidden[string(audit.Key)] = audit.Versions[0].Position
	}
	if !maps.Equal(hidden, want.hidden) {
		t.Errorf("AuditFile: got %v, expected %v", hidden, want.hidden)
	}

	// Verify the file before Open, which can truncate it
	file, err := os.Open(path)
	must(t, err)
	defer file.Close()
	reader := &SKV{file: file, logger: NullLogger(), readOnly: true}
	if opts == nil {
		opts = DefaultOptions()
	}
	must(t, reader.setupEncryption(opts))
	stats, err := reader.Verify()
	must(t, err)
	got := *stats
	got.WastedPercent, got.Efficiency, got.AverageKeySize, got.AverageDataSize = 0, 0, 0, 0
	if got != want.stats {
		t.Errorf("Verify: got %+v, expected %+v", got, want.stats)
	}
	file.Close()

	db := mustOpen(t, path, opts)
	if !maps.Equal(db.cache, want.cache) {
		t.Errorf("cache: got %v, expected %v", db.cache, want.cache)
	}
	if !slices.Equal(db.freeSpace, want.freeSpace) {
		t.Errorf("free space: got %v, expected %v", db.freeSpace, want.freeSpace)
	}
	info, err := db.file.Stat()
	must(t, err)
	if info.Size() != want.size {
		t.Errorf("file size: got %d, expected %d", info.Size(), want.size)
	}
	must(t, db.Close())
	return want
}

// TestScanPaddingPositions has padding at the beginning, between the records
// and at the end of the file, after active and deleted records
func TestScanPaddingPositions(t *testing.T) {
	db := &SKV{encryptor: &noEncryption{}}
	record := func(key string, deleted bool) []byte {
		encoded, err := db.encodeRecord([]byte(key), []byte("value of "+key))
		must(t, err)
		var buf bytes.Buffer
		must(t, encoded.writeTo(&buf))
		if deleted {
			buf.Bytes()[0] |= DeletedFlag
		}
		return buf.Bytes()
	}
	for _, size := range paddingSizes() {
		padding := bytes.Repeat([]byte{PaddingByte}, size)
		for _, deleted := range []bool{false, true} {
			content := slices.Concat(fileHeader(nil), padding, record("a", false), padding,
				record("b", true), padding, record("c", deleted), padding)
			path := filepath.Join(t.TempDir(), "db.skv")
			must(t, os.WriteFile(path, content, 0644))
			result := checkScan(t, path, nil)
			if result.stats.PaddingBytes != int64(4*size) || result.stats.TotalRecords != 3 {
				t.Errorf("%d bytes of padding: %+v", size, result.stats)
			}
		}
	}
}

// TestScanRandomDatabases checks files with deleted and updated records
func TestScanRandomDatabases(t *testing.T) {
	for name, opts := range modelOptions() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var padding int64
			for seed := int64(100); seed < 102; seed++ {
				r := rand.New(rand.NewSource(seed))
				dir := t.TempDir()
				db := mustOpen(t, filepath.Join(dir, "db.skv"), opts)
				m := model{}
				for i := 0; i < 60; i++ {
					must(t, m.randomOp(db, r, dir))
					if i%6 == 5 {
						must(t, db.Close())
						padding += checkScan(t, db.filePath, opts).stats.PaddingBytes
						db = mustOpen(t, db.filePath, opts)
						must(t, m.check(db))
					}
				}
				if want := slices.Sorted(maps.Keys(m)); !reflect.DeepEqual(want, slices.Sorted(maps.Keys(db.cache))) {
					t.Errorf("keys: got %v, expected %v", db.cache, want)
				}
			}
			if padding == 0 {
				t.Error("the files have no padding")
			}
		})
	}
}

// oldRebuildCache is the implementation used until v0.9.2, which released the
// deleted records one by one
func (s *SKV) oldRebuildCache() error {
	s.cache = make(map[string]int64)
	s.stale = make(map[string][]int64)
	s.freeSpace = make([]FreeSpace, 0)

	var deleted []oldRecord
	if _, err := s.file.Seek(HeaderSize, io.SeekStart); err != nil {
		return fmt.Errorf("error seeking past header: %w", err)
	}
	for {
		if _, err := s.skipPaddingBytes(); err != nil {
			if err == io.EOF {
				break
			}
			return err
		}
		position, err := s.file.Seek(0, io.SeekCurrent)
		if err != nil {
			return fmt.Errorf("error getting current position: %w", err)
		}
		recordType, key, _, size, err := s.readRecord(false, false)
		if err == io.EOF {
			break
		}
		if err != nil {
			return &scanError{position, err}
		}
		if len(key) == 0 {
			continue // Encryption record
		}
		if isDeleted(recordType) {
			deleted = append(deleted, oldRecord{position, size, recordType})
			continue
		}
		keyStr := string(key)
		if previous, exists := s.cache[keyStr]; exists {
			s.stale[keyStr] = append(s.stale[keyStr], previous)
		}
		s.cache[keyStr] = position
	}
	for _, record := range deleted {
		s.release(record)
	}
	return nil
}

// TestRebuildCacheRandom compares both implementations with random sequences of
// active, deleted and encryption records, with or without padding, and files
// that end in the middle of a record or with garbage
func TestRebuildCacheRandom(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	encoder := &SKV{encryptor: &noEncryption{}}
	dir := t.TempDir()
	seen := map[string]int{}
	for i := 0; i < 1500; i++ {
		content := fileHeader(nil)
		pad := func() {
			if r.Intn(3) == 0 {
				content = append(content, bytes.Repeat([]byte{PaddingByte}, r.Intn(30)*r.Intn(40))...)
			}
		}
		pad()
		deletedPercent := r.Intn(101)
		for j := r.Intn(25); j > 0; j-- {
			key := fmt.Sprint("key", r.Intn(30))
			if r.Intn(15) == 0 {
				key = "" // Encryption record
			}
			record, err := encoder.encodeRecord([]byte(key), make([]byte, r.Intn(3)*r.Intn(300)))
			must(t, err)
			var buf bytes.Buffer
			must(t, record.writeTo(&buf))
			if r.Intn(100) < deletedPercent {
				buf.Bytes()[0] |= DeletedFlag
			}
			content = append(content, buf.Bytes()...)
			pad()
		}
		switch r.Intn(6) {
		case 0:
			content = content[:HeaderSize+r.Intn(len(content)-HeaderSize+1)]
		case 1:
			garbage := make([]byte, r.Intn(20))
			r.Read(garbage)
			content = append(content, garbage...)
		}

		type result struct {
			cache     map[string]int64
			stale     map[string][]int64
			freeSpace []FreeSpace
			content   []byte
			err       string
		}
		run := func(name string, rebuild func(*SKV) error) (res result) {
			path := filepath.Join(dir, name)
			must(t, os.WriteFile(path, content, 0644))
			file, err := os.OpenFile(path, os.O_RDWR, 0644)
			must(t, err)
			defer file.Close()
			db := &SKV{file: file, encryptor: &noEncryption{}, logger: NullLogger()}
			if err := rebuild(db); err != nil {
				res.err = err.Error() // The state is not used after an error
			} else {
				res.cache, res.stale, res.freeSpace = db.cache, db.stale, db.freeSpace
			}
			res.content, err = os.ReadFile(path)
			must(t, err)
			return res
		}
		want := run("old", (*SKV).oldRebuildCache)
		got := run("new", (*SKV).rebuildCache)
		if !reflect.DeepEqual(got, want) {
			got.content, want.content = nil, nil
			t.Fatalf("file %d:\ngot      %+v\nexpected %+v", i, got, want)
		}
		switch {
		case want.err != "":
			seen["error"]++
		case len(want.content) < len(content):
			seen["truncated"]++
		}
		if len(want.freeSpace) > 1 {
			seen["free spaces"]++
		}
		if len(want.stale) > 0 {
			seen["stale"]++
		}
	}
	for _, name := range []string{"error", "truncated", "free spaces", "stale"} {
		if seen[name] < 50 {
			t.Errorf("only %d files with %s", seen[name], name)
		}
	}
	t.Log(seen)
}

// TestScanReadError checks that a read error is not reported as a scanError,
// which Open could take for an incomplete record that has to be discarded
func TestScanReadError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.skv")
	must(t, os.WriteFile(path, append(fileHeader(nil), PaddingByte), 0644))
	file, err := os.OpenFile(path, os.O_WRONLY, 0644) // Reading fails
	must(t, err)
	defer file.Close()
	db := &SKV{file: file, encryptor: &noEncryption{}, logger: NullLogger()}
	err = db.rebuildCache()
	var scanErr *scanError
	if err == nil || errors.As(err, &scanErr) {
		t.Errorf("unexpected error: %v", err)
	}
	if oldErr := db.oldRebuildCache(); err == nil || oldErr == nil || err.Error() != oldErr.Error() {
		t.Errorf("got %v, expected %v", err, oldErr)
	}
}

// BenchmarkOpenFragmented has a deleted record between every two active ones.
// The time per record must not depend on the number of records.
func BenchmarkOpenFragmented(b *testing.B) {
	encoder := &SKV{encryptor: &noEncryption{}}
	for _, count := range []int{10000, 40000, 160000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			content := bytes.NewBuffer(fileHeader(nil))
			for i := 0; i < count; i++ {
				record, err := encoder.encodeRecord([]byte(fmt.Sprintf("key%07d", i)), make([]byte, 50))
				if err != nil {
					b.Fatal(err)
				}
				start := content.Len()
				if err := record.writeTo(content); err != nil {
					b.Fatal(err)
				}
				if i%2 == 1 {
					content.Bytes()[start] |= DeletedFlag
				}
			}
			path := filepath.Join(b.TempDir(), "fragmented.skv")
			if err := os.WriteFile(path, content.Bytes(), 0644); err != nil {
				b.Fatal(err)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				db, err := Open(path)
				if err != nil {
					b.Fatal(err)
				}
				db.Close()
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*count), "ns/record")
		})
	}
}
