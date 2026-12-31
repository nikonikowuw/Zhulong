package faceextract_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/algo/faceextract"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// All tests drive a *stub provider executable*, never a real algorithm package:
// the client's contract is "speak this protocol to the child", so what the child
// computes is irrelevant, while its failure modes are exactly what must be pinned.

// stubEntry writes an executable Python 3 stub provider script to a temp directory.
func stubEntry(t *testing.T, body string) string {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		// Every stub here is a python3 script; skipping is honest, a confusing cascade
		// of "exec format error" failures is not.
		t.Skip("python3 is required to run the stub provider")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "stub_provider")
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("write stub provider: %v", err)
	}
	return path
}

// waitUntil polls cond and fails the test if it never reports true. Every wait in this
// file observes a fact (a process left, a file appeared) instead of guessing a sleep.
func waitUntil(t *testing.T, within time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s within %s", what, within)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func staticEntry(path string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) { return path, nil }
}

func newClient(t *testing.T, opts faceextract.Options) *faceextract.Client {
	t.Helper()
	if opts.RequestTimeout == 0 {
		opts.RequestTimeout = 5 * time.Second
	}
	if opts.IdleTimeout == 0 {
		opts.IdleTimeout = time.Minute
	}
	c := faceextract.New(opts)
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("close client: %v", err)
		}
	})
	return c
}

func validFrame() faceextract.Frame {
	width, height := uint32(8), uint32(6)
	pixels := make([]byte, width*height*3)
	for i := range pixels {
		pixels[i] = byte(i % 251)
	}
	return faceextract.Frame{
		Width:  width,
		Height: height,
		Stride: width * 3,
		Format: faceextract.FormatRGB24,
		Pixels: pixels,
	}
}

// echoOpts configures optional instrumentation for echoProviderWith without
// string-patching the generated Python source.
type echoOpts struct {
	dim        int
	status     string
	code       string
	spawnsPath string
	pidPath    string
	stridePath string
	reqIDsPath string
}

func echoProviderWith(opts echoOpts) string {
	features := make([]string, opts.dim)
	for i := range features {
		features[i] = fmt.Sprintf("%.6f", float64(i+1)/10)
	}
	// 失败时维度与特征都为空：客户端必须只信 status/code，不能从空数组推断成功。
	reply := fmt.Sprintf(
		`{"status":"%s","code":"%s","feature_dim":%d,"features":[%s]}`,
		opts.status,
		opts.code,
		opts.dim,
		strings.Join(features, ","),
	)
	if opts.status != "passed" {
		reply = fmt.Sprintf(`{"status":"%s","code":"%s","feature_dim":0,"features":[]}`, opts.status, opts.code)
	}

	return fmt.Sprintf(`#!/usr/bin/env python3
import json, os, struct, sys

template = %s
spawns_path = %s
pid_path = %s
stride_path = %s
req_ids_path = %s

if spawns_path:
    with open(spawns_path, "a") as f:
        f.write("x")
        f.flush()
if pid_path:
    with open(pid_path, "w") as f:
        f.write(str(os.getpid()))
        f.flush()

while True:
    header = sys.stdin.buffer.read(28)
    if len(header) < 28:
        break
    magic, request_id, width, height, stride, fmt_code, payload_len = struct.unpack("<7I", header)
    payload = sys.stdin.buffer.read(payload_len)
    if len(payload) != payload_len:
        break
    if stride_path:
        with open(stride_path, "w") as f:
            f.write(f"{stride},{len(payload)}")
    if req_ids_path:
        with open(req_ids_path, "a") as f:
            f.write(f"{request_id}\n")
            f.flush()
    body = json.loads(template)
    body["request_id"] = request_id
    sys.stdout.write(json.dumps(body) + "\n")
    sys.stdout.flush()
`, strconv.Quote(reply),
		strconv.Quote(opts.spawnsPath),
		strconv.Quote(opts.pidPath),
		strconv.Quote(opts.stridePath),
		strconv.Quote(opts.reqIDsPath),
	)
}

func echoProvider(dim int, status string, code string) string {
	return echoProviderWith(echoOpts{dim: dim, status: status, code: code})
}

func TestExtractHappyPath(t *testing.T) {
	entry := stubEntry(t, echoProvider(4, "passed", ""))
	client := newClient(t, faceextract.Options{Entry: staticEntry(entry)})

	features, err := client.Extract(context.Background(), validFrame())
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	if len(features) != 4 {
		t.Fatalf("feature length = %d, want 4", len(features))
	}
	if features[0] != 0.1 || features[3] != 0.4 {
		t.Fatalf("unexpected features: %v", features)
	}
}

// TestExtractReusesProcess pins the reason this channel exists at all: model load is
// expensive, so N enrolments must cost one process, not N.
func TestExtractReusesProcess(t *testing.T) {
	dir := t.TempDir()
	counter := filepath.Join(dir, "spawns")
	reqIDs := filepath.Join(dir, "req_ids")
	entry := stubEntry(t, echoProviderWith(echoOpts{
		dim:        2,
		status:     "passed",
		spawnsPath: counter,
		reqIDsPath: reqIDs,
	}))
	client := newClient(t, faceextract.Options{Entry: staticEntry(entry)})

	for i := range 3 {
		if _, err := client.Extract(context.Background(), validFrame()); err != nil {
			t.Fatalf("extract %d: %v", i, err)
		}
	}
	if got := countSpawns(t, counter); got != 1 {
		t.Fatalf("provider spawned %d times, want 1 (idle reuse is the whole point)", got)
	}
	rawIDs, err := os.ReadFile(reqIDs)
	if err != nil {
		t.Fatalf("read request IDs: %v", err)
	}
	if got, want := strings.TrimSpace(string(rawIDs)), "1\n2\n3"; got != want {
		t.Fatalf("request IDs = %q, want %q", got, want)
	}
}

