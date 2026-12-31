//go:build linux

package algorunner

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"go.uber.org/zap"
)

// socketSweepResult, sweepBatch and OrphanCleanupReport live in orphan_report.go:
// they describe the sweep's outcome and are shared with the other platforms.

// removeStaleBrokerSocket unlinks sockPath only when it can prove no process
// still owns the socket.
//
// ⚠️ A connect probe alone is not proof of death. UnixSocketServer::start does
// bind() then listen(), so between those two calls a LIVE broker answers
// ECONNREFUSED exactly like an abandoned socket file. Liveness is therefore
// decided primarily from /proc/net/unix, which lists a path from bind() onwards
// regardless of listen state; the probe stays as a fallback for a broker that is
// bound in a different network namespace (a container sharing /tmp), whose entry
// this namespace's table cannot show.
func removeStaleBrokerSocket(sockPath string) socketSweepResult {
	if sockPath == "" {
		return socketSweepResult{}
	}
	before, err := lstatFileID(sockPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return socketSweepResult{}
		}
		return socketSweepResult{err: err}
	}

	bound, err := unixSocketPaths()
	if err != nil {
		// Unknown ownership: leave the file for a later boot.
		return socketSweepResult{unverified: true}
	}
	if _, listed := bound[sockPath]; listed {
		return socketSweepResult{}
	}

	alive, probeErr := brokerSocketServing(sockPath)
	if probeErr != nil {
		return socketSweepResult{unverified: true} // Unclassifiable: leave it alone.
	}
	if alive {
		return socketSweepResult{}
	}

	removed, err := removeIfUnchanged(sockPath, before)
	if err != nil {
		return socketSweepResult{err: err}
	}
	return socketSweepResult{removed: removed}
}

// removeIfUnchanged unlinks path only when it still identifies the object that was
// inspected.
//
// Between the liveness probe and the unlink, another process can unlink the stale
// file and bind a fresh broker at the same path. Unlinking by name would then
// delete the NEW socket and leave an unreachable live broker, so the identity is
// re-checked immediately before the removal.
func removeIfUnchanged(path string, expected fileID) (bool, error) {
	current, err := lstatFileID(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if current != expected {
		return false, nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("remove stale artifact %q: %w", path, err)
	}
	return true, nil
}

// brokerSocketServing reports whether something is accepting connections. A
// missing or dead socket yields (false, nil); unix sockets use a lightweight
// connect probe because the bind state has to be read out of /proc/net/unix.
//
// EAGAIN (backlog full) and EACCES mean "someone is there", not "dead", so they
// are reported as errors and the caller leaves the file alone.
func brokerSocketServing(sockPath string) (bool, error) {
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return false, err
	}
	defer syscall.Close(fd)

	addr := &syscall.SockaddrUnix{Name: sockPath}
	connErr := syscall.Connect(fd, addr)
	if connErr == nil {
		return true, nil
	}
	if errors.Is(connErr, syscall.ECONNREFUSED) || errors.Is(connErr, syscall.ENOENT) {
		return false, nil
	}
	return false, connErr
}

// unixSocketPaths returns the set of filesystem paths with a live AF_UNIX
// endpoint in this network namespace. The kernel publishes the path at bind()
// time, so a socket that is bound but not yet listening is reported as live.
//
// An unreadable table is an error, not an empty set: "no endpoints" would make
// every socket file look abandoned.
func unixSocketPaths() (map[string]struct{}, error) {
	raw, err := os.ReadFile(filepath.Join(procRoot, "net", "unix"))
	if err != nil {
		return nil, err
	}
	paths := make(map[string]struct{})
	for _, line := range strings.Split(string(raw), "\n")[1:] {
		if path, ok := unixSocketPathField(line); ok && strings.HasPrefix(path, "/") {
			paths[path] = struct{}{}
		}
	}
	return paths, nil
}

// unixSocketPathField extracts column 8 (Path) from a /proc/net/unix row while
// preserving spaces inside the path.
func unixSocketPathField(line string) (string, bool) {
	inField := false
	fieldCount := 0
	for i := 0; i < len(line); i++ {
		c := line[i]
		isSpace := c == ' ' || c == '\t' || c == '\r'
		if isSpace {
			inField = false
			continue
		}
		if !inField {
			fieldCount++
			if fieldCount == 8 {
				return strings.TrimRight(line[i:], " \t\r"), true
			}
			inField = true
		}
	}
	return "", false
}

