package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// maxSecretFileBytes is far above any real secret. It stops a wrong path
// (a log file, a device) being read into memory.
const maxSecretFileBytes = 4096

var (
	ErrSecretSetTwice     = errors.New("set the value or the _FILE path, not both")
	ErrSecretFileEmpty    = errors.New("file is empty")
	ErrSecretFileTooLarge = fmt.Errorf("file is over %d bytes", maxSecretFileBytes)
)

// secret returns the value of name, or the contents of the file named by
// name_FILE. Compose and Render hand secrets over as files, which keeps them
// out of `docker inspect`. Setting both is refused rather than picking one,
// so a stale value can't be used without anyone noticing. Errors give the
// path but never what the file holds. Neither being set returns "" so the
// caller's own "required" check applies.
func secret(getenv func(string) string, name string) (string, error) {
	value, path := getenv(name), getenv(name+"_FILE")
	if path == "" {
		return value, nil
	}
	if value != "" {
		return "", fmt.Errorf("%s: %w", name, ErrSecretSetTwice)
	}
	s, err := readSecretFile(path)
	if err != nil {
		return "", fmt.Errorf("%s_FILE: %w", name, err)
	}
	return s, nil
}

func readSecretFile(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // path comes from the operator's own _FILE setting
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxSecretFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxSecretFileBytes {
		return "", fmt.Errorf("%s: %w", path, ErrSecretFileTooLarge)
	}
	// Editors and `echo` add a line ending; it isn't part of the secret.
	s := strings.TrimRight(string(data), "\r\n")
	if s == "" {
		return "", fmt.Errorf("%s: %w", path, ErrSecretFileEmpty)
	}
	return s, nil
}