func TestExtractMapsFailureCodes(t *testing.T) {
	tests := []struct {
		name    string
		code    string
		wantErr error
	}{
		{name: "no face", code: "NO_FACE_DETECTED", wantErr: faceextract.ErrNoFaceDetected},
		{name: "invalid input", code: "INVALID_INPUT", wantErr: faceextract.ErrInvalidArgument},
		{name: "unsupported", code: "UNSUPPORTED", wantErr: faceextract.ErrUnsupported},
		{name: "model unavailable", code: "MODEL_UNAVAILABLE", wantErr: faceextract.ErrUnsupported},
		{name: "multiple faces", code: "MULTIPLE_FACES", wantErr: faceextract.ErrAmbiguous},
		{name: "internal", code: "INTERNAL", wantErr: faceextract.ErrInternal},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			entry := stubEntry(t, echoProvider(0, "failed", tc.code))
			client := newClient(t, faceextract.Options{Entry: staticEntry(entry)})

			_, err := client.Extract(context.Background(), validFrame())
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

// TestExtractRejectsMalformedFeatureDim covers the "fake success" shape: status
// passed but a dimension the host cannot store. It must never reach the caller,
// because a zero/short vector written to the gallery silently never matches.
func TestExtractRejectsMalformedFeatureDim(t *testing.T) {
	for _, dim := range []int{0, 513} {
		t.Run(fmt.Sprintf("dim=%d", dim), func(t *testing.T) {
			spawns := filepath.Join(t.TempDir(), "spawns")
			entry := stubEntry(t, echoProviderWith(echoOpts{
				dim:        dim,
				status:     "passed",
				spawnsPath: spawns,
			}))
			client := newClient(t, faceextract.Options{Entry: staticEntry(entry)})

			_, err := client.Extract(context.Background(), validFrame())
			if !errors.Is(err, faceextract.ErrInternal) {
				t.Fatalf("error = %v, want ErrInternal", err)
			}
			if got := countSpawns(t, spawns); got != 2 {
				t.Fatalf("spawns = %d, want 2 (malformed feature dim must replace the child)", got)
			}
		})
	}
}

// TestExtractRejectsRequestIDMismatch pins the anti-misattribution rule: a reply
// carrying someone else's id must never be accepted, even if it "looks" fine.
func TestExtractRejectsRequestIDMismatch(t *testing.T) {
	spawns := filepath.Join(t.TempDir(), "spawns")
	body := fmt.Sprintf(`#!/usr/bin/env python3
import json, struct, sys
with open(%s, "a") as f:
    f.write("x")
    f.flush()
while True:
    header = sys.stdin.buffer.read(28)
    if len(header) < 28:
        break
    magic, request_id, w, h, stride, fmt, payload_len = struct.unpack("<7I", header)
    sys.stdin.buffer.read(payload_len)
    # 始终回一个错的 id
    reply = {"request_id": 999, "status": "passed", "feature_dim": 2, "features": [0.1, 0.2]}
    sys.stdout.write(json.dumps(reply) + "\n")
    sys.stdout.flush()
`, strconv.Quote(spawns))
	entry := stubEntry(t, body)
	client := newClient(t, faceextract.Options{Entry: staticEntry(entry)})

	_, err := client.Extract(context.Background(), validFrame())
	if !errors.Is(err, faceextract.ErrInternal) {
		t.Fatalf("error = %v, want ErrInternal (retried once, still mismatched)", err)
	}
	if got := countSpawns(t, spawns); got != 2 {
		t.Fatalf("spawns = %d, want 2 (request_id mismatch must replace the child)", got)
	}
}

// TestExtractRetriesOnceAfterCrash drives the "child dies mid-request" path: the
// first process exits before answering, the second answers. The caller must see one
// success, and exactly two spawns.
func TestExtractRetriesOnceAfterCrash(t *testing.T) {
	dir := t.TempDir()
	spawns := filepath.Join(dir, "spawns")
	body := fmt.Sprintf(`#!/usr/bin/env python3
import json, struct, sys, os
path = %s
n = 1
if os.path.exists(path):
    n = int(open(path).read().strip()) + 1
open(path, "w").write(str(n))
header = sys.stdin.buffer.read(28)
if len(header) < 28:
    sys.exit(0)
magic, request_id, w, h, stride, fmt, payload_len = struct.unpack("<7I", header)
sys.stdin.buffer.read(payload_len)
if n == 1:
    sys.exit(9)   # 第一次直接崩，不给回复
reply = {"request_id": request_id, "status": "passed", "feature_dim": 2, "features": [0.5, 0.5]}
sys.stdout.write(json.dumps(reply) + "\n")
sys.stdout.flush()
sys.stdin.read()
`, strconv.Quote(spawns))
	entry := stubEntry(t, body)
	client := newClient(t, faceextract.Options{Entry: staticEntry(entry)})

	features, err := client.Extract(context.Background(), validFrame())
	if err != nil {
		t.Fatalf("expected the retry to succeed, got %v", err)
	}
	if len(features) != 2 {
		t.Fatalf("feature length = %d, want 2", len(features))
	}
	data, err := os.ReadFile(spawns)
	if err != nil {
		t.Fatalf("read spawn counter: %v", err)
	}
	if string(data) != "2" {
		t.Fatalf("spawns = %q, want 2 (one crash + one retry, never more)", string(data))
	}
}

// TestExtractSecondFailureIsFinal keeps the retry bound honest: if the fresh child
// also fails, the request fails rather than looping.
func TestExtractSecondFailureIsFinal(t *testing.T) {
	dir := t.TempDir()
	spawns := filepath.Join(dir, "spawns")
	body := fmt.Sprintf(`#!/usr/bin/env python3
import sys, os
path = %s
n = 1
if os.path.exists(path):
    n = int(open(path).read().strip()) + 1
open(path, "w").write(str(n))
sys.exit(7)
`, strconv.Quote(spawns))
	entry := stubEntry(t, body)
	client := newClient(t, faceextract.Options{Entry: staticEntry(entry)})

	if _, err := client.Extract(context.Background(), validFrame()); !errors.Is(err, faceextract.ErrInternal) {
		t.Fatalf("error = %v, want ErrInternal", err)
	}
	data, err := os.ReadFile(spawns)
	if err != nil {
		t.Fatalf("read spawn counter: %v", err)
	}
	if string(data) != "2" {
		t.Fatalf("spawns = %q, want exactly 2", string(data))
	}
}

// TestExtractTimeoutKillsProcessGroup is the resource-safety case: a hung child
// holding a loaded model must be killed and reaped, not abandoned.
func TestExtractTimeoutKillsProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	body := fmt.Sprintf(`#!/usr/bin/env python3
import os, sys, time
with open(%s, "w") as f:
    f.write(str(os.getpid()))
    f.flush()
sys.stdin.buffer.read(28)
time.sleep(60)
`, strconv.Quote(pidFile))
	entry := stubEntry(t, body)
	client := newClient(t, faceextract.Options{
		Entry:          staticEntry(entry),
		RequestTimeout: 500 * time.Millisecond,
	})

	started := time.Now()
	_, err := client.Extract(context.Background(), validFrame())
	if !errors.Is(err, faceextract.ErrInternal) {
		t.Fatalf("error = %v, want ErrInternal", err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("timeout was not enforced, took %s", elapsed)
	}

	pid := readPID(t, pidFile)
	// 客户端必须完成 Wait 回收：僵尸进程也不能残留。
	waitUntil(
		t,
		3*time.Second,
		fmt.Sprintf("provider pid %d to disappear", pid),
		func() bool {
			return processAlive(pid) != nil
		},
	)
}

// TestExtractInternalReplacesProcess confirms an INTERNAL failure replaces the
// child once rather than retrying against the same process.
func TestExtractInternalReplacesProcess(t *testing.T) {
	spawns := filepath.Join(t.TempDir(), "spawns")
	entry := stubEntry(t, echoProviderWith(echoOpts{
		dim:        0,
		status:     "failed",
		code:       "INTERNAL",
		spawnsPath: spawns,
	}))
	client := newClient(t, faceextract.Options{Entry: staticEntry(entry)})

	_, err := client.Extract(context.Background(), validFrame())
	if !errors.Is(err, faceextract.ErrInternal) {
		t.Fatalf("error = %v, want ErrInternal", err)
	}
	if got := countSpawns(t, spawns); got != 2 {
		t.Fatalf("spawns = %d, want 2 (INTERNAL must replace the child once)", got)
	}
}

// TestExtractRetiresOnExecutableChange pins the correctness rule (not a perf one):
// after an in-place upgrade the child must be replaced, or new enrolments would be
// produced by the old model while streaming recognition uses the new one.
func TestExtractRetiresOnExecutableChange(t *testing.T) {
	dir := t.TempDir()
	entry := filepath.Join(dir, "stub_provider")
	write := func(dim int) {
		if err := os.WriteFile(entry, []byte(echoProvider(dim, "passed", "")), 0o755); err != nil {
			t.Fatalf("write provider: %v", err)
		}
		// 同一纳秒内的改写可能拿到相同 mtime：显式后移，模拟真实替换
		future := time.Now().Add(time.Duration(dim) * time.Millisecond)
		if err := os.Chtimes(entry, future, future); err != nil {
			t.Fatalf("chtimes: %v", err)
		}
	}

	write(2)
	client := newClient(t, faceextract.Options{Entry: staticEntry(entry)})
	if features, err := client.Extract(context.Background(), validFrame()); err != nil || len(features) != 2 {
		t.Fatalf("first extract: features=%d err=%v", len(features), err)
	}

	write(4)
	features, err := client.Extract(context.Background(), validFrame())
	if err != nil {
		t.Fatalf("extract after upgrade: %v", err)
	}
	if len(features) != 4 {
		t.Fatalf("feature length = %d, want 4 (provider was not replaced)", len(features))
	}
}

// TestExtractRetiresOnExecutableChangeSameSizeAndMtime verifies inode tracking:
// atomic rename replacement with identical byte size and identical mtime must
// still replace the hot child process.
func TestExtractRetiresOnExecutableChangeSameSizeAndMtime(t *testing.T) {
	dir := t.TempDir()
	entry := filepath.Join(dir, "stub_provider")
	spawns := filepath.Join(dir, "spawns")
	fixedTime := time.Unix(1700000000, 0)

	writeAtomic := func(tag string) {
		tmp := filepath.Join(dir, "stub_provider.tmp")
		content := echoProviderWith(echoOpts{
			dim:        2,
			status:     "passed",
			spawnsPath: spawns,
		}) + "# " + tag + "\n"
		if err := os.WriteFile(tmp, []byte(content), 0o755); err != nil {
			t.Fatalf("write temp provider: %v", err)
		}
		if err := os.Chtimes(tmp, fixedTime, fixedTime); err != nil {
			t.Fatalf("chtimes temp provider: %v", err)
		}
		if err := os.Rename(tmp, entry); err != nil {
			t.Fatalf("rename provider: %v", err)
		}
	}

	writeAtomic("v1")
	info1, err := os.Stat(entry)
	if err != nil {
		t.Fatalf("stat v1: %v", err)
	}
	client := newClient(t, faceextract.Options{Entry: staticEntry(entry)})
	if _, err := client.Extract(context.Background(), validFrame()); err != nil {
		t.Fatalf("first extract: %v", err)
	}

	writeAtomic("v2")
	info2, err := os.Stat(entry)
	if err != nil {
		t.Fatalf("stat v2: %v", err)
	}
	if info1.Size() != info2.Size() || !info1.ModTime().Equal(info2.ModTime()) {
		t.Fatalf("fixture must keep identical size/mtime: (%d,%v) vs (%d,%v)",
			info1.Size(), info1.ModTime(), info2.Size(), info2.ModTime())
	}

	if _, err := client.Extract(context.Background(), validFrame()); err != nil {
		t.Fatalf("extract after atomic replace: %v", err)
	}
	if got := countSpawns(t, spawns); got != 2 {
		t.Fatalf("spawns = %d, want 2 (inode change with same size/mtime must replace process)", got)
	}
}

// TestExtractIdleRetires keeps the memory curve: an unused client must not pin a
// loaded model forever.
func TestExtractIdleRetires(t *testing.T) {
	dir := t.TempDir()
	spawns := filepath.Join(dir, "spawns")
	pidFile := filepath.Join(dir, "pid")
	entry := stubEntry(t, echoProviderWith(echoOpts{
		dim:        2,
		status:     "passed",
		spawnsPath: spawns,
		pidPath:    pidFile,
	}))

	client := newClient(t, faceextract.Options{
		Entry:       staticEntry(entry),
		IdleTimeout: 200 * time.Millisecond,
	})
	if _, err := client.Extract(context.Background(), validFrame()); err != nil {
		t.Fatalf("first extract: %v", err)
	}
	firstPID := readPID(t, pidFile)

	// 等 reaper 真的回收：以「子进程消失」为观察到的事实，而不是猜时间。
	waitUntil(
		t,
		10*time.Second,
		fmt.Sprintf("idle reaper to retire provider pid %d", firstPID),
		func() bool {
			return processAlive(firstPID) != nil
		},
	)

	if _, err := client.Extract(context.Background(), validFrame()); err != nil {
		t.Fatalf("second extract: %v", err)
	}
	if got := countSpawns(t, spawns); got != 2 {
		t.Fatalf("provider spawned %d times, want 2 (idle retire must force a new one)", got)
	}
}

func readPID(t *testing.T, path string) int {
	t.Helper()
	var pid int
	waitUntil(
		t,
		5*time.Second,
		fmt.Sprintf("provider to publish its pid to %s", path),
		func() bool {
			raw, err := os.ReadFile(path)
			if err != nil {
				return false
			}
			got, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
			if convErr != nil {
				return false
			}
			pid = got
			return true
		},
	)
	return pid
}

// TestExtractRejectsBadFrames keeps validation on the Go side: a malformed frame
// must never cost a child process or a model load.
func TestExtractRejectsBadFrames(t *testing.T) {
	var spawned atomic.Bool
	client := newClient(t, faceextract.Options{
		Entry: func(context.Context) (string, error) {
			spawned.Store(true)
			return "/nonexistent", nil
		},
	})

	badFrames := []struct {
		name  string
		frame faceextract.Frame
	}{
		{
			name:  "zero width",
			frame: faceextract.Frame{Width: 0, Height: 1, Format: faceextract.FormatRGB24},
		},
		{
			name:  "zero height",
			frame: faceextract.Frame{Width: 1, Height: 0, Format: faceextract.FormatRGB24},
		},
		{
			name:  "bad format",
			frame: faceextract.Frame{Width: 2, Height: 2, Format: 9, Pixels: make([]byte, 12)},
		},
		{
			name:  "short stride",
			frame: faceextract.Frame{Width: 4, Height: 2, Stride: 4, Format: faceextract.FormatRGB24, Pixels: make([]byte, 8)},
		},
		{
			name:  "payload mismatch",
			frame: faceextract.Frame{Width: 4, Height: 2, Format: faceextract.FormatRGB24, Pixels: make([]byte, 23)},
		},
	}
	for _, tc := range badFrames {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := client.Extract(context.Background(), tc.frame); !errors.Is(err, faceextract.ErrInvalidArgument) {
				t.Fatalf("error = %v, want ErrInvalidArgument", err)
			}
		})
	}
	if spawned.Load() {
		t.Fatal("a malformed frame must be rejected before any provider process is started")
	}
}

