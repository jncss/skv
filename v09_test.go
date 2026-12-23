package skv

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// init runs before TestMain
func init() {
	// Used by TestLock to open a database from another process
	if path := os.Getenv("SKV_TEST_OPEN"); path != "" {
		if _, err := Open(path); errors.Is(err, ErrLocked) {
			os.Exit(42)
		}
		os.Exit(0)
	}
	kdfIterations = 10 // Too weak for real use, but fast
}

func TestEncryptionPasswordCheck(t *testing.T) {
	for _, encType := range []EncryptionType{EncryptionAES, EncryptionSimpleCipher} {
		t.Run(encType.String(), func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "db.skv")
			opts := &Options{Encryption: encType, EncryptionPassword: "right"}
			db := mustOpen(t, path, opts)
			db = reopen(t, db, opts) // Also without records
			must(t, db.PutString("k", "v"))
			must(t, db.Compact())
			must(t, db.Clear())
			must(t, db.PutString("k", "v"))
			must(t, db.Close())

			before, _ := os.ReadFile(path)
			if _, err := OpenWithOptions(path, &Options{Encryption: encType, EncryptionPassword: "wrong"}); !errors.Is(err, ErrWrongPassword) {
				t.Errorf("wrong password: %v", err)
			}
			if _, err := Open(path); !errors.Is(err, ErrEncrypted) {
				t.Errorf("no password: %v", err)
			}
			if _, err := AuditFile(path, &Options{Encryption: encType, EncryptionPassword: "wrong"}); !errors.Is(err, ErrWrongPassword) {
				t.Errorf("audit: %v", err)
			}
			if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
				t.Error("the file was modified")
			}
			db = mustOpen(t, path, opts)
			wantValue(t, db, "k", "v")
			if stats, err := db.Verify(); err != nil || stats.TotalRecords != 1 || db.Count() != 1 {
				t.Errorf("Verify: %+v, %v", stats, err)
			}
		})
	}
}

func TestEncryptionAuthenticated(t *testing.T) {
	key := bytes.Repeat([]byte{1}, 32)
	enc, err := newCipher(EncryptionAES, key, "")
	must(t, err)
	value, err := enc.encryptValue([]byte("a"), []byte("secret"))
	must(t, err)
	if got, err := enc.decryptValue([]byte("a"), value); err != nil || string(got) != "secret" {
		t.Errorf("got %q, %v", got, err)
	}
	if _, err := enc.decryptValue([]byte("b"), value); err == nil {
		t.Error("a value was accepted for another key")
	}
	if _, err := enc.decryptKey(value); err == nil {
		t.Error("a value was accepted as a key")
	}
	value[len(value)/2] ^= 1
	if _, err := enc.decryptValue([]byte("a"), value); err == nil {
		t.Error("a modified value was accepted")
	}
}

// The files in testdata were created with v0.8.0
func TestLegacyEncryption(t *testing.T) {
	for _, encType := range []EncryptionType{EncryptionAES, EncryptionSimpleCipher} {
		t.Run(encType.String(), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			fixture := "testdata/v0.8.0-" + encType.String()
			content, err := os.ReadFile(fixture + ".skv")
			must(t, err)
			path := filepath.Join(dir, "legacy.skv")
			must(t, os.WriteFile(path, content, 0644))
			check := func(db *SKV) {
				t.Helper()
				if db.Count() != 5 {
					t.Errorf("%d keys", db.Count())
				}
				for i := 0; i < 5; i++ {
					wantValue(t, db, fmt.Sprint("key", i), fmt.Sprint("value", i))
				}
			}

			opts := &Options{Encryption: encType, EncryptionPassword: "legacy"}
			db := mustOpen(t, path, opts)
			check(db)
			must(t, db.UpdateString("key0", "x"))
			must(t, db.UpdateString("key0", "value0"))
			must(t, db.Compact())
			db = reopen(t, db, opts)
			check(db)

			newOpts := &Options{Encryption: EncryptionAES, EncryptionPassword: "new"}
			copied := filepath.Join(dir, "copy.skv")
			must(t, db.CopyTo(copied, newOpts))
			check(mustOpen(t, copied, newOpts))
			if db.CopyTo(copied, newOpts) == nil {
				t.Error("CopyTo replaced an existing file")
			}

			restored := mustOpen(t, filepath.Join(dir, "restored.skv"), opts)
			must(t, restored.Restore(fixture+".json"))
			check(restored)
		})
	}
}

func TestRestoreIntoOtherDatabases(t *testing.T) {
	dir := t.TempDir()
	db := mustOpen(t, filepath.Join(dir, "a.skv"), aesOptions())
	must(t, db.PutString("k", "v"))
	backup := filepath.Join(dir, "b.json")
	must(t, db.Backup(backup))

	other := mustOpen(t, filepath.Join(dir, "b.skv"), aesOptions()) // Different salt
	must(t, other.Restore(backup))
	other = reopen(t, other, aesOptions())
	wantValue(t, other, "k", "v")

	plain := mustOpen(t, filepath.Join(dir, "c.skv"), nil)
	if err := plain.Restore(backup); !errors.Is(err, ErrEncrypted) {
		t.Errorf("plain database: %v", err)
	}
}

func TestNewerVersionIsRejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.skv")
	must(t, os.WriteFile(path, []byte{'S', 'K', 'V', VersionMajor, VersionMinor + 1, 0}, 0644))
	if _, err := Open(path); err == nil {
		t.Error("expected an error")
	}
}

func TestLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.skv")
	db := mustOpen(t, path, nil)
	must(t, db.PutString("k", "v"))
	check := func() {
		t.Helper()
		if _, err := Open(path); !errors.Is(err, ErrLocked) {
			t.Errorf("same process: %v", err)
		}
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), "SKV_TEST_OPEN="+path)
		err := cmd.Run()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 42 {
			t.Errorf("other process: %v", err)
		}
	}
	check()
	must(t, db.Compact())
	check()
	db = reopen(t, db, nil)
	wantValue(t, db, "k", "v")
}

// TestLockContention opens and closes the same database from many goroutines:
// no update can be lost
func TestLockContention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.skv")
	const workers, rounds = 4, 10
	done := make(chan error)
	for w := 0; w < workers; w++ {
		go func() {
			for i := 0; i < rounds; {
				db, err := Open(path)
				if errors.Is(err, ErrLocked) {
					continue
				}
				if err == nil {
					err = db.PutString(fmt.Sprintf("%d-%d", w, i), "v")
				}
				if err == nil && i%3 == 0 {
					err = db.Compact()
				}
				if err == nil {
					err = db.Close()
				}
				if err != nil {
					done <- err
					return
				}
				i++
			}
			done <- nil
		}()
	}
	for w := 0; w < workers; w++ {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if db := mustOpen(t, path, nil); db.Count() != workers*rounds {
		t.Errorf("%d keys, expected %d", db.Count(), workers*rounds)
	}
}

func TestRecoverFile(t *testing.T) {
	for name, opts := range modelOptions() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "db.skv")
			db := mustOpen(t, path, opts)
			for i := 0; i < 20; i++ {
				must(t, db.PutString(fmt.Sprint(i), strings.Repeat(fmt.Sprint(i), 100)))
			}
			must(t, db.DeleteString("5"))
			damaged := db.cache["10"]
			must(t, db.Close())

			content, _ := os.ReadFile(path)
			copy(content[damaged+1:], bytes.Repeat([]byte{0xEE}, 8))
			content[HeaderSize+20] ^= 0xFF // First encryption record, or the first key
			must(t, os.WriteFile(path, content, 0644))
			if _, err := OpenWithOptions(path, opts); err == nil {
				t.Fatal("the damaged file was accepted")
			}

			recovered := filepath.Join(dir, "recovered.skv")
			stats, err := RecoverFile(path, recovered)
			must(t, err)
			want := 18
			if opts == nil || opts.Encryption == EncryptionNone {
				want = 17
			}
			db = mustOpen(t, recovered, opts)
			if stats.Records != want || db.Count() != want || stats.SkippedBytes == 0 {
				t.Errorf("stats %+v, %d keys, expected %d", stats, db.Count(), want)
			}
			wantMissing(t, db, "5")
			wantValue(t, db, "19", strings.Repeat("19", 100))
			if _, err := RecoverFile(path, recovered); err == nil {
				t.Error("RecoverFile replaced an existing file")
			}
		})
	}
}

func TestCursorFixes(t *testing.T) {
	db := mustOpen(t, filepath.Join(t.TempDir(), "db.skv"), nil)
	must(t, db.CreateIndex("i", valueIndex))
	for key, value := range map[string]string{
		"user:1": "c", "user:2": "b", "user;": "a", "user:\xff": "user:x", "zzz": "user;", "\xff\xff": "d",
	} {
		must(t, db.PutString(key, value))
	}

	for _, reverse := range []bool{false, true} {
		if keys := db.PrefixCursorString("user:", reverse).KeysString(); fmt.Sprintf("%q", keys) != `["user:1" "user:2" "user:\xff"]` {
			t.Errorf("prefix: %q", keys)
		}
	}
	if n := db.PrefixCursorString("\xff", false).Count(); n != 1 {
		t.Errorf("prefix 0xff: %d", n)
	}
	if n := db.PrefixCursorString("", false).Count(); n != 6 {
		t.Errorf("empty prefix: %d", n)
	}
	c, err := db.PrefixIndexCursorString("i", "user:", false)
	must(t, err)
	if keys := c.KeysString(); fmt.Sprintf("%q", keys) != `["user:\xff"]` {
		t.Errorf("index prefix: %q", keys)
	}

	c, err = db.AllIndexCursor("i", false)
	must(t, err)
	must(t, c.SeekString("b"))
	if key, value, err := c.NextString(); err != nil || key != "user:2" || value != "b" {
		t.Errorf("index seek: %q %q %v", key, value, err)
	}
	if value, err := c.ValueString(); err != nil || value != "b" {
		t.Errorf("index value: %q %v", value, err)
	}

	c = db.AllCursor(true)
	for i := 0; i < 6; i++ {
		if _, _, err := c.Next(); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		if key, _, err := c.Next(); err == nil {
			t.Errorf("reverse cursor started again at %q", key)
		}
	}
}