// resolveBrokerSocketBaseDir returns the broker socket base directory with every
// symlink resolved, reporting false when it cannot be resolved.
//
// It is resolved once per sweep pass, not per candidate: the answer is a loop
// invariant, and EvalSymlinks is a chain of lstats the sweep must not pay for
// every entry of a directory as busy as /tmp.
func resolveBrokerSocketBaseDir() (string, bool) {
	resolved, err := filepath.EvalSymlinks(filepath.Clean(brokerSocketBaseDir()))
	if err != nil {
		return "", false
	}
	return resolved, true
}

// isBrokerSocketPath reports whether path is a broker socket file this host could
// have created: it must live directly in the broker socket base directory and
// carry the broker socket prefix/suffix.
//
// resolvedBase is the base directory as returned by resolveBrokerSocketBaseDir;
// an empty value means "unresolvable" and rejects everything (fail-closed).
//
// It is the single place that answers that question, because it also gates the
// paths read out of a leftover runner's cmdline. Those are untrusted input — a
// package writes its own --broker values — and unlinking an arbitrary path just
// because a process named it is not something the sweep may do.
//
// The checks run cheapest-first. The name's prefix/suffix is pure lexical work, so
// an entry that cannot be a broker socket costs no system call at all; only the
// few that pass it get the two EvalSymlinks below.
//
// Two forms of alias are rejected explicitly:
//
//   - A path whose lexical form is not canonical (filepath.Clean(path) != path,
//     i.e. "..", "//" or a trailing slash). unlink resolves the path through the
//     kernel while the checks here are lexical, so the two must agree on the file
//     before anything is claimed about its directory.
//   - A directory that only reaches the base dir through a symlink. Both sides are
//     compared AFTER EvalSymlinks, so a symlinked intermediate directory cannot be
//     used as a pivot to unlink something outside the base dir. Any resolution
//     failure is fail-closed: an unreadable or non-existent directory is never a
//     broker socket directory.
func isBrokerSocketPath(path, resolvedBase string) bool {
	if path == "" || resolvedBase == "" {
		return false
	}
	// Shape first: a directory full of unrelated files must not cost a single
	// lstat here.
	name := filepath.Base(path)
	if !strings.HasPrefix(name, brokerSocketPrefix) || !strings.HasSuffix(name, brokerSocketSuffix) {
		return false
	}
	// Reject non-canonical spellings before touching the filesystem: the kernel
	// would resolve them to a different file than this lexical form names.
	if filepath.Clean(path) != path {
		return false
	}
	resolvedDir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return false
	}
	return resolvedDir == resolvedBase
}

// removeAbandonedBrokerSockets sweeps the broker socket directory for socket files
// that nothing is bound to, folding each decision into report.
//
// The caller's context is checked on every entry: once the startup budget is gone,
// continuing to unlink files would let the same sweep report both "truncated" and
// "removed these sockets".
func removeAbandonedBrokerSockets(ctx context.Context, report *OrphanCleanupReport) []error {
	resolvedBase, baseOK := resolveBrokerSocketBaseDir()
	if !baseOK {
		// Fail-closed, and once for the whole pass: an unresolvable base dir is
		// never a broker socket directory.
		return nil
	}
	baseDir := brokerSocketBaseDir()

	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return nil // Unreadable dir is not a sweep failure.
	}

	failures := []error{}
	for i, entry := range entries {
		if err := ctx.Err(); err != nil {
			return append(failures, fmt.Errorf("orphan socket sweep aborted after %d/%d candidates: %w",
				i, len(entries), err))
		}
		full := filepath.Join(baseDir, entry.Name())
		if !isBrokerSocketPath(full, resolvedBase) {
			continue
		}
		failures = append(failures, report.recordSocket(full, removeStaleBrokerSocket(full))...)
	}
	return failures
}

// shmRoot is where POSIX shm objects live on Linux. frame_broker.cpp builds the
// names as "/zhulong_shm_<stream_id>", which shm_open maps to <shmRoot>.
const shmRoot = "/dev/shm"

