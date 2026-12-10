package storage

import (
	"strings"
	"testing"
)

// TestEscapeKey covers the URL-encoding used by S3.URL and CopySource.
func TestEscapeKey(t *testing.T) {
	cases := map[string]string{
		"plain.txt":            "plain.txt",
		"dir/file name.txt":    "dir/file%20name.txt",
		"a+b&c#d.txt":          "a%2Bb&c%23d.txt",
		"bucket/key with sp":   "bucket/key%20with%20sp",
		"nested/dir/keep.jpeg": "nested/dir/keep.jpeg",
	}
	for in, want := range cases {
		if got := escapeKey(in); got != want {
			t.Errorf("escapeKey(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestS3URLEscapesKey is the unescaped-URL regression: keys with spaces must
// produce a valid URL.
func TestS3URLEscapesKey(t *testing.T) {
	s := &S3{cfg: S3Config{Bucket: "b", Region: "us-east-1"}}
	u := s.URL("dir/my report.pdf")
	if strings.Contains(u, " ") {
		t.Fatalf("URL contains unescaped space: %q", u)
	}
	if !strings.Contains(u, "dir/my%20report.pdf") {
		t.Fatalf("URL missing escaped key: %q", u)
	}

	s.cfg.BaseURL = "https://cdn.example.com/"
	u = s.URL("/dir/my report.pdf")
	if u != "https://cdn.example.com/dir/my%20report.pdf" {
		t.Fatalf("BaseURL variant = %q", u)
	}
}

func TestS3Key(t *testing.T) {
	for in, want := range map[string]string{"a.png": "a.png", "/a.png": "a.png", "//dir/a.png": "dir/a.png", "": ""} {
		if got := s3Key(in); got != want {
			t.Errorf("s3Key(%q) = %q, want %q", in, got, want)
		}
	}
}
