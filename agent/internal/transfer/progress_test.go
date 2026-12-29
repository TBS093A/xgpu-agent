package transfer

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

func TestDownloadReportsProgressViaContext(t *testing.T) {
	payload := bytes.Repeat([]byte("xgpu-model-weights"), 8192)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	var mu sync.Mutex
	var events [][2]int64
	ctx := WithProgress(context.Background(), func(downloaded, total int64) {
		mu.Lock()
		events = append(events, [2]int64{downloaded, total})
		mu.Unlock()
	})

	dest := filepath.Join(t.TempDir(), "weights.bin")
	h := NewHTTP()
	if err := h.Download(ctx, srv.URL+"/weights.bin", dest); err != nil {
		t.Fatalf("download failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) < 2 {
		t.Fatalf("expected at least 2 progress callbacks, got %d", len(events))
	}
	last := events[len(events)-1]
	if last[0] != int64(len(payload)) || last[1] != int64(len(payload)) {
		t.Fatalf("expected final progress (%d/%d), got (%d/%d)", len(payload), len(payload), last[0], last[1])
	}
}
