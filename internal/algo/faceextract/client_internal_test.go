package faceextract

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestIdleTimeoutFromEnv(t *testing.T) {
	tests := []struct {
		name string
		val  string
		want time.Duration
	}{
		{name: "empty uses default", val: "", want: DefaultIdleTimeout},
		{name: "valid seconds", val: "15", want: 15 * time.Second},
		{name: "zero uses default", val: "0", want: DefaultIdleTimeout},
		{name: "negative uses default", val: "-5", want: DefaultIdleTimeout},
		{name: "non-numeric uses default", val: "abc", want: DefaultIdleTimeout},
		{name: "overflow uses default", val: "9223372037", want: DefaultIdleTimeout},
		{name: "max valid seconds", val: fmt.Sprintf("%d", math.MaxInt64/int64(time.Second)), want: time.Duration(math.MaxInt64/int64(time.Second)) * time.Second},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(IdleTimeoutEnv, tc.val)
			if got := idleTimeoutFromEnv(); got != tc.want {
				t.Fatalf("idleTimeoutFromEnv(%q) = %v, want %v", tc.val, got, tc.want)
			}
		})
	}
}

func TestReadReplyLineBoundaries(t *testing.T) {
	t.Run("exact limit accepted", func(t *testing.T) {
		payload := strings.Repeat("a", 63) + "\n"
		got, err := readReplyLine(bufio.NewReader(strings.NewReader(payload)), 64)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != strings.Repeat("a", 63) {
			t.Fatalf("len = %d, want 63", len(got))
		}
	})

	t.Run("one byte over limit rejected", func(t *testing.T) {
		payload := strings.Repeat("a", 64) + "\n"
		_, err := readReplyLine(bufio.NewReader(strings.NewReader(payload)), 64)
		if !errors.Is(err, errReplyTooLong) {
			t.Fatalf("err = %v, want errReplyTooLong", err)
		}
	})

	t.Run("CRLF trimmed cleanly", func(t *testing.T) {
		got, err := readReplyLine(bufio.NewReader(strings.NewReader("{\"ok\":true}\r\n")), 64)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != `{"ok":true}` {
			t.Fatalf("got %q, want %q", got, `{"ok":true}`)
		}
	})

	t.Run("partial line before EOF fails", func(t *testing.T) {
		_, err := readReplyLine(bufio.NewReader(strings.NewReader(`{"request_id":1`)), 64)
		if !errors.Is(err, io.EOF) {
			t.Fatalf("err = %v, want io.EOF", err)
		}
	})
}

func TestParseReplyEdgeCases(t *testing.T) {
	t.Run("unknown status is desync", func(t *testing.T) {
		_, err := parseReply(`{"request_id":7,"status":"ok","feature_dim":2,"features":[0.1,0.2]}`, 7)
		if !errors.Is(err, ErrInternal) || !errors.Is(err, errProtocolDesync) {
			t.Fatalf("err = %v, want ErrInternal+errProtocolDesync", err)
		}
	})

	t.Run("empty status is desync", func(t *testing.T) {
		_, err := parseReply(`{"request_id":7,"code":"NO_FACE_DETECTED"}`, 7)
		if !errors.Is(err, ErrInternal) || !errors.Is(err, errProtocolDesync) {
			t.Fatalf("err = %v, want ErrInternal+errProtocolDesync", err)
		}
	})

	t.Run("failed with unknown code is desync", func(t *testing.T) {
		_, err := parseReply(`{"request_id":7,"status":"failed","code":"SOMETHING_NEW"}`, 7)
		if !errors.Is(err, ErrInternal) || !errors.Is(err, errProtocolDesync) {
			t.Fatalf("err = %v, want ErrInternal+errProtocolDesync", err)
		}
		if !strings.Contains(err.Error(), "failed") {
			t.Fatalf("expected status fallback detail in %q", err.Error())
		}
	})

	t.Run("feature count mismatch is desync", func(t *testing.T) {
		_, err := parseReply(`{"request_id":7,"status":"passed","feature_dim":3,"features":[0.1,0.2]}`, 7)
		if !errors.Is(err, ErrInternal) || !errors.Is(err, errProtocolDesync) {
			t.Fatalf("err = %v, want ErrInternal+errProtocolDesync", err)
		}
	})
}

