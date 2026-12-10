package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMakeStubRefusesOverwriteAndPathNames: make:* must not clobber an
// existing file and must reject names that would escape the target directory.
func TestMakeStubRefusesOverwriteAndPathNames(t *testing.T) {
	tmp := t.TempDir()
	orig, _ := os.Getwd()
	if err := os.Chdir(tmp); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(orig)

	if err := makeStub("controller", "Post"); err != nil {
		t.Fatalf("first make: %v", err)
	}
	out := filepath.Join(tmp, "app", "http", "controllers", "post_controller.go")
	if err := os.WriteFile(out, []byte("// edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := makeStub("controller", "Post"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("second make: got %v, want already-exists error", err)
	}
	if b, _ := os.ReadFile(out); string(b) != "// edited" {
		t.Fatal("existing file was overwritten")
	}

	for _, bad := range []string{"../Evil", "a/b", `a\b`, "a.b", "1Post", "", "user-profile"} {
		if err := makeStub("model", bad); err == nil || !strings.Contains(err.Error(), "invalid name") {
			t.Errorf("makeStub(%q): got %v, want invalid name error", bad, err)
		}
	}
}