// TestExtractReportsMissingEntry maps "package not installed / not runnable" onto a
// distinct error so the HTTP layer can answer 500 with an actionable message.
func TestExtractReportsMissingEntry(t *testing.T) {
	client := newClient(t, faceextract.Options{
		Entry: func(context.Context) (string, error) {
			return "", errors.New("no such package")
		},
	})
	if _, err := client.Extract(context.Background(), validFrame()); !errors.Is(err, faceextract.ErrEntry) {
		t.Fatalf("error = %v, want ErrEntry", err)
	}
}

// TestExtractFrameVerdictKeepsProcess pins spec §6.1: a frame-level verdict means the
// child answered correctly, so the hot process (with its loaded model) must survive.
// Killing it here turns every rejected photo into a cold start for the next one.
func TestExtractFrameVerdictKeepsProcess(t *testing.T) {
	for _, code := range []string{"NO_FACE_DETECTED", "INVALID_INPUT"} {
		t.Run(code, func(t *testing.T) {
			dir := t.TempDir()
			counter := filepath.Join(dir, "spawns")
			entry := stubEntry(t, echoProviderWith(echoOpts{
				dim:        0,
				status:     "failed",
				code:       code,
				spawnsPath: counter,
			}))
			client := newClient(t, faceextract.Options{Entry: staticEntry(entry)})

			for i := range 3 {
				_, err := client.Extract(context.Background(), validFrame())
				isFrameVerdict := errors.Is(err, faceextract.ErrNoFaceDetected) ||
					errors.Is(err, faceextract.ErrInvalidArgument)
				if !isFrameVerdict {
					t.Fatalf("extract %d: error = %v, want a frame-level verdict", i, err)
				}
			}
			if got := countSpawns(t, counter); got != 1 {
				t.Fatalf("provider spawned %d times, want 1 (a bad photo must not destroy the hot process)", got)
			}
		})
	}
}

