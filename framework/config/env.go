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
	value = strings.TrimSpace(line[idx+1:])

	// Determine whether the value is quoted (BEFORE stripping anything). A '#'
	// only starts an inline comment for UNQUOTED values; inside quotes it is
	// literal (so DB_PASSWORD="abc#def" keeps the "#def").
	quote := byte(0)
	if len(value) >= 2 {
		if (value[0] == '"' && value[len(value)-1] == '"') ||
			(value[0] == '\'' && value[len(value)-1] == '\'') {
			quote = value[0]
		}
	}

	if quote == 0 {
		// Unquoted: strip an inline comment first, then trim.
		if ci := strings.IndexByte(value, '#'); ci >= 0 {
			value = strings.TrimSpace(value[:ci])
		}
		return key, value, nil
	}

	// Quoted: strip the surrounding quotes.
	value = value[1 : len(value)-1]

	// Escape processing applies ONLY to double-quoted values. Single-quoted
	// values are literal (a backslash-n stays two characters).
	if quote == '"' {
		value = strings.ReplaceAll(value, `\n`, "\n")
		value = strings.ReplaceAll(value, `\t`, "\t")
	}

	return key, value, nil
}
