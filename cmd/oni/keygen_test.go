package main

import (
	"os"
	"strings"
	"testing"

	"github.com/onipixel/oniworks/framework/secrets"
)

func TestKeyGenerateRefusesExistingKeyWithoutForce(t *testing.T) {
	t.Chdir(t.TempDir())
	run := func(args ...string) error {
		rootCmd.SetArgs(append([]string{"key:generate"}, args...))
		return rootCmd.Execute()
	}
	t.Cleanup(func() { _ = keyGenerateCmd.Flags().Set("force", "false") })

	if err := run(); err == nil {
		t.Fatal("missing .env must be an error")
	}

	const env = "APP_NAME=x\nAPP_KEY=existing\n"
	os.WriteFile(".env", []byte(env), 0o600)
	if err := run(); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("existing APP_KEY must be refused without --force, got %v", err)
	}
	if b, _ := os.ReadFile(".env"); string(b) != env {
		t.Fatalf(".env changed on refusal: %q", b)
	}

	if err := run("--force"); err != nil {
		t.Fatalf("--force: %v", err)
	}
	b, _ := os.ReadFile(".env")
	key := strings.TrimSpace(strings.SplitAfter(string(b), "APP_KEY=")[1])
	if _, err := secrets.ParseKey(key); err != nil || !strings.HasPrefix(key, "base64:") {
		t.Fatalf("generated key %q not a secrets key: %v", key, err)
	}

	// An empty APP_KEY (fresh .env) is filled without --force.
	_ = keyGenerateCmd.Flags().Set("force", "false")
	os.WriteFile(".env", []byte("APP_KEY=\n"), 0o600)
	if err := run(); err != nil {
		t.Fatalf("empty APP_KEY should be set without --force: %v", err)
	}
}
