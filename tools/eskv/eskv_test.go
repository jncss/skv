package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jncss/skv"
)

type params map[string]string

// setup fa servir un directori buit com a directori de treball
func setup(t *testing.T) http.Handler {
	t.Helper()
	previous := baseDir
	baseDir = t.TempDir()
	t.Cleanup(func() {
		dbPool.closeAll()
		baseDir = previous
	})
	return newServer()
}

func do(h http.Handler, method, target, contentType string, body io.Reader) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://localhost:8011"+target, body)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func postForm(h http.Handler, target string, fields params) *httptest.ResponseRecorder {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for name, value := range fields {
		if name == "backup_file" {
			file, _ := form.CreateFormFile(name, "backup.json")
			io.WriteString(file, value)
			continue
		}
		form.WriteField(name, value)
	}
	form.Close()
	return do(h, "POST", target, form.FormDataContentType(), &body)
}

func postJSON(h http.Handler, target string, fields params) *httptest.ResponseRecorder {
	body, _ := json.Marshal(fields)
	return do(h, "POST", target, "application/json", bytes.NewReader(body))
}

func want(t *testing.T, rec *httptest.ResponseRecorder, status int) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status %d, want %d: %s", rec.Code, status, rec.Body)
	}
}

type parsed struct {
	Stats struct {
		Corrupted bool `json:"corrupted"`
	} `json:"stats"`
	Records []struct {
		Key      string `json:"key"`
		KeyHex   string `json:"key_hex"`
		Value    string `json:"value"`
		HexValue string `json:"hex_value"`
		IsText   bool   `json:"is_text"`
	} `json:"records"`
}

