package skv

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Regression tests for the data loss bugs fixed in v0.8.1

func mustOpen(t *testing.T, path string, opts *Options) *SKV {
	t.Helper()
	db, err := OpenWithOptions(path, opts)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() }) // Windows cannot remove open files
	return db
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func reopen(t *testing.T, db *SKV, opts *Options) *SKV {
	t.Helper()
	must(t, db.Close())
	return mustOpen(t, db.filePath, opts)
}

func wantValue(t *testing.T, db *SKV, key, want string) {
	t.Helper()
	if got, err := db.GetString(key); err != nil || got != want {
		t.Errorf("%s: want %.30q, got %.30q (err %v)", key, want, got, err)
	}
}

func wantMissing(t *testing.T, db *SKV, key string) {
	t.Helper()
	if got, err := db.GetString(key); !errors.Is(err, ErrKeyNotFound) {
		t.Errorf("%s should not exist, got %.30q (err %v)", key, got, err)
	}
}

func aesOptions() *Options {
	opts := DefaultOptions()
	opts.Encryption = EncryptionAES
	opts.EncryptionPassword = "secret"
	return opts
}

func valueIndex(data []byte) []byte { return data }

func TestDurabilityRegressions(t *testing.T) {
	run := func(name string, fn func(t *testing.T, path string)) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fn(t, filepath.Join(t.TempDir(), "db.skv"))
		})
	}
	rep := strings.Repeat

	run("update into earlier free slot survives reopen", func(t *testing.T, path string) {
		db := mustOpen(t, path, nil)
		must(t, db.PutString("x", rep("x", 50)))
		must(t, db.PutString("y", "y"))
		must(t, db.PutString("k", rep("k", 100)))
		must(t, db.PutString("z", "z"))
		must(t, db.DeleteString("x"))
		must(t, db.UpdateString("k", rep("n", 40)))
		db = reopen(t, db, nil)
		wantValue(t, db, "k", rep("n", 40))
	})

	run("failed stream does not damage other records", func(t *testing.T, path string) {
		db := mustOpen(t, path, nil)
		for _, key := range []string{"a", "b", "c", "d"} {
			must(t, db.PutString(key, rep(key, 100)))
		}
		must(t, db.DeleteString("b")) // The stream will be written to this slot
		wantValue(t, db, "a", rep("a", 100))
		for _, size := range []int64{90, 1000} {
			if db.PutStream([]byte("s"), strings.NewReader("short"), size) == nil {
				t.Fatal("expected an error")
			}
			if db.UpdateStream([]byte("d"), strings.NewReader("short"), size) == nil {
				t.Fatal("expected an error")
			}
		}
		for i := 0; i < 2; i++ {
			for _, key := range []string{"a", "c", "d"} {
				wantValue(t, db, key, rep(key, 100))
			}
			wantMissing(t, db, "s")
			must(t, db.DeleteString("a")) // Its padding includes the wiped slot
			must(t, db.PutString("a", rep("a", 100)))
			db = reopen(t, db, nil)
		}
	})

	run("transaction update replaces the old record", func(t *testing.T, path string) {
		db := mustOpen(t, path, nil)
		must(t, db.PutString("x", rep("x", 50)))
		must(t, db.PutString("k", "old"))
		must(t, db.PutString("z", "z"))
		must(t, db.DeleteString("x"))
		tx := db.Begin()
		must(t, tx.UpdateString("k", "new"))
		must(t, tx.Commit())
		db = reopen(t, db, nil)
		wantValue(t, db, "k", "new")
		must(t, db.DeleteString("k"))
		db = reopen(t, db, nil)
		wantMissing(t, db, "k")
	})

	run("transaction leaves nothing to replay", func(t *testing.T, path string) {
		db := mustOpen(t, path, aesOptions())
		tx := db.Begin()
		must(t, tx.PutString("k", "TOPSECRET"))
		must(t, tx.Commit())
		if size, _ := db.wal.Size(); size != WALHeaderSize {
			t.Errorf("WAL has %d bytes", size)
		}
		must(t, db.UpdateStream([]byte("k"), strings.NewReader("v2"), 2))
		db = reopen(t, db, aesOptions())
		wantValue(t, db, "k", "v2")
	})

	run("failed transaction changes nothing", func(t *testing.T, path string) {
		db := mustOpen(t, path, aesOptions())
		must(t, db.PutString("a", "a"))
		tx := db.Begin()
		must(t, tx.DeleteString("a"))
		must(t, tx.PutString(rep("q", 250), "v")) // Too long once encrypted
		if tx.Commit() == nil {
			t.Fatal("expected an error")
		}
		wantValue(t, db, "a", "a")
		db = reopen(t, db, aesOptions())
		wantValue(t, db, "a", "a")
	})

	run("restore over existing keys", func(t *testing.T, path string) {
		db := mustOpen(t, path, nil)
		must(t, db.PutString("k", "v"))
		must(t, db.Backup(path+".json"))
		must(t, db.Restore(path+".json"))
		must(t, db.DeleteString("k"))
		db = reopen(t, db, nil)
		wantMissing(t, db, "k")
	})

	run("backup of binary keys", func(t *testing.T, path string) {
		db := mustOpen(t, path, nil)
		must(t, db.PutString("\xff\xfe", "v"))
		must(t, db.PutString("text", "t"))
		must(t, db.Backup(path+".json"))
		other := mustOpen(t, path+"2", nil)
		must(t, other.Restore(path+".json"))
		wantValue(t, other, "\xff\xfe", "v")
		wantValue(t, other, "text", "t")
	})

	run("concurrent readers", func(t *testing.T, path string) {
		db := mustOpen(t, path, nil)
		must(t, db.CreateIndex("i", valueIndex))
		for i := 0; i < 20; i++ {
			must(t, db.PutString(fmt.Sprint(i), rep("v", 100+i)))
		}
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 10; j++ {
					if err := db.Backup(fmt.Sprintf("%s.%d", path, i)); err != nil {
						t.Error(err)
					}
					if err := db.RebuildIndex("i"); err != nil {
						t.Error(err)
					}
				}
			}()
		}
		wg.Wait()
		if n := db.IndexSize("i"); n != 20 {
			t.Errorf("index has %d entries", n)
		}
	})

	run("batch is atomic and indexed", func(t *testing.T, path string) {
		db := mustOpen(t, path, nil)
		must(t, db.CreateIndex("i", valueIndex))
		items := map[string][]byte{"": nil}
		for i := 0; i < 20; i++ {
			items[fmt.Sprint(i)] = nil
		}
		if db.PutBatch(items) == nil || db.Count() != 0 {
			t.Errorf("batch stored %d keys", db.Count())
		}
		must(t, db.PutBatchString(map[string]string{"k": "v"}))
		if !db.HasIndexString("i", "v") {
			t.Error("batch did not update the index")
		}
	})

	run("encrypted data stays encrypted and readable", func(t *testing.T, path string) {
		db := mustOpen(t, path, aesOptions())
		must(t, db.PutString("k", "TOPSECRET1"))
		must(t, db.PutStream([]byte("s"), strings.NewReader("TOPSECRET2"), 10))
		must(t, db.Compact())
		content, err := os.ReadFile(path)
		must(t, err)
		if bytes.Contains(content, []byte("TOPSECRET")) {
			t.Error("plain text found in the file")
		}
		db = reopen(t, db, aesOptions())
		wantValue(t, db, "k", "TOPSECRET1")
		var out bytes.Buffer
		if _, err := db.GetStream([]byte("s"), &out); err != nil || out.String() != "TOPSECRET2" {
			t.Errorf("GetStream: %q, %v", out.String(), err)
		}
	})

	run("opening a plain file as encrypted is an error", func(t *testing.T, path string) {
		db := mustOpen(t, path, nil)
		must(t, db.PutString("k", "v"))
		must(t, db.Close())
		if _, err := OpenWithOptions(path, aesOptions()); err == nil {
			t.Error("expected an error")
		}
	})
}