// holdState is the result of asking /proc whether a file is still in use.
type holdState int

const (
	// holdNone: the kernel proves no live process maps or has the file open.
	holdNone holdState = iota
	// holdLive: a live process still maps or has the file open.
	holdLive
	// holdUnknown: at least one process could not be inspected, so ownership is
	// undecidable. Callers must treat it as held.
	holdUnknown
)

// removeUnheldShmSegments unlinks zhulong shm segments that no live process still
// holds. A segment is only reclaimable once its owner AND every reader are gone:
// unlinking while mapped would not corrupt them (POSIX semantics keep the mapping
// alive) but would make a running stream look broken on restart.
func removeUnheldShmSegments(ctx context.Context, logger *zap.Logger) sweepBatch {
	result := newSweepBatch()
	entries, err := os.ReadDir(shmRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return result
		}
		result.failures = append(result.failures, fmt.Errorf("orphan sweep: read %q: %w", shmRoot, err))
		return result
	}

	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			result.failures = append(result.failures, err)
			break
		}
		name := entry.Name()
		if !strings.HasPrefix(name, shmSegmentPrefix) {
			continue
		}
		full := filepath.Join(shmRoot, name)
		id, state, stateErr := shmHoldState(full)
		if stateErr != nil {
			result.failures = append(result.failures, stateErr)
			continue
		}
		switch state {
		case holdLive:
			logger.Debug("leaving shm segment alone: still held by a live process", zap.String("path", full))
			continue
		case holdUnknown:
			// Ownership could not be verified; report it instead of deleting.
			result.unverified = append(result.unverified, full)
			continue
		}
		removed, rmErr := removeIfUnchanged(full, id)
		if rmErr != nil {
			result.failures = append(result.failures, fmt.Errorf("remove leaked shm segment %q: %w", full, rmErr))
			continue
		}
		if removed {
			result.removed = append(result.removed, full)
		}
	}
	return result
}

// shmHoldState reports whether any live process still maps or has open the shm
// object at path, returning the inspected fileID so removal can verify the
// inode did not change between scan and unlink.
//
// ⚠️ Fail-closed: an unreadable process (EACCES under hidepid or for another
// uid, an I/O error mid-scan) is NOT evidence that the segment is free. Only a
// process the kernel proves gone (ENOENT / ESRCH) is skipped. Getting this
// backwards deletes a segment a live runner still maps, which surfaces as a
// broken stream rather than a leaked file.
func shmHoldState(path string) (fileID, holdState, error) {
	id, err := lstatFileID(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fileID{}, holdNone, nil // Already gone; nothing to decide.
		}
		return fileID{}, holdUnknown, fmt.Errorf("stat shm segment %q: %w", path, err)
	}

	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return fileID{}, holdUnknown, fmt.Errorf("orphan sweep: read %q: %w", procRoot, err)
	}
	var unknown bool
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, convErr := strconv.Atoi(entry.Name())
		if convErr != nil || pid <= 0 {
			continue
		}
		switch processHoldsFile(pid, id, path) {
		case holdLive:
			return id, holdLive, nil
		case holdUnknown:
			// Keep scanning: a later process may prove the segment is live, which
			// is the answer the caller acts on either way.
			unknown = true
		}
	}
	if unknown {
		return id, holdUnknown, nil
	}
	return id, holdNone, nil
}

// processHoldsFile reports whether pid maps or has an open descriptor for the
// file identified by id.
//
// Both questions matter:
//   - maps covers a runner that already mmap'ed the segment.
//   - open descriptors cover the shm_open → mmap window, where the object is
//     published under its name but not yet mapped by anyone, so a maps-only check
//     sees "free" for a broker that is one statement away from mapping it.
//
// A process that vanished between readdir and the read returns holdNone: the
// kernel entry is gone, so it cannot be holding anything.
func processHoldsFile(pid int, id fileID, path string) holdState {
	procDir := filepath.Join(procRoot, strconv.Itoa(pid))

	mapped, mapsState := processMapsFile(procDir, id)
	if mapsState != holdNone {
		return mapsState
	}
	if mapped {
		return holdLive
	}
	return processHoldsOpenFile(procDir, id, path)
}