func parse(t *testing.T, h http.Handler, fields params) parsed {
	t.Helper()
	rec := postForm(h, "/api/parse", fields)
	want(t, rec, http.StatusOK)
	var result parsed
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestPasswordIsAlwaysChecked(t *testing.T) {
	h := setup(t)
	want(t, postJSON(h, "/api/create", params{"name": "e.skv", "encryption": "aes", "password": "good"}), 200)
	want(t, postForm(h, "/api/add", params{"filename": "e.skv", "key": "k", "value": "v", "encryption": "aes", "password": "good"}), 200)

	// La base de dades està oberta amb la contrasenya correcta
	want(t, postForm(h, "/api/parse", params{"file": "e.skv", "encryption": "aes", "password": "bad"}), 401)
	want(t, postForm(h, "/api/parse", params{"file": "e.skv"}), 401)
	want(t, postJSON(h, "/api/backup", params{"filename": "e.skv"}), 401)

	if got := parse(t, h, params{"file": "e.skv", "encryption": "aes", "password": "good"}); len(got.Records) != 1 {
		t.Fatalf("records: %+v", got)
	}
}

func TestEncryptedBackupAndRestore(t *testing.T) {
	h := setup(t)
	want(t, postJSON(h, "/api/create", params{"name": "e.skv", "encryption": "aes", "password": "p"}), 200)
	want(t, postForm(h, "/api/add", params{"filename": "e.skv", "key": "k", "value": "v", "encryption": "aes", "password": "p"}), 200)
	backup := postJSON(h, "/api/backup", params{"filename": "e.skv", "encryption": "aes", "password": "p"})
	want(t, backup, 200)

	want(t, postForm(h, "/api/delete", params{"filename": "e.skv", "key": "k", "encryption": "aes", "password": "p"}), 200)
	want(t, postForm(h, "/api/restore", params{"filename": "e.skv", "encryption": "aes", "password": "p", "backup_file": backup.Body.String()}), 200)
	got := parse(t, h, params{"file": "e.skv", "encryption": "aes", "password": "p"})
	if len(got.Records) != 1 || got.Records[0].Value != "v" {
		t.Fatalf("records: %+v", got)
	}
}

func TestDeleteFileClosesDatabase(t *testing.T) {
	h := setup(t)
	name := "100% a+b.skv"
	want(t, postJSON(h, "/api/create", params{"name": name}), 200)
	want(t, postForm(h, "/api/add", params{"filename": name, "key": "k", "value": "v"}), 200)
	want(t, do(h, "DELETE", "/api/files?file=100%25%20a%2Bb.skv", "", nil), 200)

	entries, _ := os.ReadDir(baseDir)
	if len(entries) != 0 {
		t.Fatalf("files left: %v", entries)
	}
	want(t, postForm(h, "/api/parse", params{"file": name}), 404)
	want(t, postJSON(h, "/api/create", params{"name": name}), 200)
	if got := parse(t, h, params{"file": name}); len(got.Records) != 0 {
		t.Fatalf("records of the deleted file: %+v", got)
	}
}

func TestMissingFileIsNotCreated(t *testing.T) {
	h := setup(t)
	want(t, postForm(h, "/api/parse", params{"file": "x.skv"}), 404)
	want(t, postForm(h, "/api/add", params{"filename": "x.skv", "key": "k", "value": "v"}), 404)
	if _, err := os.Stat(filepath.Join(baseDir, "x.skv")); err == nil {
		t.Fatal("the file was created")
	}
}

func TestSameFileWithDifferentNames(t *testing.T) {
	h := setup(t)
	want(t, postJSON(h, "/api/create", params{"name": "a.skv"}), 200)
	want(t, postForm(h, "/api/add", params{"filename": "a.skv", "key": "1", "value": ""}), 200)
	want(t, postForm(h, "/api/add", params{"filename": "./a.skv", "key": "2", "value": ""}), 200)
	want(t, postForm(h, "/api/add", params{"filename": filepath.Join(baseDir, "a.skv"), "key": "3", "value": ""}), 200)
	want(t, postForm(h, "/api/add", params{"filename": "a.skv", "key": "3", "value": ""}), 409)
}

func TestLockedIsNotCorrupted(t *testing.T) {
	h := setup(t)
	db, err := skv.Open(filepath.Join(baseDir, "a.skv"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	want(t, postForm(h, "/api/parse", params{"file": "a.skv"}), 409)
}

func TestCorruptedAndRecover(t *testing.T) {
	h := setup(t)
	want(t, postJSON(h, "/api/create", params{"name": "a.skv"}), 200)
	want(t, postForm(h, "/api/add", params{"filename": "a.skv", "key": "k1", "value": "first"}), 200)
	want(t, postForm(h, "/api/add", params{"filename": "a.skv", "key": "k2", "value": "second"}), 200)
	dbPool.closeAll()

	path := filepath.Join(baseDir, "a.skv")
	content, _ := os.ReadFile(path)
	content = bytes.Replace(content, []byte("first"), []byte("fXrst"), 1)
	if err := os.WriteFile(path, content, 0644); err != nil {
		t.Fatal(err)
	}

	if got := parse(t, h, params{"file": "a.skv"}); !got.Stats.Corrupted {
		t.Fatalf("not reported as corrupted: %+v", got)
	}
	want(t, postJSON(h, "/api/recover", params{"corrupted_file": "a.skv", "recovered_file": "r.skv"}), 200)
	got := parse(t, h, params{"file": "r.skv"})
	if len(got.Records) != 1 || got.Records[0].Key != "k2" {
		t.Fatalf("recovered: %+v", got)
	}
}

func TestExactKeysAndValues(t *testing.T) {
	h := setup(t)
	want(t, postJSON(h, "/api/create", params{"name": "a.skv"}), 200)
	want(t, postForm(h, "/api/add", params{"filename": "a.skv", "key_hex": "ff0a", "value": "00 ff\n0a", "is_hex": "true"}), 200)
	want(t, postForm(h, "/api/add", params{"filename": "a.skv", "key": "z", "value": "àèò €"}), 200)

	got := parse(t, h, params{"file": "a.skv"}).Records
	if len(got) != 2 {
		t.Fatalf("records: %+v", got)
	}
	for _, r := range got {
		switch r.KeyHex {
		case "ff0a":
			if r.IsText || r.HexValue != "00ff0a" {
				t.Errorf("binary record: %+v", r)
			}
		case "7a":
			if !r.IsText {
				t.Errorf("UTF-8 text reported as binary: %+v", r)
			}
		default:
			t.Errorf("unexpected record: %+v", r)
		}
	}
	want(t, postForm(h, "/api/delete", params{"filename": "a.skv", "key_hex": "ff0a"}), 200)
}

func TestUploadDoesNotOverwrite(t *testing.T) {
	h := setup(t)
	want(t, postJSON(h, "/api/create", params{"name": "a.skv"}), 200)
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	file, _ := form.CreateFormFile("file", "a.skv")
	io.WriteString(file, "x")
	form.Close()
	want(t, do(h, "POST", "/api/upload", form.FormDataContentType(), &body), 409)
}

func TestForeignRequestsAreRejected(t *testing.T) {
	h := setup(t)
	req := httptest.NewRequest("GET", "http://evil.example/api/files", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	want(t, rec, 403)

	req = httptest.NewRequest("POST", "http://localhost:8011/api/create", strings.NewReader(`{"name":"a.skv"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://evil.example")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	want(t, rec, 403)
}

func TestConcurrentRequests(t *testing.T) {
	h := setup(t)
	want(t, postJSON(h, "/api/create", params{"name": "a.skv"}), 200)
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Go(func() {
			rec := postForm(h, "/api/add", params{"filename": "a.skv", "key": fmt.Sprint(i), "value": "v"})
			if rec.Code != 200 {
				t.Errorf("add: %s", rec.Body)
			}
			dbPool.closeIdle(time.Now().Add(time.Hour))
		})
	}
	wg.Wait()
	if got := parse(t, h, params{"file": "a.skv"}); len(got.Records) != 50 {
		t.Fatalf("%d records", len(got.Records))
	}
}

func TestClientTracker(t *testing.T) {
	start := time.Now()
	at := func(d time.Duration) time.Time { return start.Add(d) }
	check := func(tracker *clientTracker, d time.Duration, closed bool) {
		t.Helper()
		if got := tracker.allClosed(at(d)); got != closed {
			t.Errorf("allClosed after %v: %v", d, got)
		}
	}

	// Un navegador lent ha de tenir temps d'arrencar
	tracker := newClientTracker(start)
	check(tracker, 30*time.Second, false)
	check(tracker, 61*time.Second, true)

	// Les pestanyes en segon pla poden enviar un sol senyal per minut
	tracker = newClientTracker(start)
	tracker.alive("a", at(0))
	tracker.alive("b", at(0))
	check(tracker, 70*time.Second, false)

	// Es tanca quan no en queda cap, però no si es recarrega la pàgina
	tracker.closed("a", at(80*time.Second))
	check(tracker, 90*time.Second, false)
	tracker.closed("b", at(100*time.Second))
	check(tracker, 102*time.Second, false)
	tracker.alive("c", at(103*time.Second))
	check(tracker, 110*time.Second, false)
	check(tracker, 103*time.Second+clientTimeout+time.Second, true)
}
