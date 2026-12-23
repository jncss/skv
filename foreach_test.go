package skv

import (
	"os"
	"path/filepath"
	"testing"
)

// TestForEachExistingFile reads a database created with an earlier version
func TestForEachExistingFile(t *testing.T) {
	content, err := os.ReadFile("testdata/foreach.skv")
	if err != nil {
		t.Fatal(err)
	}
	dbFile := filepath.Join(t.TempDir(), "foreach.skv")
	if err := os.WriteFile(dbFile, content, 0644); err != nil {
		t.Fatal(err)
	}

	db, err := Open(dbFile)
	if err != nil {
		t.Fatalf("Error opening database: %v", err)
	}
	defer db.Close()

	count := 0
	err = db.ForEach(func(key []byte, value []byte) error {
		count++
		return nil
	})
	if err != nil {
		t.Fatalf("Error in ForEach: %v", err)
	}
	if count == 0 || count != db.Count() {
		t.Errorf("ForEach returned %d records, Count is %d", count, db.Count())
	}
}