// TestLegacyFiles checks the recovery of files left by v0.8.0 and earlier
func TestLegacyFiles(t *testing.T) {
	run := func(name string, fn func(t *testing.T, path string, db *SKV)) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "db.skv")
			fn(t, path, mustOpen(t, path, nil))
		})
	}
	crash := func(db *SKV) {
		db.file.Close()
		db.wal.file.Close()
	}
	appendRecord := func(t *testing.T, db *SKV, key, value string, deleted bool) {
		op, err := db.newPutOp([]byte(key), []byte(value))
		must(t, err)
		var buf bytes.Buffer
		must(t, op.record.writeTo(&buf))
		if deleted {
			buf.Bytes()[0] |= DeletedFlag
		}
		info, err := db.file.Stat()
		must(t, err)
		_, err = db.file.WriteAt(buf.Bytes(), info.Size())
		must(t, err)
	}

	run("torn append", func(t *testing.T, path string, db *SKV) {
		must(t, db.PutString("a", "a"))
		must(t, db.wal.LogPut([]byte("k"), []byte("value")))
		info, _ := db.file.Stat()
		db.file.WriteAt([]byte{1, 1, 'k', 5, 'v'}, info.Size())
		crash(db)
		db = mustOpen(t, path, nil)
		wantValue(t, db, "a", "a")
		wantValue(t, db, "k", "value")
	})

	run("corruption is not mistaken for a torn append", func(t *testing.T, path string, db *SKV) {
		must(t, db.PutString("a", strings.Repeat("a", 50)))
		must(t, db.PutString("b", strings.Repeat("b", 50)))
		must(t, db.wal.LogPut([]byte("k"), []byte("v")))
		db.file.WriteAt([]byte("!"), HeaderSize+10)
		crash(db)
		before, _ := os.ReadFile(path)
		if _, err := Open(path); err == nil {
			t.Error("expected an error")
		}
		if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
			t.Error("the file was modified")
		}
	})

	run("pending delete and update", func(t *testing.T, path string, db *SKV) {
		must(t, db.PutString("d", "d"))
		must(t, db.PutString("u", "old"))
		must(t, db.wal.LogDelete([]byte("d")))
		must(t, db.wal.LogPut([]byte("u"), []byte("new")))
		crash(db)
		db = mustOpen(t, path, nil)
		wantMissing(t, db, "d")
		wantValue(t, db, "u", "new")
		must(t, db.DeleteString("u"))
		db = reopen(t, db, nil)
		wantMissing(t, db, "u")
	})

	run("committed transaction does not overwrite newer data", func(t *testing.T, path string, db *SKV) {
		must(t, db.PutString("k", "newer"))
		must(t, db.wal.LogBeginTx(1))
		must(t, db.wal.LogPut([]byte("k"), []byte("older")))
		must(t, db.wal.LogCommitTx(1))
		crash(db)
		wantValue(t, mustOpen(t, path, nil), "k", "newer")
	})

	run("hidden and duplicated keys", func(t *testing.T, path string, db *SKV) {
		appendRecord(t, db, "hidden", "value", false)
		appendRecord(t, db, "hidden", "old", true)
		appendRecord(t, db, "dup", "one", false)
		appendRecord(t, db, "dup", "two", false)
		appendRecord(t, db, "ok", "ok", false)
		crash(db)

		before, _ := os.ReadFile(path)
		audit, err := AuditFile(path, nil)
		must(t, err)
		if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
			t.Error("AuditFile modified the file")
		}
		if len(audit) != 2 ||
			string(audit[0].Key) != "dup" || audit[0].Hidden || len(audit[0].Versions) != 2 ||
			string(audit[0].Versions[0].Value) != "one" || audit[0].Versions[0].Current || !audit[0].Versions[1].Current ||
			string(audit[1].Key) != "hidden" || !audit[1].Hidden || len(audit[1].Versions) != 1 {
			t.Errorf("unexpected audit: %+v", audit)
		}

		db = mustOpen(t, path, nil)
		wantValue(t, db, "hidden", "value")
		wantValue(t, db, "dup", "two")
		must(t, db.DeleteString("dup")) // Erases both
		db = reopen(t, db, nil)
		wantMissing(t, db, "dup")
		wantValue(t, db, "ok", "ok")
	})
}

