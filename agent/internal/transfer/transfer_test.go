package transfer

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TBS093A/xgpu-agent/agent/internal/protocol"
)

func TestTheKeyOverridesTheFilenameTemplate(t *testing.T) {
	target := protocol.UploadTarget{Fields: map[string]string{"key": "1/renders/job-1/${filename}", "policy": "p"}}
	fields := FormFields(target, "1/renders/job-1/frame_0005.png")
	if fields["key"] != "1/renders/job-1/frame_0005.png" || fields["policy"] != "p" || target.Fields["key"] == fields["key"] {
		t.Fatalf("%v", fields)
	}
}

func TestUploadSendsAFormWithALengthAndTheFileLast(t *testing.T) {
	var got map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength <= 0 || len(r.TransferEncoding) > 0 {
			t.Errorf("length %d, encoding %v: S3 refuses chunked POSTs", r.ContentLength, r.TransferEncoding)
		}
		reader, err := r.MultipartReader()
		if err != nil {
			t.Fatal(err)
		}
		got = map[string]string{}
		last := ""
		for part, err := reader.NextPart(); err == nil; part, err = reader.NextPart() {
			data, _ := io.ReadAll(part)
			got[part.FormName()] = string(data)
			last = part.FormName()
		}
		if last != "file" {
			t.Errorf("the file must be the last part, got %q", last)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	source := filepath.Join(t.TempDir(), "frame.png")
	_ = os.WriteFile(source, []byte("png"), 0o644)
	target := protocol.UploadTarget{URL: server.URL, Fields: map[string]string{"policy": "p"}}
	if err := NewHTTP().Upload(context.Background(), target, "k/frame.png", source); err != nil {
		t.Fatal(err)
	}
	if got["key"] != "k/frame.png" || got["policy"] != "p" || got["file"] != "png" {
		t.Fatalf("%v", got)
	}
}

func TestDownloadRetriesServerErrorsButNotClientErrors(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		switch {
		case r.URL.Path == "/forbidden":
			w.WriteHeader(http.StatusForbidden)
		case n == 1:
			w.WriteHeader(http.StatusBadGateway)
		default:
			_, _ = w.Write([]byte("blend"))
		}
	}))
	defer server.Close()
	dest := filepath.Join(t.TempDir(), "in", "scene.blend")
	if err := NewHTTP().Download(context.Background(), server.URL+"/ok", dest); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(dest); string(data) != "blend" || calls.Load() != 2 {
		t.Fatalf("%q after %d calls", data, calls.Load())
	}
	calls.Store(10)
	if err := NewHTTP().Download(context.Background(), server.URL+"/forbidden", dest+"2"); err == nil || calls.Load() != 11 {
		t.Fatalf("a 403 must fail at once: %v after %d calls", err, calls.Load()-10)
	}
	if _, err := os.Stat(dest + "2.part"); !os.IsNotExist(err) {
		t.Fatal("the partial file stayed")
	}
}

func TestPutSendsTheFile(t *testing.T) {
	var body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		body = r.Method + " " + string(data)
	}))
	defer server.Close()
	source := filepath.Join(t.TempDir(), "attempt.log")
	_ = os.WriteFile(source, []byte("Fra:1\n"), 0o644)
	if err := NewHTTP().Put(context.Background(), server.URL, source); err != nil || body != "PUT Fra:1\n" {
		t.Fatalf("%q %v", body, err)
	}
}

func TestARenameBlockedForAMomentIsRetried(t *testing.T) {
	calls := 0
	rename = func(string, string) error {
		calls++
		if calls < 3 {
			return &os.LinkError{Op: "rename", Err: os.ErrPermission} // a scanner holds the file
		}
		return nil
	}
	t.Cleanup(func() { rename = os.Rename })
	if err := renameSettled(context.Background(), "a.part", "a", 5, 0); err != nil || calls != 3 {
		t.Fatalf("err %v after %d calls", err, calls)
	}
}

func TestARenameStillBlockedGivesUp(t *testing.T) {
	calls := 0
	rename = func(string, string) error { calls++; return os.ErrPermission }
	t.Cleanup(func() { rename = os.Rename })
	if err := renameSettled(context.Background(), "a.part", "a", 4, 0); err == nil || calls != 4 {
		t.Fatalf("err %v after %d calls", err, calls)
	}
}

func TestDownloadResumesPartialFileWithRangeHeader(t *testing.T) {
	const payload = "0123456789abcdefghij"
	var calls atomic.Int32
	var sawRange atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			// Write first 10 bytes then hijack/close connection mid-body to simulate WAN drop.
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(payload[:10]))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, err := hj.Hijack()
				if err == nil {
					_ = conn.Close()
				}
			}
			return
		}
		rng := r.Header.Get("Range")
		sawRange.Store(rng)
		if rng != "bytes=10-" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 10-%d/%d", len(payload)-1, len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte(payload[10:]))
	}))
	defer server.Close()

	dest := filepath.Join(t.TempDir(), "model.safetensors")
	client := NewHTTP()
	client.StallTimeout = 5 * time.Second
	if err := client.Download(context.Background(), server.URL+"/weights", dest); err != nil {
		t.Fatalf("expected Range resume to succeed: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != payload {
		t.Fatalf("got %q want %q", got, payload)
	}
	if calls.Load() != 2 || sawRange.Load() != "bytes=10-" {
		t.Fatalf("expected 2 calls with Range=bytes=10-, got calls=%d range=%v", calls.Load(), sawRange.Load())
	}
}

func TestDownloadAbortsOnStallAndRetries(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("abc"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("fresh-complete"))
	}))
	defer server.Close()

	dest := filepath.Join(t.TempDir(), "weights.bin")
	client := NewHTTP()
	client.StallTimeout = 80 * time.Millisecond
	if err := client.Download(context.Background(), server.URL+"/stalled", dest); err != nil {
		t.Fatalf("expected stall retry to succeed: %v", err)
	}
	got, _ := os.ReadFile(dest)
	if !strings.Contains(string(got), "fresh-complete") || calls.Load() != 2 {
		t.Fatalf("got %q calls=%d", got, calls.Load())
	}
}
