package algorunner

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
)

var envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// blockedDotEnvKeys lists loader/control variables that a package .env file
// must not override.
var blockedDotEnvKeys = map[string]struct{}{
	"LD_PRELOAD":                {},
	"LD_AUDIT":                  {},
	"DYLD_INSERT_LIBRARIES":     {},
	"ZHULONG_FRAME_BROKER_SOCK": {},
}

// LoadDotEnv reads key-value environment variable pairs from a .env file.
//
// A missing file is not an error (the file is optional); anything else is
// returned as-is so the caller can report a real parse failure. Symlinks and
// non-regular files are rejected, keys must match POSIX identifiers, values
// cannot contain NUL bytes, and dangerous loader/control keys are rejected.
func LoadDotEnv(filePath string) (map[string]string, error) {
	info, err := os.Lstat(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("env file %q is not a regular file", filePath)
	}

	file, err := os.Open(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	defer closeFileBestEffort(file)

	env := map[string]string{}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		key = strings.TrimSpace(key)
		if !envKeyPattern.MatchString(key) {
			return nil, fmt.Errorf("invalid env key %q in %q", key, filePath)
		}
		if _, blocked := blockedDotEnvKeys[key]; blocked {
			return nil, fmt.Errorf("forbidden env key %q in %q", key, filePath)
		}
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		if strings.ContainsRune(value, 0) {
			return nil, fmt.Errorf("env value for %q contains NUL byte in %q", key, filePath)
		}
		env[key] = value
	}
	return env, scanner.Err()
}
