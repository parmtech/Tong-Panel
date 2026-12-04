package api

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/parmtech/tong-panel/internal/auth"
)

type httpLimitFileService struct {
	writeCalls   int
	tenantID     string
	relative     string
	maxBytes     int64
	readBytes    int64
	writeErr     error
	published    bool
}

func (f *httpLimitFileService) ListForTenant(string, string, int) ([]TenantFileEntry, error) {
	return nil, nil
}

func (f *httpLimitFileService) ReadForTenant(string, string, int64) ([]byte, error) {
	return nil, nil
}

func (f *httpLimitFileService) WriteNewForTenant(tenantID, relative string, content io.Reader, maxBytes int64) (int64, error) {
	f.writeCalls++
	f.tenantID = tenantID
	f.relative = relative
	f.maxBytes = maxBytes
	f.readBytes, f.writeErr = io.Copy(io.Discard, content)
	if f.writeErr == nil {
		f.published = true
	}
	return f.readBytes, f.writeErr
}

func (f *httpLimitFileService) RemoveForTenant(string, string) (int64, error) {
	return 0, nil
}

type httpLimitQuota struct {
	reserveCalls int
	tenantID     string
	bytes        int64
	reservation  *httpLimitReservation
}

func (q *httpLimitQuota) Reserve(tenantID string, bytes int64) (FileQuotaReservation, error) {
	q.reserveCalls++
	q.tenantID = tenantID
	q.bytes = bytes
	q.reservation = &httpLimitReservation{}
	return q.reservation, nil
}

func (*httpLimitQuota) RemoveUsed(string, int64) error { return nil }

type httpLimitReservation struct {
	commitCalls  int
	releaseCalls int
	actualBytes  int64
}

func (r *httpLimitReservation) Commit(actualBytes int64) error {
	r.commitCalls++
	r.actualBytes = actualBytes
	return nil
}

func (r *httpLimitReservation) Release() error {
	r.releaseCalls++
	return nil
}

type httpLimitMutationBarrier struct {
	acquireCalls int
	releaseCalls int
	tenantID     string
}

func (b *httpLimitMutationBarrier) Acquire(_ context.Context, tenantID string, _ bool) (func(), error) {
	b.acquireCalls++
	b.tenantID = tenantID
	return func() { b.releaseCalls++ }, nil
}

type httpLimitStream struct {
	remaining int64
}

func (r *httpLimitStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.remaining == 0 {
		return 0, io.EOF
	}
	n := len(p)
	if int64(n) > r.remaining {
		n = int(r.remaining)
	}
	clear(p[:n])
	r.remaining -= int64(n)
	return n, nil
}

func TestFilesWriteAPIRejectsUnknownLengthOverflowAndReleasesReservation(t *testing.T) {
	s, _, _, token, csrf := setupCookieAPI(t)
	files := &httpLimitFileService{}
	quota := &httpLimitQuota{}
	barrier := &httpLimitMutationBarrier{}
	s.Files = files
	s.FileQuota = quota
	s.FileMutationBarrier = barrier

	body := &httpLimitStream{remaining: maxAPIFilesWriteBytes + 1}
	req := httptest.NewRequest(http.MethodPost, "https://panel.test/api/v1/files/content?path=overflow.txt", nil)
	req.Body = io.NopCloser(body)
	req.ContentLength = -1
	req.TransferEncoding = []string{"chunked"}
	req.TLS = &tls.ConnectionState{}
	req.AddCookie(&http.Cookie{Name: auth.BrowserCookieName, Value: token})
	req.Header.Set("X-CSRF-Token", csrf)
	req.Header.Set("Origin", "https://panel.test")
	req.Header.Set("Content-Type", "application/octet-stream")
	if req.ContentLength != -1 {
		t.Fatalf("request ContentLength=%d, want unknown length (-1)", req.ContentLength)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("overflow upload status=%d body=%s; want %d", rec.Code, rec.Body.String(), http.StatusRequestEntityTooLarge)
	}
	var response struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("overflow response is not JSON: %v; body=%s", err, rec.Body.String())
	}
	if response.Error.Code != "file_limit_exceeded" {
		t.Fatalf("overflow error code=%q, want file_limit_exceeded", response.Error.Code)
	}
	if quota.reserveCalls != 1 || quota.tenantID != "tenant-a" || quota.bytes != maxAPIFilesWriteBytes {
		t.Fatalf("quota reservation calls=%d tenant=%q bytes=%d; want one max-size reservation for tenant-a", quota.reserveCalls, quota.tenantID, quota.bytes)
	}
	if quota.reservation == nil {
		t.Fatal("quota reservation was not returned")
	}
	if quota.reservation.releaseCalls != 1 || quota.reservation.commitCalls != 0 {
		t.Fatalf("reservation release=%d commit=%d; want exactly one release and no commit", quota.reservation.releaseCalls, quota.reservation.commitCalls)
	}
	if files.writeCalls != 1 || files.tenantID != "tenant-a" || files.relative != "overflow.txt" || files.maxBytes != maxAPIFilesWriteBytes {
		t.Fatalf("file write calls=%d tenant=%q path=%q maxBytes=%d", files.writeCalls, files.tenantID, files.relative, files.maxBytes)
	}
	if files.writeErr == nil || files.published {
		t.Fatalf("overflow write error=%v published=%t; want read failure and no publication", files.writeErr, files.published)
	}
	if files.readBytes != maxAPIFilesWriteBytes {
		t.Fatalf("service consumed %d bytes, want exactly the %d-byte cap", files.readBytes, maxAPIFilesWriteBytes)
	}
	if barrier.acquireCalls != 1 || barrier.releaseCalls != 1 || barrier.tenantID != "tenant-a" {
		t.Fatalf("mutation barrier acquire=%d release=%d tenant=%q", barrier.acquireCalls, barrier.releaseCalls, barrier.tenantID)
	}
	if body.remaining != 0 {
		t.Fatalf("stream has %d bytes remaining; expected the one-byte overflow probe to be consumed", body.remaining)
	}
}