// TestExtractDesyncRetiresProcess is the other half of the same rule: when stdout is
// not a protocol line, the stream is untrustworthy and the child must be replaced
// before the retry — reusing it would read the leftover of the previous answer.
func TestExtractDesyncRetiresProcess(t *testing.T) {
	dir := t.TempDir()
	spawns := filepath.Join(dir, "spawns")
	seq := filepath.Join(dir, "seq")
	body := fmt.Sprintf(`#!/usr/bin/env python3
import json, struct, sys, os
with open(%s, "a") as f:
    f.write("x")
    f.flush()
path = %s
n = 1
if os.path.exists(path):
    n = int(open(path).read().strip()) + 1
open(path, "w").write(str(n))
while True:
    header = sys.stdin.buffer.read(28)
    if len(header) < 28:
        break
    magic, request_id, w, h, stride, fmt, payload_len = struct.unpack("<7I", header)
    sys.stdin.buffer.read(payload_len)
    if n == 1:
        sys.stdout.write("debug: model loaded from /tmp/x.onnx\n")  # 非协议行，流已失步
    else:
        reply = {"request_id": request_id, "status": "passed", "feature_dim": 2, "features": [0.5, 0.5]}
        sys.stdout.write(json.dumps(reply) + "\n")
    sys.stdout.flush()
`, strconv.Quote(spawns), strconv.Quote(seq))
	client := newClient(t, faceextract.Options{Entry: staticEntry(stubEntry(t, body))})

	features, err := client.Extract(context.Background(), validFrame())
	if err != nil {
		t.Fatalf("the retry should have succeeded on a fresh process: %v", err)
	}
	if len(features) != 2 {
		t.Fatalf("feature length = %d, want 2", len(features))
	}
	if got := countSpawns(t, spawns); got != 2 {
		t.Fatalf("spawns = %d, want 2 (desync must replace the child)", got)
	}
}