type model map[string]string

func (m model) clone() model {
	c := make(model, len(m))
	for k, v := range m {
		c[k] = v
	}
	return c
}

// check verifies the content of the database and that no space is counted twice
func (m model) check(db *SKV) error {
	if db.Count() != len(m) {
		return fmt.Errorf("%d keys, expected %d", db.Count(), len(m))
	}
	for key, want := range m {
		if got, err := db.GetString(key); err != nil || got != want {
			return fmt.Errorf("wrong value for %q (err %v)", key, err)
		}
	}
	stats, err := db.Verify()
	if err != nil {
		return err
	}
	if stats.ActiveRecords != len(m) {
		return fmt.Errorf("%d active records, expected %d", stats.ActiveRecords, len(m))
	}
	for i, a := range db.freeSpace {
		if a.position+int64(a.size) > stats.FileSize {
			return fmt.Errorf("free space outside of the file")
		}
		for _, b := range db.freeSpace[:i] {
			if a.position < b.position+int64(b.size) && b.position < a.position+int64(a.size) {
				return fmt.Errorf("overlapping free spaces")
			}
		}
	}
	return nil
}

// randomOp applies a random operation to both the database and the model
func (m model) randomOp(db *SKV, r *rand.Rand, dir string) error {
	key := func() string { return fmt.Sprintf("k%02d", r.Intn(15)) }
	value := func() string {
		v := make([]byte, r.Intn(400))
		if r.Intn(2) == 0 {
			r.Read(v)
		}
		return string(v)
	}
	k, v := key(), value()
	_, exists := m[k]
	switch n := r.Intn(10); {
	case n == 0: // Transaction
		tx := db.Begin()
		for i := 0; i < 4; i++ {
			k, v := key(), value()
			if _, exists := m[k]; !exists {
				continue
			}
			if r.Intn(3) == 0 {
				tx.DeleteString(k)
				delete(m, k)
			} else {
				tx.UpdateString(k, v)
				m[k] = v
			}
		}
		nk := fmt.Sprintf("tx%d", r.Intn(5))
		if _, exists := m[nk]; !exists {
			tx.PutString(nk, v)
			m[nk] = v
		}
		return tx.Commit()
	case n == 1: // Batch
		items := map[string]string{}
		for i := 0; i < 3; i++ {
			if k := key(); !hasKey(m, k) {
				items[k] = value()
				m[k] = items[k]
			}
		}
		return db.PutBatchString(items)
	case n == 2: // Restore of an identical backup
		name := filepath.Join(dir, "backup.json")
		if err := db.Backup(name); err != nil {
			return err
		}
		return db.Restore(name)
	case n == 3 && exists: // Failed stream
		if db.UpdateStream([]byte(k), strings.NewReader(v), int64(len(v)+50)) == nil {
			return errors.New("stream should fail")
		}
		return nil
	case n == 4:
		m[k] = v
		if exists {
			return db.UpdateStreamString(k, strings.NewReader(v), int64(len(v)))
		}
		return db.PutStreamString(k, strings.NewReader(v), int64(len(v)))
	case !exists:
		m[k] = v
		return db.PutString(k, v)
	case n < 7:
		delete(m, k)
		return db.DeleteString(k)
	default:
		m[k] = v
		return db.UpdateString(k, v)
	}
}

