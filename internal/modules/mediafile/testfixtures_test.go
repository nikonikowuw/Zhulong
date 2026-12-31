package mediafile

import (
	"os"
	"path/filepath"
	"testing"
)

// fixtureRoot builds a media root with the three real subdirectories plus files
// the read surface can address.
type fixtureRoot struct {
	path string
}

func newFixtureRoot(t *testing.T) fixtureRoot {
	t.Helper()

	root := t.TempDir()
	for _, dir := range []string{
		"recordings/cam-01/2026-01-01",
		"snapshots/cam-01/2026-01-01",
		"exports",
	} {
		if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(dir)), 0o755); err != nil {
			t.Fatalf("create fixture dir %s: %v", dir, err)
		}
	}

	writeFixtureFile(
		t,
		root,
		"recordings/cam-01/2026-01-01/10-00-00.mp4",
		"recording-bytes",
	)
	writeFixtureFile(
		t,
		root,
		"snapshots/cam-01/2026-01-01/evt-1.jpg",
		"snapshot-bytes",
	)
	writeFixtureFile(
		t,
		root,
		"exports/task-1.mp4",
		"export-bytes",
	)

	return fixtureRoot{path: root}
}

func writeFixtureFile(
	t *testing.T,
	root string,
	relPath string,
	content string,
) {
	t.Helper()
	target := filepath.Join(root, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatalf("create parent of %q: %v", relPath, err)
	}
	if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
		t.Fatalf("write fixture %q: %v", relPath, err)
	}
}