// processMapsFile reports whether pid maps id, or why that could not be decided.
// holdNone means "read successfully and not mapped".
func processMapsFile(procDir string, id fileID) (bool, holdState) {
	mapsFile, err := os.Open(filepath.Join(procDir, "maps"))
	if err != nil {
		return false, stateForProcError(err)
	}
	mapped, readErr := mapsFileContains(mapsFile, id)
	closeFileBestEffort(mapsFile)
	if readErr != nil {
		return false, stateForProcError(readErr)
	}
	if !mapped {
		return false, holdNone
	}
	return true, holdLive
}

// processHoldsOpenFile reports whether any descriptor of pid targets id.
func processHoldsOpenFile(procDir string, id fileID, path string) holdState {
	fdDir, err := os.Open(filepath.Join(procDir, "fd"))
	if err != nil {
		return stateForProcError(err)
	}
	fds, readErr := fdDir.Readdirnames(-1)
	closeFileBestEffort(fdDir)
	if readErr != nil {
		return stateForProcError(readErr)
	}

	unknown := false
	for _, fd := range fds {
		target, linkErr := os.Readlink(filepath.Join(procDir, "fd", fd))
		if linkErr != nil {
			if errors.Is(linkErr, os.ErrNotExist) {
				continue // Descriptor closed between readdir and readlink.
			}
			return holdUnknown
		}
		matched, state := fdTargetsFile(target, id, path)
		if matched {
			return holdLive
		}
		if state == holdUnknown {
			unknown = true
		}
	}
	if unknown {
		return holdUnknown
	}
	return holdNone
}

// stateForProcError classifies a /proc read error: a vanished process proves the
// file is not held, anything else leaves ownership undecidable.
func stateForProcError(err error) holdState {
	if processVanished(err) {
		return holdNone
	}
	return holdUnknown
}

// fdTargetsFile reports whether an /proc/<pid>/fd link target refers to the file
// identified by id, returning holdUnknown when stat fails for a reason other
// than the target vanishing.
//
// The textual comparison is the common case (a descriptor opened on the very path
// we are about to unlink). The identity comparison catches aliases — a bind
// mount, a rename, a hardlink — and is only attempted for targets under shmRoot
// so a process with thousands of unrelated descriptors stays cheap.
func fdTargetsFile(target string, id fileID, path string) (bool, holdState) {
	target = strings.TrimSuffix(target, " (deleted)")
	if target == path {
		return true, holdLive
	}
	if !strings.HasPrefix(target, shmRoot+"/") {
		return false, holdNone
	}
	targetID, err := statFileID(target)
	if err != nil {
		if processVanished(err) {
			return false, holdNone
		}
		return false, holdUnknown
	}
	if targetID == id {
		return true, holdLive
	}
	return false, holdNone
}

// processVanished reports whether err means the process (or its /proc entry)
// disappeared, as opposed to existing but being unreadable.
func processVanished(err error) bool {
	isNotExist := errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT)
	isNoProcess := errors.Is(err, syscall.ESRCH)
	return isNotExist || isNoProcess
}

// mapsFileContains streams a maps file looking for a mapping of the file
// identified by id, stopping at the first hit.
//
// It matches on the kernel-reported identity (device major:minor plus inode,
// columns 4 and 5) rather than on the pathname, because the pathname column is
// unreliable exactly when it matters: it gains a " (deleted)" suffix once the
// segment has been unlinked, and it is rewritten by a rename.
func mapsFileContains(file *os.File, id fileID) (bool, error) {
	const (
		// A maps line is short; the pathname column is the only unbounded part.
		mapsInitialReadBuffer = 64 * 1024
		mapsMaxReadBuffer     = 1024 * 1024
	)

	wantDev := fmt.Sprintf("%02x:%02x", id.devMajor, id.devMinor)
	wantIno := strconv.FormatUint(id.ino, 10)
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, mapsInitialReadBuffer), mapsMaxReadBuffer)
	for scanner.Scan() {
		// Format: addr perms offset dev inode [pathname]
		fields := strings.Fields(scanner.Text())
		if len(fields) < 5 {
			continue
		}
		if fields[3] == wantDev && fields[4] == wantIno {
			return true, nil
		}
	}
	return false, scanner.Err()
}
