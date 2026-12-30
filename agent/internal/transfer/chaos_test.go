package transfer

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TBS093A/xgpu-agent/agent/internal/protocol"
)

// TestChaosDownloadRecoversFromDroppedConnectionsViaRange simulates abrupt TCP connection resets
// mid-stream on the first two attempts and verifies Range-based resume produces an exact file.
func TestChaosDownloadRecoversFromDroppedConnectionsViaRange(t *testing.T) {
	payload := bytes.Repeat([]byte("XGPU-CHAOS-MODEL-SHARD-0123456789abcdef"), 2048) // ~80 KiB
	var attempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		start := 0
		if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
			rawStart := strings.TrimSuffix(strings.TrimPrefix(rng, "bytes="), "-")
			if parsed, err := strconv.Atoi(rawStart); err == nil && parsed >= 0 && parsed < len(payload) {
				start = parsed
			}
		}
		remaining := payload[start:]
		if start > 0 {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(payload)-1, len(payload)))
			w.Header().Set("Content-Length", strconv.Itoa(len(remaining)))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
		}

		// First two requests abruptly sever the TCP connection after flushing a partial chunk.
		if n <= 2 {
			cut := min(len(remaining), 16384)
			_, _ = w.Write(remaining[:cut])
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
			return
		}
		_, _ = w.Write(remaining)
	}))
	defer srv.Close()

	dest := filepath.Join(t.TempDir(), "weights.safetensors")
	client := &HTTP{Client: srv.Client(), Retries: 4, StallTimeout: 5 * time.Second}
	if err := client.Download(context.Background(), srv.URL+"/weights.safetensors", dest); err != nil {
		t.Fatalf("expected chaos download to recover via Range resume, got error: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("read downloaded file: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("resumed payload mismatch: got %d bytes, want %d bytes", len(got), len(payload))
	}
	if attempts.Load() < 3 {
		t.Fatalf("expected at least 3 attempts across chaos drops, got %d", attempts.Load())
	}
}

// TestChaosUploadRecoversFromInterruptedConnectionAnd503 verifies presigned POST uploads retry
// cleanly when the first request is cut mid-socket and the second returns HTTP 503.
func TestChaosUploadRecoversFromInterruptedConnectionAnd503(t *testing.T) {
	var attempts atomic.Int32
	var received []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
		}
		if n == 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		mr, err := r.MultipartReader()
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if part.FormName() == "file" {
				received, _ = io.ReadAll(part)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	src := filepath.Join(t.TempDir(), "checkpoint.safetensors")
	want := []byte("checkpoint-payload-survives-network-chaos")
	if err := os.WriteFile(src, want, 0o600); err != nil {
		t.Fatal(err)
	}

	client := &HTTP{Client: srv.Client(), Retries: 4, StallTimeout: 5 * time.Second}
	target := protocol.UploadTarget{URL: srv.URL, Fields: map[string]string{"policy": "p"}}
	if err := client.Upload(context.Background(), target, "out/checkpoint.safetensors", src); err != nil {
		t.Fatalf("expected upload to survive chaos drop + 503, got: %v", err)
	}
	if !bytes.Equal(received, want) {
		t.Fatalf("uploaded payload mismatch: got %q, want %q", received, want)
	}
}

// TestChaosDownloadFailsClosedOnUnwritableDestination verifies disk/permission errors fail cleanly
// without leaving a corrupted final file at dest.
func TestChaosDownloadFailsClosedOnUnwritableDestination(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("valid-artifact-bytes"))
	}))
	defer srv.Close()

	// Point dest inside a regular file (impossible parent directory -> guaranteed write failure on Linux & Windows).
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(blocker, "artifact.bin")

	client := &HTTP{Client: srv.Client(), Retries: 1, StallTimeout: 5 * time.Second}
	if err := client.Download(context.Background(), srv.URL+"/artifact.bin", dest); err == nil {
		t.Fatalf("expected unwritable destination to fail")
	}
	if _, statErr := os.Stat(dest); statErr == nil {
		t.Fatalf("corrupted final file must not exist at %s", dest)
	}
}
