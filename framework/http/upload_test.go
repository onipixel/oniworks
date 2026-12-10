package http_test

import (
	"bytes"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	onihttp "github.com/onipixel/oniworks/framework/http"
)

func uploadContext(t *testing.T, filename string, content []byte) *onihttp.Context {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(content)
	_ = mw.Close()
	req := httptest.NewRequest("POST", "/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return onihttp.NewContext(httptest.NewRecorder(), req, nil)
}

// TestParseUploadRejectsOversizedBody verifies the whole body is capped while
// parsing (not after spilling to disk) and the error is a 413.
func TestParseUploadRejectsOversizedBody(t *testing.T) {
	c := uploadContext(t, "big.bin", bytes.Repeat([]byte("x"), 3<<20))
	_, err := c.ParseUpload("file", onihttp.UploadConfig{MaxSize: 1 << 20})
	var he *onihttp.HTTPError
	if !errors.As(err, &he) || he.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("err = %v, want 413 HTTPError", err)
	}
}

// TestBindFormRejectsOversizedBody verifies bindForm caps multipart bodies at
// maxBodyBytes (32 MB) instead of spilling file parts to disk unbounded.
func TestBindFormRejectsOversizedBody(t *testing.T) {
	c := uploadContext(t, "big.bin", bytes.Repeat([]byte("x"), 33<<20))
	var dst struct{ Name string }
	var he *onihttp.HTTPError
	if err := c.Bind(&dst); !errors.As(err, &he) || he.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("err = %v, want 413 HTTPError", err)
	}
}

// TestStoreNeverOverwrites verifies two uploads with the same client filename
// land in distinct files (extension kept) and a traversal name stays in dir.
func TestStoreNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	store := func(name, content string) string {
		c := uploadContext(t, name, []byte(content))
		uf, err := c.ParseUpload("file")
		if err != nil {
			t.Fatal(err)
		}
		p, err := uf.Store(dir)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	a := store("avatar.png", "first")
	b := store("avatar.png", "second")
	if a == b || filepath.Ext(b) != ".png" {
		t.Fatalf("second upload path %q (first %q): want distinct .png", b, a)
	}
	if got, _ := os.ReadFile(a); string(got) != "first" {
		t.Fatalf("first upload overwritten: %q", got)
	}
	if p := store("../../evil.txt", "x"); filepath.Dir(p) != dir {
		t.Fatalf("traversal escaped dir: %q", p)
	}
}