// TestExtractCancellationIsNotRetried covers the caller-goes-away path: the kill is
// expected, but retrying would spawn a child only to kill it again immediately.
func TestExtractCancellationIsNotRetried(t *testing.T) {
	dir := t.TempDir()
	spawns := filepath.Join(dir, "spawns")
	pidFile := filepath.Join(dir, "pid")
	body := fmt.Sprintf(`#!/usr/bin/env python3
import json, struct, sys, os, time
with open(%s, "a") as f:
    f.write("x")
    f.flush()
with open(%s, "w") as f:
    f.write(str(os.getpid()))
    f.flush()
while True:
    header = sys.stdin.buffer.read(28)
    if len(header) < 28:
        break
    magic, request_id, w, h, stride, fmt, payload_len = struct.unpack("<7I", header)
    sys.stdin.buffer.read(payload_len)
    time.sleep(60)  # 永不回答：只有 ctx 到期能让这次请求结束
`, strconv.Quote(spawns), strconv.Quote(pidFile))
	client := newClient(t, faceextract.Options{Entry: staticEntry(stubEntry(t, body))})

	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	started := time.Now()
	_, err := client.Extract(ctx, validFrame())

	if !errors.Is(err, faceextract.ErrInternal) {
		t.Fatalf("error = %v, want ErrInternal (cancellation is still a host-side failure)", err)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("cancellation was not propagated promptly, took %s", elapsed)
	}
	if got := countSpawns(t, spawns); got != 1 {
		t.Fatalf("spawns = %d, want 1 (a cancelled request must not be retried)", got)
	}
	pid := readPID(t, pidFile)
	waitUntil(t, 3*time.Second, fmt.Sprintf("cancelled provider pid %d to disappear", pid), func() bool {
		return processAlive(pid) != nil
	})
}

// TestExtractAcceptsPaddedStride proves the stride field is honoured: a caller may
// hand over rows with padding, and validation must accept exactly that frame.
func TestExtractAcceptsPaddedStride(t *testing.T) {
	dir := t.TempDir()
	strideFile := filepath.Join(dir, "stride")
	entry := stubEntry(t, echoProviderWith(echoOpts{
		dim:        2,
		status:     "passed",
		stridePath: strideFile,
	}))
	client := newClient(t, faceextract.Options{Entry: staticEntry(entry)})

	const width, height, stride = uint32(8), uint32(6), uint32(8*3 + 4)
	frame := faceextract.Frame{
		Width:  width,
		Height: height,
		Stride: stride,
		Format: faceextract.FormatRGB24,
		Pixels: make([]byte, stride*height),
	}
	if _, err := client.Extract(context.Background(), frame); err != nil {
		t.Fatalf("padded stride must be accepted: %v", err)
	}

	got, err := os.ReadFile(strideFile)
	if err != nil {
		t.Fatalf("read stride probe: %v", err)
	}
	want := fmt.Sprintf("%d,%d", stride, stride*height)
	if string(got) != want {
		t.Fatalf("provider saw stride,payload = %q, want %q", string(got), want)
	}
}

