package network

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"go.uber.org/zap"
)

// writeFileAtomic writes data to a uniquely named temporary file in the target directory,
// sets explicit permissions, fsyncs the file, atomically renames it into place, and fsyncs
// the parent directory so that both the content and directory entry survive power loss.
func writeFileAtomic(targetPath string, data []byte, perm os.FileMode, dirPerm os.FileMode, logger *zap.Logger) error {
	if logger == nil {
		logger = zap.NewNop()
	}

	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return fmt.Errorf("ensure directory %s: %w", dir, err)
	}

	pattern := "." + filepath.Base(targetPath) + ".tmp-*"
	tmpFile, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", targetPath, err)
	}
	tmpPath := tmpFile.Name()

	cleanup := func() {
		discardTempFile(logger, tmpPath)
	}

	if err := tmpFile.Chmod(perm); err != nil {
		err = errors.Join(err, tmpFile.Close())
		cleanup()
		return fmt.Errorf("chmod %s: %w", tmpPath, err)
	}

	if _, err := tmpFile.Write(data); err != nil {
		err = errors.Join(err, tmpFile.Close())
		cleanup()
		return fmt.Errorf("write %s: %w", tmpPath, err)
	}

	if err := tmpFile.Sync(); err != nil {
		err = errors.Join(err, tmpFile.Close())
		cleanup()
		return fmt.Errorf("fsync %s: %w", tmpPath, err)
	}

	if err := tmpFile.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close %s: %w", tmpPath, err)
	}

	if err := os.Rename(tmpPath, targetPath); err != nil {
		cleanup()
		return fmt.Errorf("rename %s to %s: %w", tmpPath, targetPath, err)
	}

	if err := syncDir(dir); err != nil {
		logger.Warn("Failed to fsync parent directory after atomic rename",
			zap.String("dir", dir),
			zap.String("target", targetPath),
			zap.Error(err))
	}

	return nil
}

// syncDir flushes directory metadata changes (rename/remove) to non-volatile storage.
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open directory %s: %w", dir, err)
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	if syncErr != nil {
		return fmt.Errorf("fsync directory %s: %w", dir, errors.Join(syncErr, closeErr))
	}
	if closeErr != nil {
		return fmt.Errorf("close directory %s: %w", dir, closeErr)
	}
	return nil
}

// discardTempFile removes a temporary file whose content could not be committed.
// The caller is already returning a more specific error, so removal failures are only logged.
func discardTempFile(logger *zap.Logger, path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		logger.Warn("Failed to remove temporary file",
			zap.String("path", path),
			zap.Error(err))
	}
}
