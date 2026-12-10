package config

import (
	"os"
	"path/filepath"
	"testing"
)

// writeEnv writes content to a temp .env file and returns its path.
func writeEnv(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}
	return path
}

// TestParseLineQuotedHash covers item 4: a double-quoted value containing '#'
// must keep the '#'; the earlier code stripped it, turning "abc#def" into "abc".
func TestParseLineQuotedHash(t *testing.T) {
	key, val, err := parseLine(`DB_PASSWORD="abc#def"`)
	if err != nil {
		t.Fatalf("parseLine: %v", err)
	}
	if key != "DB_PASSWORD" {
		t.Fatalf("key: got %q", key)
	}
	if val != "abc#def" {
		t.Fatalf("value: got %q, want %q", val, "abc#def")
	}
}

// TestParseLineUnquotedTrailingComment covers item 4: an unquoted value with a
// trailing '#' comment must have the comment stripped.
func TestParseLineUnquotedTrailingComment(t *testing.T) {
	_, val, err := parseLine(`APP_NAME=oni # the app name`)
	if err != nil {
		t.Fatalf("parseLine: %v", err)
	}
	if val != "oni" {
		t.Fatalf("value: got %q, want %q", val, "oni")
	}
}

// TestParseLineSingleQuotedLiteral covers item 4: single-quoted values are
// literal — \n stays two characters, not a newline.
func TestParseLineSingleQuotedLiteral(t *testing.T) {
	_, val, err := parseLine(`SECRET='line\none'`)
	if err != nil {
		t.Fatalf("parseLine: %v", err)
	}
	if val != `line\none` {
		t.Fatalf("single-quoted value should be literal; got %q, want %q", val, `line\none`)
	}
}

// TestParseLineDoubleQuotedEscapes confirms escape processing still works for
// double-quoted values.
func TestParseLineDoubleQuotedEscapes(t *testing.T) {
	_, val, err := parseLine(`MSG="line\none"`)
	if err != nil {
		t.Fatalf("parseLine: %v", err)
	}
	if val != "line\none" {
		t.Fatalf("double-quoted \\n should unescape; got %q", val)
	}
}

func TestParseLineCommentsAndQuotes(t *testing.T) {
	cases := []struct{ line, want string }{
		{`DB_PASSWORD=Sup3r#Secret`, "Sup3r#Secret"},
		{`A="My App" # name`, "My App"},
		{`A='My #App' # name`, "My #App"},
		{`A=oni	# tab comment`, "oni"},
		{`A= # only a comment`, ""},
		{`A=#literal`, "#literal"},
		{`A="say \"hi\"" # c`, `say \"hi\"`},
		{`A="unterminated`, `"unterminated`},
	}
	for _, c := range cases {
		if _, got, err := parseLine(c.line); err != nil || got != c.want {
			t.Errorf("parseLine(%q) = %q, %v; want %q", c.line, got, err, c.want)
		}
	}
}

// TestLoadEnvEndToEnd exercises the whole file loader with the tricky cases.
func TestLoadEnvEndToEnd(t *testing.T) {
	path := writeEnv(t, `# comment line
DB_PASSWORD="p@ss#word"
APP_NAME=oni # inline comment
LITERAL='a\tb'
`)
	// Ensure a clean slate.
	for _, k := range []string{"DB_PASSWORD", "APP_NAME", "LITERAL"} {
		os.Unsetenv(k)
	}
	if err := LoadEnv(path); err != nil {
		t.Fatalf("LoadEnv: %v", err)
	}
	if got := os.Getenv("DB_PASSWORD"); got != "p@ss#word" {
		t.Errorf("DB_PASSWORD: got %q, want %q", got, "p@ss#word")
	}
	if got := os.Getenv("APP_NAME"); got != "oni" {
		t.Errorf("APP_NAME: got %q, want %q", got, "oni")
	}
	if got := os.Getenv("LITERAL"); got != `a\tb` {
		t.Errorf("LITERAL: got %q, want %q", got, `a\tb`)
	}
}
