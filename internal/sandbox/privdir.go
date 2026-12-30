package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// EnsurePrivateDir ensures dir is an absolute non-root, non-symlink directory
// owned by the effective user (on Unix) with no group or other permission bits.
// Missing targets are created atomically with mode 0700; pre-existing unsafe
// directories fail closed instead of being chmodded.
func EnsurePrivateDir(dir string) error {
	cleaned, err := cleanPrivateDirPath(dir)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(cleaned); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("lstat private directory %s: %w", cleaned, err)
		}
		if err := os.MkdirAll(filepath.Dir(cleaned), 0o755); err != nil {
			return fmt.Errorf("create parent for private directory %s: %w", cleaned, err)
		}
		if err := os.Mkdir(cleaned, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("create private directory %s: %w", cleaned, err)
		}
	}
	return verifyPrivateDir(cleaned)
}

// CheckExistingPrivateDir validates dir path syntax and, when dir already
// exists, ensures it is a non-symlink directory owned by the effective user
// (on Unix) with no group or other permission bits.
func CheckExistingPrivateDir(dir string) (exists bool, err error) {
	cleaned, err := cleanPrivateDirPath(dir)
	if err != nil {
		return false, err
	}
	info, err := os.Lstat(cleaned)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("lstat private directory %s: %w", cleaned, err)
	}
	return true, checkPrivateDirInfo(cleaned, info)
}

func cleanPrivateDirPath(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", errors.New("private directory path is required")
	}
	if strings.ContainsRune(dir, '\x00') {
		return "", errors.New("private directory path must not contain NUL bytes")
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("private directory %q must be an absolute path", dir)
	}
	cleaned := filepath.Clean(dir)
	if cleaned == "/" {
		return "", errors.New(`private directory must not be "/"`)
	}
	return cleaned, nil
}

func verifyPrivateDir(cleaned string) error {
	info, err := os.Lstat(cleaned)
	if err != nil {
		return fmt.Errorf("lstat private directory %s: %w", cleaned, err)
	}
	return checkPrivateDirInfo(cleaned, info)
}

func checkPrivateDirInfo(cleaned string, info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("private directory %s must not be a symlink", cleaned)
	}
	if !info.IsDir() {
		return fmt.Errorf("private directory %s is not a directory", cleaned)
	}
	if err := checkPrivateDirOwner(cleaned, info); err != nil {
		return err
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("private directory %s has unsafe permissions %04o (must exclude group/other)", cleaned, perm)
	}
	return nil
}
