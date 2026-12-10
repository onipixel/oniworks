package config

import (
	"bufio"
	"fmt"
	"os"
	"strings"
)

// LoadEnv parses a .env file and sets each key=value pair as an environment variable.
// Existing OS env variables are NOT overwritten (use LoadEnvOverride for that).
func LoadEnv(path string) error {
	return parseEnvFile(path, false)
}

// LoadEnvOverride parses a .env file and overwrites existing OS env variables.
func LoadEnvOverride(path string) error {
	return parseEnvFile(path, true)
}

func parseEnvFile(path string, override bool) error {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // silently skip missing .env
		}
		return fmt.Errorf("config: cannot open %q: %w", path, err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, err := parseLine(line)
		if err != nil {
			return fmt.Errorf("config: .env line %d: %w", lineNum, err)
		}
		if key == "" {
			continue
		}
		if _, exists := os.LookupEnv(key); exists && !override {
			continue
		}
		if err := os.Setenv(key, value); err != nil {
			return fmt.Errorf("config: cannot set env %q: %w", key, err)
		}
	}
	return scanner.Err()
}

func parseLine(line string) (key, value string, err error) {
	// Strip optional "export " prefix
	line = strings.TrimPrefix(line, "export ")
	idx := strings.IndexByte(line, '=')
	if idx < 0 {
		return "", "", fmt.Errorf("invalid line %q: missing '='", line)
	}
	key = strings.TrimSpace(line[:idx])
	raw := line[idx+1:]
	value = strings.TrimSpace(raw)

	// Quoted: the value runs to the matching closing quote ('#' inside is
	// literal); anything after it, such as an inline comment, is ignored.
	if len(value) > 0 && (value[0] == '"' || value[0] == '\'') {
		quote := value[0]
		for i := 1; i < len(value); i++ {
			if quote == '"' && value[i] == '\\' {
				i++ // skip the escaped character
				continue
			}
			if value[i] != quote {
				continue
			}
			value = value[1:i]
			// Escape processing applies ONLY to double-quoted values. Single-quoted
			// values are literal (a backslash-n stays two characters).
			if quote == '"' {
				value = strings.ReplaceAll(value, `\n`, "\n")
				value = strings.ReplaceAll(value, `\t`, "\t")
			}
			return key, value, nil
		}
		// No closing quote: fall through and treat the value as unquoted.
	}

	// Unquoted: '#' starts a comment only after whitespace, so
	// DB_PASSWORD=Sup3r#Secret keeps its '#'.
	for i := 1; i < len(raw); i++ {
		if raw[i] == '#' && (raw[i-1] == ' ' || raw[i-1] == '\t') {
			raw = raw[:i]
			break
		}
	}
	return key, strings.TrimSpace(raw), nil
}