// TestExtractRejectsOverlongReplyLine keeps a runaway provider from turning one stdout
// line into unbounded host memory: the line cap must fire long before the timeout.
func TestExtractRejectsOverlongReplyLine(t *testing.T) {
	spawns := filepath.Join(t.TempDir(), "spawns")
	body := fmt.Sprintf(`#!/usr/bin/env python3
import sys
with open(%s, "a") as f:
    f.write("x")
    f.flush()
sys.stdin.buffer.read(28)
sys.stdout.buffer.write(b"x" * (1024 * 1024))
sys.stdout.buffer.flush()
sys.stdin.read()
`, strconv.Quote(spawns))
	client := newClient(t, faceextract.Options{Entry: staticEntry(stubEntry(t, body))})

	started := time.Now()
	_, err := client.Extract(context.Background(), validFrame())
	if !errors.Is(err, faceextract.ErrInternal) {
		t.Fatalf("error = %v, want ErrInternal", err)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("an overlong line must be rejected without waiting for the timeout, took %s", elapsed)
	}
	if got := countSpawns(t, spawns); got != 2 {
		t.Fatalf("spawns = %d, want 2 (overlong line must replace the child)", got)
	}
}

// TestCloseIsIdempotentAndStopsExtraction pins the lifecycle contract: Close twice is
// harmless, and a closed client must not spawn a child that no reaper would retire.
func TestCloseIsIdempotentAndStopsExtraction(t *testing.T) {
	dir := t.TempDir()
	spawns := filepath.Join(dir, "spawns")
	entry := stubEntry(t, echoProviderWith(echoOpts{
		dim:        2,
		status:     "passed",
		spawnsPath: spawns,
	}))
	client := faceextract.New(faceextract.Options{
		Entry:          staticEntry(entry),
		RequestTimeout: 5 * time.Second,
		IdleTimeout:    time.Minute,
	})

	if _, err := client.Extract(context.Background(), validFrame()); err != nil {
		t.Fatalf("first extract: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("first close: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}

	_, err := client.Extract(context.Background(), validFrame())
	if !errors.Is(err, faceextract.ErrInternal) {
		t.Fatalf("extract after close: error = %v, want ErrInternal", err)
	}
	if got := countSpawns(t, spawns); got != 1 {
		t.Fatalf("spawns = %d, want 1 (a closed client must not spawn)", got)
	}
}

// envProbeProvider writes selected environment variables (and spawn count) to files
// on every extraction so tests can verify package .env overrides end-to-end.
func envProbeProvider(envOutPath, spawnsPath string, keys []string) string {
	quotedKeys := make([]string, len(keys))
	for i, k := range keys {
		quotedKeys[i] = strconv.Quote(k)
	}
	return fmt.Sprintf(`#!/usr/bin/env python3
import json, os, struct, sys

with open(%s, "a") as sf:
    sf.write("x")
    sf.flush()

keys = [%s]
while True:
    header = sys.stdin.buffer.read(28)
    if len(header) < 28:
        break
    magic, request_id, width, height, stride, fmt_code, payload_len = struct.unpack("<7I", header)
    payload = sys.stdin.buffer.read(payload_len)
    if len(payload) != payload_len:
        break
    observed = {k: os.environ.get(k, "") for k in keys}
    with open(%s, "w") as ef:
        json.dump(observed, ef)
    reply = {"request_id": request_id, "status": "passed", "feature_dim": 2, "features": [0.1, 0.2]}
    sys.stdout.write(json.dumps(reply) + "\n")
    sys.stdout.flush()
`, strconv.Quote(spawnsPath), strings.Join(quotedKeys, ", "), strconv.Quote(envOutPath))
}

func readObservedEnv(t *testing.T, path string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read env probe %s: %v", path, err)
	}
	var got map[string]string
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal env probe: %v", err)
	}
	return got
}

// TestExtractLoadsPackageDotEnv verifies that faceextract.Client loads the
// package directory's .env file with the same precedence and failure-handling
// semantics as algorunner.RunnerProcess.
func TestExtractLoadsPackageDotEnv(t *testing.T) {
	keys := []string{
		"ZHULONG_ENABLE_ENROLL_FLIP_TTA",
		"ZHULONG_MIN_FACE_QUALITY",
		"ZHULONG_CUSTOM_QUOTED",
	}

	tests := []struct {
		name           string
		hostEnv        map[string]string
		dotEnvContent  *string
		wantEnv        map[string]string
		wantWarnReason string
	}{
		{
			name: "package dotenv values reach extractor child",
			dotEnvContent: func() *string {
				s := "# enrollment overrides\nZHULONG_ENABLE_ENROLL_FLIP_TTA=0\nZHULONG_MIN_FACE_QUALITY=0.15\nZHULONG_CUSTOM_QUOTED=\"hello world\"\n"
				return &s
			}(),
			wantEnv: map[string]string{
				"ZHULONG_ENABLE_ENROLL_FLIP_TTA": "0",
				"ZHULONG_MIN_FACE_QUALITY":       "0.15",
				"ZHULONG_CUSTOM_QUOTED":          "hello world",
			},
		},
		{
			name: "package dotenv overrides host env",
			hostEnv: map[string]string{
				"ZHULONG_MIN_FACE_QUALITY":       "0.28",
				"ZHULONG_ENABLE_ENROLL_FLIP_TTA": "1",
			},
			dotEnvContent: func() *string {
				s := "ZHULONG_MIN_FACE_QUALITY=0.12\n"
				return &s
			}(),
			wantEnv: map[string]string{
				"ZHULONG_ENABLE_ENROLL_FLIP_TTA": "1",
				"ZHULONG_MIN_FACE_QUALITY":       "0.12",
				"ZHULONG_CUSTOM_QUOTED":          "",
			},
		},
		{
			name: "missing dotenv inherits host env cleanly",
			hostEnv: map[string]string{
				"ZHULONG_MIN_FACE_QUALITY": "0.33",
			},
			wantEnv: map[string]string{
				"ZHULONG_ENABLE_ENROLL_FLIP_TTA": "",
				"ZHULONG_MIN_FACE_QUALITY":       "0.33",
				"ZHULONG_CUSTOM_QUOTED":          "",
			},
		},
		{
			name: "oversized dotenv logs redacted warning and preserves parsed entries",
			dotEnvContent: func() *string {
				s := "ZHULONG_ENABLE_ENROLL_FLIP_TTA=0\nZHULONG_OVERSIZED=" + strings.Repeat("x", 70000) + "\n"
				return &s
			}(),
			wantEnv: map[string]string{
				"ZHULONG_ENABLE_ENROLL_FLIP_TTA": "0",
				"ZHULONG_MIN_FACE_QUALITY":       "",
				"ZHULONG_CUSTOM_QUOTED":          "",
			},
			wantWarnReason: "parse_error",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range keys {
				t.Setenv(k, tc.hostEnv[k])
			}

			probeDir := t.TempDir()
			envOut := filepath.Join(probeDir, "env.json")
			spawns := filepath.Join(probeDir, "spawns")
			entry := stubEntry(t, envProbeProvider(envOut, spawns, keys))
			if tc.dotEnvContent != nil {
				envPath := filepath.Join(filepath.Dir(entry), ".env")
				if err := os.WriteFile(envPath, []byte(*tc.dotEnvContent), 0o644); err != nil {
					t.Fatalf("write .env: %v", err)
				}
			}

			core, observed := observer.New(zapcore.WarnLevel)
			client := newClient(t, faceextract.Options{
				Entry:  staticEntry(entry),
				Logger: zap.New(core),
			})

			if _, err := client.Extract(context.Background(), validFrame()); err != nil {
				t.Fatalf("Extract: %v", err)
			}

			got := readObservedEnv(t, envOut)
			for k, want := range tc.wantEnv {
				if got[k] != want {
					t.Errorf("child env %s = %q, want %q", k, got[k], want)
				}
			}

			if tc.wantWarnReason != "" {
				var matched bool
				for _, entry := range observed.All() {
					fields := entry.ContextMap()
					if fields["reason"] == tc.wantWarnReason {
						matched = true
						if _, hasPath := fields["path"]; hasPath {
							t.Error("dotenv warning must not expose the package path")
						}
					}
				}
				if !matched {
					t.Fatalf("expected warning with reason %q, observed: %+v", tc.wantWarnReason, observed.All())
				}
			}
		})
	}
}

