package upload_test

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"quixiot/internal/upload"
)

func put(t testing.TB, h upload.Handler, name string, body []byte) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/files/"+name, bytes.NewReader(body))
	req.SetPathValue("name", name)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload %s: status %d: %s", name, rec.Code, rec.Body.String())
	}
}

// stored lists the uploads on disk and their total size.
func stored(t testing.TB, dir string) (names []string, bytes int64) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, e.Name())
		bytes += info.Size()
	}
	return names, bytes
}

func TestStoreEvictsInUploadOrder(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir, 30)
	h := upload.Handler{Store: s}
	ten := make([]byte, 10)
	put(t, h, "a", ten)
	put(t, h, "b", ten)
	put(t, h, "c", ten)
	put(t, h, "a", ten) // replaced: now the newest, and not counted twice
	if names, _ := stored(t, dir); len(names) != 3 || s.Bytes() != 30 {
		t.Fatalf("after replacing a: files %v, %d bytes tracked; want 3 files, 30", names, s.Bytes())
	}
	put(t, h, "d", ten)
	if names, _ := stored(t, dir); fmt.Sprint(names) != "[a c d]" {
		t.Errorf("files = %v, want the oldest (b) evicted", names)
	}
	put(t, h, "e", make([]byte, 25)) // needs several evictions
	if names, _ := stored(t, dir); fmt.Sprint(names) != "[e]" || s.Bytes() != 25 {
		t.Errorf("files = %v, %d bytes tracked; want only e, 25", names, s.Bytes())
	}
}

func TestStoreSurvivesFilesRemovedByHand(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir, 20)
	h := upload.Handler{Store: s}
	ten := make([]byte, 10)
	put(t, h, "a", ten)
	put(t, h, "b", ten)
	if err := os.Remove(filepath.Join(dir, "a")); err != nil {
		t.Fatal(err)
	}
	put(t, h, "c", ten)
	if names, _ := stored(t, dir); fmt.Sprint(names) != "[b c]" || s.Bytes() != 20 {
		t.Errorf("files = %v, %d bytes tracked; want [b c], 20", names, s.Bytes())
	}
	// Even the whole directory: the next upload puts it back.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	put(t, h, "d", ten)
	if names, _ := stored(t, dir); fmt.Sprint(names) != "[d]" {
		t.Errorf("files = %v, want [d]", names)
	}
}

func TestOpenStoreTrimsAnOverfullDirectory(t *testing.T) {
	dir := t.TempDir()
	h := upload.Handler{Store: openStore(t, dir, 0)}
	for i := range 10 {
		put(t, h, fmt.Sprintf("f%d", i), make([]byte, 10))
	}
	s, evicted, err := upload.OpenStore(dir, 40)
	if err != nil {
		t.Fatal(err)
	}
	if evicted.Files != 6 || evicted.Bytes != 60 || s.Bytes() != 40 {
		t.Errorf("evicted %+v, %d bytes left; want 6 files, 60 bytes, 40 left", evicted, s.Bytes())
	}
	if _, bytes := stored(t, dir); bytes != 40 {
		t.Errorf("%d bytes on disk, want 40", bytes)
	}
}

// Concurrent uploads, with names colliding and the cap always exceeded, must
// leave the index agreeing with the disk.
func TestStoreConcurrentUploads(t *testing.T) {
	dir := t.TempDir()
	const maxBytes = 2000
	s := openStore(t, dir, maxBytes)
	h := upload.Handler{Store: s}
	var wg sync.WaitGroup
	for w := range 16 {
		wg.Go(func() {
			for i := range 40 {
				put(t, h, fmt.Sprintf("f%d", (w*7+i)%60), make([]byte, 50+(w+i)%30))
			}
		})
	}
	wg.Wait()
	if _, bytes := stored(t, dir); bytes != s.Bytes() || bytes > maxBytes || bytes < maxBytes-80 {
		t.Errorf("disk holds %d bytes, the store tracks %d, the cap is %d", bytes, s.Bytes(), maxBytes)
	}
}

// BenchmarkUploadAtCap is the fleet's steady state: a full store, where each
// upload evicts one file. Its cost must not depend on how many are stored.
func BenchmarkUploadAtCap(b *testing.B) {
	const size = 1024
	for _, files := range []int{100, 16384} {
		b.Run(fmt.Sprintf("files=%d", files), func(b *testing.B) {
			dir := b.TempDir()
			body := make([]byte, size)
			for i := range files {
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("old%05d", i)), body, 0o644); err != nil {
					b.Fatal(err)
				}
			}
			h := upload.Handler{Store: openStore(b, dir, int64(files*size))}
			b.ResetTimer()
			for i := range b.N {
				put(b, h, fmt.Sprintf("new%05d", i), body)
			}
		})
	}
}