func TestStartFailureClassification(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		wantTop error
	}{
		{name: "not exist", err: fs.ErrNotExist, wantTop: ErrEntry},
		{name: "permission", err: fs.ErrPermission, wantTop: ErrEntry},
		{name: "enoexec", err: syscall.ENOEXEC, wantTop: ErrEntry},
		{name: "etxtbsy transient", err: syscall.ETXTBSY, wantTop: ErrInternal},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := startFailure(tc.err)
			if !errors.Is(got, tc.wantTop) {
				t.Fatalf("errors.Is(%v, %v) = false", got, tc.wantTop)
			}
			if !errors.Is(got, tc.err) {
				t.Fatalf("errors.Is(%v, %v) = false (must preserve %%w chain)", got, tc.err)
			}
		})
	}
}

func TestValidateFrameAndWriteFrame(t *testing.T) {
	t.Run("dimensions exceeding maxDimension rejected", func(t *testing.T) {
		f := Frame{Width: maxDimension + 1, Height: 1, Format: FormatRGB24}
		if err := validateFrame(f); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("err = %v, want ErrInvalidArgument", err)
		}
		f = Frame{Width: 1, Height: maxDimension + 1, Format: FormatRGB24}
		if err := validateFrame(f); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("err = %v, want ErrInvalidArgument", err)
		}
	})

	t.Run("payload exceeding uint32 limit rejected", func(t *testing.T) {
		f := Frame{
			Width:  1,
			Height: 2,
			Stride: math.MaxUint32,
			Format: FormatRGB24,
		}
		err := validateFrame(f)
		if !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("err = %v, want ErrInvalidArgument", err)
		}
		if !strings.Contains(err.Error(), "uint32 protocol limit") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("writeFrame defaults zero stride and writes BGR24 header", func(t *testing.T) {
		var buf bytes.Buffer
		pixels := make([]byte, 4*3*3)
		f := Frame{Width: 4, Height: 3, Format: FormatBGR24, Pixels: pixels}
		if err := validateFrame(f); err != nil {
			t.Fatalf("validateFrame: %v", err)
		}
		if err := writeFrame(&buf, 42, f); err != nil {
			t.Fatalf("writeFrame: %v", err)
		}
		if buf.Len() != headerBytes+len(pixels) {
			t.Fatalf("len = %d, want %d", buf.Len(), headerBytes+len(pixels))
		}
	})
}

func TestResolveEntryAndFingerprintErrorsWrap(t *testing.T) {
	sentinel := errors.New("missing entry sentinel")
	c := New(Options{
		Entry: func(context.Context) (string, error) {
			return "", sentinel
		},
	})
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("close client: %v", err)
		}
	})

	_, err := c.Extract(context.Background(), Frame{
		Width: 1, Height: 1, Format: FormatRGB24, Pixels: []byte{1, 2, 3},
	})
	if !errors.Is(err, ErrEntry) || !errors.Is(err, sentinel) {
		t.Fatalf("err = %v, want ErrEntry wrapping sentinel", err)
	}

	nilClient := New(Options{})
	t.Cleanup(func() {
		if err := nilClient.Close(); err != nil {
			t.Errorf("close nilClient: %v", err)
		}
	})
	if _, err := nilClient.Extract(context.Background(), Frame{
		Width: 1, Height: 1, Format: FormatRGB24, Pixels: []byte{1, 2, 3},
	}); !errors.Is(err, ErrEntry) {
		t.Fatalf("err = %v, want ErrEntry for nil Entry resolver", err)
	}

	missingPath := t.TempDir() + "/does-not-exist"
	missingClient := New(Options{
		Entry: func(context.Context) (string, error) { return missingPath, nil },
	})
	t.Cleanup(func() {
		if err := missingClient.Close(); err != nil {
			t.Errorf("close missingClient: %v", err)
		}
	})
	_, err = missingClient.Extract(context.Background(), Frame{
		Width: 1, Height: 1, Format: FormatRGB24, Pixels: []byte{1, 2, 3},
	})
	if !errors.Is(err, ErrEntry) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("err = %v, want ErrEntry wrapping os.ErrNotExist", err)
	}
}
