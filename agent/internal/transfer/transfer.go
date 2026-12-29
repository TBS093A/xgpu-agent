// Package transfer moves files over presigned URLs: download with GET, upload with a presigned
// POST form, the full log with a presigned PUT.
package transfer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/TBS093A/xgpu-agent/agent/internal/protocol"
)

// HTTPStatusError is returned when object storage rejects a request with HTTP >= 300.
type HTTPStatusError struct {
	Status int
}

func (e *HTTPStatusError) Error() string { return fmt.Sprintf("HTTP %d", e.Status) }

// IsAuthOrExpired reports whether err indicates an expired or rejected presigned signature (401/403).
func IsAuthOrExpired(err error) bool {
	var statusErr *HTTPStatusError
	return errors.As(err, &statusErr) && (statusErr.Status == http.StatusUnauthorized || statusErr.Status == http.StatusForbidden)
}

type Transfer interface {
	Download(ctx context.Context, url, dest string) error
	Upload(ctx context.Context, target protocol.UploadTarget, key, source string) error
	Put(ctx context.Context, url, source string) error
}

// ProgressFunc reports cumulative bytes downloaded and total expected bytes (-1 when unknown).
type ProgressFunc func(downloaded, total int64)

type progressCtxKey struct{}

// WithProgress attaches a download progress callback to ctx without altering the Transfer interface.
func WithProgress(ctx context.Context, fn ProgressFunc) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, progressCtxKey{}, fn)
}

func progressFromContext(ctx context.Context) ProgressFunc {
	if fn, ok := ctx.Value(progressCtxKey{}).(ProgressFunc); ok {
		return fn
	}
	return nil
}

type progressReader struct {
	src        io.Reader
	downloaded int64
	total      int64
	fn         ProgressFunc
	minStep    time.Duration
	lastEmit   time.Time
	lastPct    int
}

func (r *progressReader) Read(p []byte) (int, error) {
	n, err := r.src.Read(p)
	if n > 0 {
		r.downloaded += int64(n)
		r.maybeEmit(false)
	}
	if err == io.EOF {
		r.maybeEmit(true)
	}
	return n, err
}

func (r *progressReader) maybeEmit(force bool) {
	now := time.Now()
	pct := -1
	if r.total > 0 {
		pct = int(min(100, (r.downloaded*100)/r.total))
	}
	if !force {
		pctJump := pct >= 0 && pct-r.lastPct >= 5
		if !r.lastEmit.IsZero() && !pctJump && now.Sub(r.lastEmit) < r.minStep {
			return
		}
	}
	r.lastEmit = now
	if pct >= 0 {
		r.lastPct = pct
	}
	r.fn(r.downloaded, r.total)
}

// FormFields are the policy fields plus the object key ("key" wins over a ${filename} template).
func FormFields(target protocol.UploadTarget, key string) map[string]string {
	fields := make(map[string]string, len(target.Fields)+1)
	for k, v := range target.Fields {
		fields[k] = v
	}
	fields["key"] = key
	return fields
}

type HTTP struct {
	Client       *http.Client
	Retries      int
	StallTimeout time.Duration
}

// NewHTTP builds a transfer client tuned for multi-GB model/dataset artifacts:
// transport-level connect/TLS/header timeouts protect against hung servers without
// imposing a hard wall-clock ceiling on streaming large bodies, while StallTimeout
// aborts stalled streams so Range-based retries can resume cleanly.
func NewHTTP() *HTTP {
	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   30 * time.Second,
		ResponseHeaderTimeout: 2 * time.Minute,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &HTTP{
		Client:       &http.Client{Transport: transport},
		Retries:      5,
		StallTimeout: 2 * time.Minute,
	}
}