// TestExtractRetiresProcessWhenDotEnvChanges ensures editing or adding a package
// .env file retires the hot child so new overrides take effect immediately instead
// of waiting out the idle timeout.
func TestExtractRetiresProcessWhenDotEnvChanges(t *testing.T) {
	keys := []string{"ZHULONG_MIN_FACE_QUALITY"}
	t.Setenv("ZHULONG_MIN_FACE_QUALITY", "")

	probeDir := t.TempDir()
	envOut := filepath.Join(probeDir, "env.json")
	spawns := filepath.Join(probeDir, "spawns")
	entry := stubEntry(t, envProbeProvider(envOut, spawns, keys))
	envPath := filepath.Join(filepath.Dir(entry), ".env")

	writeEnv := func(val string, offset time.Duration) {
		if err := os.WriteFile(envPath, []byte("ZHULONG_MIN_FACE_QUALITY="+val+"\n"), 0o644); err != nil {
			t.Fatalf("write .env: %v", err)
		}
		ts := time.Now().Add(offset)
		if err := os.Chtimes(envPath, ts, ts); err != nil {
			t.Fatalf("chtimes .env: %v", err)
		}
	}

	writeEnv("0.20", time.Millisecond)
	client := newClient(t, faceextract.Options{Entry: staticEntry(entry)})

	if _, err := client.Extract(context.Background(), validFrame()); err != nil {
		t.Fatalf("first Extract: %v", err)
	}
	if got := readObservedEnv(t, envOut)["ZHULONG_MIN_FACE_QUALITY"]; got != "0.20" {
		t.Fatalf("first child env = %q, want 0.20", got)
	}
	if got := countSpawns(t, spawns); got != 1 {
		t.Fatalf("spawns after first extract = %d, want 1", got)
	}

	writeEnv("0.35", 10*time.Millisecond)
	if _, err := client.Extract(context.Background(), validFrame()); err != nil {
		t.Fatalf("second Extract after .env update: %v", err)
	}
	if got := readObservedEnv(t, envOut)["ZHULONG_MIN_FACE_QUALITY"]; got != "0.35" {
		t.Fatalf("second child env = %q, want 0.35", got)
	}
	if got := countSpawns(t, spawns); got != 2 {
		t.Fatalf("spawns after .env update = %d, want 2", got)
	}
}