func hasKey(m model, key string) bool {
	_, exists := m[key]
	return exists
}

func modelOptions() map[string]*Options {
	return map[string]*Options{
		"plain":      nil,
		"snappy":     {Compression: CompressionSnappy},
		"lz4":        {Compression: CompressionLZ4},
		"aes":        aesOptions(),
		"simple":     {Encryption: EncryptionSimpleCipher, EncryptionPassword: "x"},
		"aes+snappy": {Compression: CompressionSnappy, Encryption: EncryptionAES, EncryptionPassword: "x"},
	}
}

// TestModel compares the database with a map after random operations
func TestModel(t *testing.T) {
	for name, opts := range modelOptions() {
		for seed := int64(0); seed < 4; seed++ {
			t.Run(fmt.Sprintf("%s/%d", name, seed), func(t *testing.T) {
				t.Parallel()
				r := rand.New(rand.NewSource(seed))
				dir := t.TempDir()
				db := mustOpen(t, filepath.Join(dir, "db.skv"), opts)
				m := model{}
				for i := 0; i < 200; i++ {
					if err := m.randomOp(db, r, dir); err != nil {
						t.Fatalf("operation %d: %v", i, err)
					}
					if i%10 == 0 {
						if i%50 == 0 {
							must(t, db.Compact())
						}
						if err := m.check(db); err != nil {
							t.Fatalf("operation %d: %v", i, err)
						}
						db = reopen(t, db, opts)
						if err := m.check(db); err != nil {
							t.Fatalf("operation %d, reopened: %v", i, err)
						}
					}
				}
			})
		}
	}
}