// retry runs send until it succeeds, fails with a 4xx, or used up the retries.
func (t *HTTP) retry(ctx context.Context, what string, send func() (*http.Response, error)) error {
	var err error
	for try := 1; try <= t.Retries; try++ {
		var resp *http.Response
		resp, err = send()
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			if resp.StatusCode < 300 {
				return nil
			}
			err = &HTTPStatusError{Status: resp.StatusCode}
			if resp.StatusCode < 500 {
				break
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if try < t.Retries {
			slog.Warn("transfer failed, retrying", "what", what, "error", err)
		}
	}
	return fmt.Errorf("%s failed: %w", what, err)
}

func (t *HTTP) Download(ctx context.Context, url, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	partial := dest + ".part"
	what := "download of " + filepath.Base(dest)
	for try := 1; ; try++ {
		err := t.download(ctx, url, partial)
		if err == nil {
			return renameSettled(ctx, partial, dest, renameAttempts, renamePause)
		}
		var statusErr *HTTPStatusError
		nonRetryable4xx := errors.As(err, &statusErr) && statusErr.Status < 500 && statusErr.Status != http.StatusRequestedRangeNotSatisfiable
		if try >= t.Retries || ctx.Err() != nil || nonRetryable4xx {
			_ = os.Remove(partial)
			return fmt.Errorf("%s failed: %w", what, err)
		}
		slog.Warn("transfer failed, retrying", "what", what, "error", err)
	}
}

// On Windows an antivirus or the search indexer opens a file it sees written, so renaming a
// fresh download can fail for a moment with a sharing violation; it is retried for ~15 s.
const (
	renameAttempts = 30
	renamePause    = 500 * time.Millisecond
)

var rename = os.Rename

// renameSettled renames from to to, retrying while the rename fails (another process still
// holds the file) up to attempts times, pause apart.
func renameSettled(ctx context.Context, from, to string, attempts int, pause time.Duration) error {
	var err error
	for try := 1; ; try++ {
		if err = rename(from, to); err == nil || try >= attempts {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(pause):
		}
	}
}

func (t *HTTP) download(ctx context.Context, url, partial string) error {
	var offset int64
	if info, err := os.Stat(partial); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
		offset = info.Size()
	}
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := t.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && offset > 0 {
		_ = os.Remove(partial)
		return fmt.Errorf("range resume reset: %w", &HTTPStatusError{Status: resp.StatusCode})
	}
	if resp.StatusCode >= 300 {
		return &HTTPStatusError{Status: resp.StatusCode}
	}

	var file *os.File
	var startOffset int64
	if offset > 0 && resp.StatusCode == http.StatusPartialContent {
		file, err = os.OpenFile(partial, os.O_WRONLY|os.O_APPEND, 0o644)
		startOffset = offset
	} else {
		file, err = os.Create(partial)
	}
	if err != nil {
		return err
	}
	var body io.Reader = resp.Body
	if cb := progressFromContext(ctx); cb != nil {
		total := resp.ContentLength
		if total > 0 && startOffset > 0 {
			total += startOffset
		}
		pr := &progressReader{
			src:        resp.Body,
			downloaded: startOffset,
			total:      total,
			fn:         cb,
			minStep:    1500 * time.Millisecond,
			lastPct:    -1,
		}
		pr.maybeEmit(true)
		body = pr
	}
	if err = copyWithStallWatchdog(reqCtx, cancel, file, body, t.StallTimeout); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

// copyWithStallWatchdog streams src to dst and cancels the request if zero bytes arrive
// for stallTimeout (disabled when stallTimeout <= 0).
func copyWithStallWatchdog(
	ctx context.Context,
	cancel context.CancelFunc,
	dst io.Writer,
	src io.Reader,
	stallTimeout time.Duration,
) error {
	if stallTimeout <= 0 {
		_, err := io.Copy(dst, src)
		return err
	}
	timer := time.AfterFunc(stallTimeout, cancel)
	defer timer.Stop()
	buf := make([]byte, 256*1024)
	for {
		n, rerr := src.Read(buf)
		if n > 0 {
			timer.Reset(stallTimeout)
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("download stalled or cancelled: %w", rerr)
			}
			return rerr
		}
	}
}

func (t *HTTP) Upload(ctx context.Context, target protocol.UploadTarget, key, source string) error {
	fields := FormFields(target, key)
	return t.retry(ctx, "upload of "+key, func() (*http.Response, error) {
		file, err := os.Open(source)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return nil, err
		}
		head, tail, contentType, err := formParts(fields, filepath.Base(source))
		if err != nil {
			return nil, err
		}
		body := io.MultiReader(bytes.NewReader(head), file, bytes.NewReader(tail))
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.URL, body)
		if err != nil {
			return nil, err
		}
		// a known length: S3 refuses a chunked POST
		req.ContentLength = int64(len(head)) + info.Size() + int64(len(tail))
		req.Header.Set("Content-Type", contentType)
		return t.Client.Do(req)
	})
}

// formParts is the multipart form around the file: the fields first, then the file's header
// (head), and the closing boundary (tail). S3/MinIO need the file as the last part.
func formParts(fields map[string]string, filename string) (head, tail []byte, contentType string, err error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if err = mw.WriteField(k, fields[k]); err != nil {
			return
		}
	}
	if _, err = mw.CreateFormFile("file", filename); err != nil {
		return
	}
	head = append([]byte{}, buf.Bytes()...)
	buf.Reset()
	if err = mw.Close(); err != nil {
		return
	}
	return head, buf.Bytes(), mw.FormDataContentType(), nil
}

func (t *HTTP) Put(ctx context.Context, url, source string) error {
	return t.retry(ctx, "upload of "+filepath.Base(source), func() (*http.Response, error) {
		file, err := os.Open(source)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, file)
		if err != nil {
			return nil, err
		}
		req.ContentLength = info.Size()
		return t.Client.Do(req)
	})
}