// TestExtractRetiresProcessOnDotEnvAddAndRemove verifies adding a .env file to a
// child started without one and deleting an existing .env both force a respawn.
func TestExtractRetiresProcessOnDotEnvAddAndRemove(t *testing.T) {
	keys := []string{"ZHULONG_MIN_FACE_QUALITY"}
	t.Setenv("ZHULONG_MIN_FACE_QUALITY", "")

	probeDir := t.TempDir()
	envOut := filepath.Join(probeDir, "env.json")
	spawns := filepath.Join(probeDir, "spawns")
	entry := stubEntry(t, envProbeProvider(envOut, spawns, keys))
	envPath := filepath.Join(filepath.Dir(entry), ".env")

	client := newClient(t, faceextract.Options{Entry: staticEntry(entry)})

	// 1. No .env initially.
	if _, err := client.Extract(context.Background(), validFrame()); err != nil {
		t.Fatalf("initial Extract: %v", err)
	}
	if got := readObservedEnv(t, envOut)["ZHULONG_MIN_FACE_QUALITY"]; got != "" {
		t.Fatalf("initial env = %q, want empty", got)
	}
	if got := countSpawns(t, spawns); got != 1 {
		t.Fatalf("spawns = %d, want 1", got)
	}

	// 2. Add .env while child is hot.
	if err := os.WriteFile(envPath, []byte("ZHULONG_MIN_FACE_QUALITY=0.42\n"), 0o644); err != nil {
		t.Fatalf("write .env: %v", err)
	}
	if _, err := client.Extract(context.Background(), validFrame()); err != nil {
		t.Fatalf("Extract after .env add: %v", err)
	}
	if got := readObservedEnv(t, envOut)["ZHULONG_MIN_FACE_QUALITY"]; got != "0.42" {
		t.Fatalf("env after add = %q, want 0.42", got)
	}
	if got := countSpawns(t, spawns); got != 2 {
		t.Fatalf("spawns after add = %d, want 2", got)
	}

	// 3. Remove .env while child is hot.
	if err := os.Remove(envPath); err != nil {
		t.Fatalf("remove .env: %v", err)
	}
	if _, err := client.Extract(context.Background(), validFrame()); err != nil {
		t.Fatalf("Extract after .env remove: %v", err)
	}
	if got := readObservedEnv(t, envOut)["ZHULONG_MIN_FACE_QUALITY"]; got != "" {
		t.Fatalf("env after remove = %q, want empty", got)
	}
	if got := countSpawns(t, spawns); got != 3 {
		t.Fatalf("spawns after remove = %d, want 3", got)
	}
}

// TestExtractQueuedCallerRespectsContext verifies a waiter blocked behind an
// in-flight request exits promptly when its own ctx expires.
func TestExtractQueuedCallerRespectsContext(t *testing.T) {
	dir := t.TempDir()
	startedFile := filepath.Join(dir, "started")
	body := fmt.Sprintf(`#!/usr/bin/env python3
import json, struct, sys, time
while True:
    header = sys.stdin.buffer.read(28)
    if len(header) < 28:
        break
    magic, request_id, w, h, stride, fmt_code, payload_len = struct.unpack("<7I", header)
    sys.stdin.buffer.read(payload_len)
    with open(%s, "w") as f:
        f.write("1")
        f.flush()
    time.sleep(0.6)
    reply = {"request_id": request_id, "status": "passed", "feature_dim": 2, "features": [0.1, 0.2]}
    sys.stdout.write(json.dumps(reply) + "\n")
    sys.stdout.flush()
`, strconv.Quote(startedFile))
	client := newClient(t, faceextract.Options{Entry: staticEntry(stubEntry(t, body))})

	firstErr := make(chan error, 1)
	go func() {
		_, err := client.Extract(context.Background(), validFrame())
		firstErr <- err
	}()

	waitUntil(t, 3*time.Second, "first request to reach child", func() bool {
		_, err := os.Stat(startedFile)
		return err == nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	queuedStart := time.Now()
	_, err := client.Extract(ctx, validFrame())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued extract err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(queuedStart); elapsed > 400*time.Millisecond {
		t.Fatalf("queued extract ignored ctx deadline, waited %s", elapsed)
	}
	if err := <-firstErr; err != nil {
		t.Fatalf("first extract failed: %v", err)
	}
}

// TestExtractConcurrentAndCloseInFlight exercises concurrency-1 serialization and
// Close() while a request is in flight under -race.
func TestExtractConcurrentAndCloseInFlight(t *testing.T) {
	dir := t.TempDir()
	spawns := filepath.Join(dir, "spawns")
	entry := stubEntry(t, echoProviderWith(echoOpts{
		dim:        2,
		status:     "passed",
		spawnsPath: spawns,
	}))
	client := faceextract.New(faceextract.Options{
		Entry:          staticEntry(entry),
		RequestTimeout: 5 * time.Second,
		IdleTimeout:    time.Minute,
	})

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := client.Extract(context.Background(), validFrame())
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent extract failed: %v", err)
		}
	}
	if got := countSpawns(t, spawns); got != 1 {
		t.Fatalf("concurrent extracts spawned %d processes, want 1", got)
	}

	// Start a slow request and call Close() while it is in flight.
	slowStarted := filepath.Join(dir, "slow_started")
	slowBody := fmt.Sprintf(`#!/usr/bin/env python3
import json, struct, sys, time
header = sys.stdin.buffer.read(28)
magic, request_id, w, h, stride, fmt_code, payload_len = struct.unpack("<7I", header)
sys.stdin.buffer.read(payload_len)
with open(%s, "w") as f:
    f.write("1")
    f.flush()
time.sleep(0.25)
reply = {"request_id": request_id, "status": "passed", "feature_dim": 2, "features": [0.3, 0.4]}
sys.stdout.write(json.dumps(reply) + "\n")
sys.stdout.flush()
`, strconv.Quote(slowStarted))
	slowClient := faceextract.New(faceextract.Options{
		Entry:          staticEntry(stubEntry(t, slowBody)),
		RequestTimeout: 5 * time.Second,
		IdleTimeout:    time.Minute,
	})
	extractErr := make(chan error, 1)
	go func() {
		_, err := slowClient.Extract(context.Background(), validFrame())
		extractErr <- err
	}()
	waitUntil(t, 3*time.Second, "slow request to start", func() bool {
		_, err := os.Stat(slowStarted)
		return err == nil
	})
	if err := slowClient.Close(); err != nil {
		t.Fatalf("close during in-flight request: %v", err)
	}
	if err := <-extractErr; err != nil {
		t.Fatalf("in-flight request should finish cleanly before Close returns, got %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("close client: %v", err)
	}
}

// processAlive reports whether pid still exists (zombies count as existing).
func processAlive(pid int) error {
	return syscall.Kill(pid, 0)
}

func countSpawns(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatalf("read spawn counter: %v", err)
	}
	return len(strings.TrimSpace(string(data)))
}