// TestCrash simulates a crash at every step of random operations, with any mix
// of old data, new data and garbage in the bytes that were not synced. After
// reopening, the operation must have been applied completely or not at all.
func TestCrash(t *testing.T) {
	for name, opts := range modelOptions() {
		for seed := int64(0); seed < 3; seed++ {
			t.Run(fmt.Sprintf("%s/%d", name, seed), func(t *testing.T) {
				t.Parallel()
				r := rand.New(rand.NewSource(seed))
				dir := t.TempDir()
				path := filepath.Join(dir, "db.skv")
				crashed := filepath.Join(dir, "crashed.skv")
				db := mustOpen(t, path, opts)

				type snapshot struct {
					step      string
					data, wal []byte
				}
				var synced []byte // Last content known to be on disk
				var snapshots []snapshot
				db.stepHook = func(step string) {
					data, _ := os.ReadFile(path)
					wal, _ := os.ReadFile(path + ".wal")
					if step != stepDone {
						mixed := bytes.Clone(data)
						for i := range mixed {
							if i < len(synced) && synced[i] == data[i] {
								continue
							}
							switch n := r.Intn(3); {
							case n == 0 && i < len(synced):
								mixed[i] = synced[i]
							case n == 1 && step == stepWritten:
								mixed[i] = byte(r.Intn(256))
							}
						}
						if step == stepWritten && len(data) > len(synced) {
							mixed = mixed[:len(synced)+r.Intn(len(data)-len(synced)+1)]
						}
						snapshots = append(snapshots, snapshot{step, mixed, wal})
					}
					snapshots = append(snapshots, snapshot{step, data, wal})
					synced = data
				}

				m := model{}
				committed := 0
				for i := 0; i < 60; i++ {
					before := m.clone()
					synced, _ = os.ReadFile(path)
					snapshots = nil
					if err := m.randomOp(db, r, dir); err != nil {
						t.Fatalf("operation %d: %v", i, err)
					}
					for _, snap := range snapshots {
						want := m
						if snap.step == stepWritten {
							want = before
						}
						must(t, os.WriteFile(crashed, snap.data, 0644))
						must(t, os.WriteFile(crashed+".wal", snap.wal, 0644))
						recovered, err := OpenWithOptions(crashed, opts)
						if err != nil {
							t.Fatalf("operation %d, crash at %s: %v", i, snap.step, err)
						}
						err = want.check(recovered)
						// A deletion of a single record has no commit step: both are valid
						if err != nil && snap.step == stepErased {
							err = before.check(recovered)
							if len(snap.wal) > WALHeaderSize {
								err = errors.New("committed operation was lost")
							}
						}
						recovered.Close()
						if err != nil {
							t.Fatalf("operation %d, crash at %s: %v", i, snap.step, err)
						}
						committed++
					}
				}
				if committed < 100 {
					t.Errorf("only %d crashes tested", committed)
				}
			})
		}
	}
}
