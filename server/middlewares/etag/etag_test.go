/*
 * Copyright (c) 2026 Immanent Tech
 * SPDX-License-Identifier: AGPL-3.0-or-later
 */

package etag

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/zeebo/xxh3"
)

// countingRecorder counts every WriteHeader call so tests can assert the
// middleware forwards the status exactly once; httptest.ResponseRecorder only
// remembers the first call. Its Body buffer is filled as bytes are written,
// which lets handlers observe whether the response is being streamed or
// buffered mid-request.
type countingRecorder struct {
	*httptest.ResponseRecorder
	headerCalls int
}

func newCountingRecorder() *countingRecorder {
	return &countingRecorder{ResponseRecorder: httptest.NewRecorder()}
}

func (r *countingRecorder) WriteHeader(status int) {
	r.headerCalls++
	r.ResponseRecorder.WriteHeader(status)
}

// TestHandlerStreamsWhenHandlerSetsETag verifies the streaming fix: when the
// downstream handler sets its own ETag, hashWriter forwards the response
// directly instead of buffering, so bytes reach the client before the handler
// returns (time-to-first-byte decoupled from handler duration).
func TestHandlerStreamsWhenHandlerSetsETag(t *testing.T) {
	rec := newCountingRecorder()
	h := Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"abc123"`)
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		w.Write([]byte("chunk-1")) //nolint:errcheck

		// With the fix, the first write has already been forwarded to the
		// real ResponseWriter; before the fix everything sat in the buffer.
		if rec.Body.Len() != len("chunk-1") {
			t.Errorf("response was buffered: recorder body has %d bytes mid-handler, want %d",
				rec.Body.Len(), len("chunk-1"))
		}

		w.Write([]byte("chunk-2")) //nolint:errcheck
	}), false)

	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/img-proxy/x", nil))

	if got := rec.Body.String(); got != "chunk-1chunk-2" {
		t.Errorf("body = %q, want %q", got, "chunk-1chunk-2")
	}
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Header().Get("ETag"); got != `"abc123"` {
		t.Errorf("ETag = %q, want %q", got, `"abc123"`)
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Errorf("Cache-Control = %q, want it preserved", got)
	}
	if rec.headerCalls != 1 {
		t.Errorf("WriteHeader called %d times, want exactly 1", rec.headerCalls)
	}
}

// TestHandlerStreams304WhenHandlerSetsETag covers the imgproxy 304 path: the
// handler sets ETag and calls WriteHeader(304); the status must be forwarded
// exactly once, with no body and no re-flush by the middleware.
func TestHandlerStreams304WhenHandlerSetsETag(t *testing.T) {
	rec := newCountingRecorder()
	h := Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"v1"`)
		w.WriteHeader(http.StatusNotModified)
	}), false)

	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/img-proxy/x", nil))

	if rec.Code != http.StatusNotModified {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusNotModified)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("body = %q, want empty", rec.Body.String())
	}
	if got := rec.Header().Get("ETag"); got != `"v1"` {
		t.Errorf("ETag = %q, want %q", got, `"v1"`)
	}
	if rec.headerCalls != 1 {
		t.Errorf("WriteHeader called %d times, want exactly 1", rec.headerCalls)
	}
}

// TestHandlerHashesWhenNoETagSet guards the unchanged buffered path: handlers
// that set no ETag still get one computed from the body, and conditional
// requests still receive a 304.
func TestHandlerHashesWhenNoETagSet(t *testing.T) {
	body := "hello world"
	h := Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(body)) //nolint:errcheck
	}), false)

	rec := newCountingRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))

	if got := rec.Body.String(); got != body {
		t.Fatalf("body = %q, want %q", got, body)
	}
	sum := xxh3.Hash128([]byte(body))
	want := fmt.Sprintf(`"%d-%016x%016x"`, len(body), sum.Hi, sum.Lo)
	if got := rec.Header().Get("ETag"); got != want {
		t.Errorf("ETag = %q, want %q", got, want)
	}

	// Conditional request with the ETag just received must yield a 304.
	rec2 := newCountingRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/x", nil)
	req2.Header.Set("If-None-Match", want)
	h.ServeHTTP(rec2, req2)

	if rec2.Code != http.StatusNotModified {
		t.Errorf("conditional status = %d, want %d", rec2.Code, http.StatusNotModified)
	}
	if rec2.Body.Len() != 0 {
		t.Errorf("conditional body = %q, want empty", rec2.Body.String())
	}
}

// TestHandlerFlushesBytesBufferedBeforeETagSet covers the edge case where the
// handler writes body bytes before setting its ETag: the switch to streaming
// must flush the already-buffered bytes so nothing is lost or reordered.
func TestHandlerFlushesBytesBufferedBeforeETagSet(t *testing.T) {
	rec := newCountingRecorder()
	h := Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("part1")) //nolint:errcheck — buffered, no ETag yet

		w.Header().Set("ETag", `"late"`)

		w.Write([]byte("part2")) //nolint:errcheck — triggers the switch and flush
	}), false)

	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))

	if got := rec.Body.String(); got != "part1part2" {
		t.Errorf("body = %q, want %q (buffered bytes must not be stranded or reordered)", got, "part1part2")
	}
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if rec.headerCalls != 1 {
		t.Errorf("WriteHeader called %d times, want exactly 1", rec.headerCalls)
	}
}

// TestHandlerWriteHeaderForwardsStatusOnceWithETag covers handlers that set
// the ETag and then call WriteHeader explicitly (the shape http.ServeContent
// uses): the guard in WriteHeader must forward the status, switch to
// streaming, and flush anything buffered before the ETag appeared.
func TestHandlerWriteHeaderForwardsStatusOnceWithETag(t *testing.T) {
	t.Run("etag set before WriteHeader", func(t *testing.T) {
		rec := newCountingRecorder()
		h := Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("ETag", `"v1"`)
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("body")) //nolint:errcheck
		}), false)

		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))

		if rec.Code != http.StatusOK {
			t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		if got := rec.Body.String(); got != "body" {
			t.Errorf("body = %q, want %q", got, "body")
		}
		if rec.headerCalls != 1 {
			t.Errorf("WriteHeader called %d times, want exactly 1", rec.headerCalls)
		}
	})

	t.Run("WriteHeader after bytes were buffered", func(t *testing.T) {
		rec := newCountingRecorder()
		h := Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("part1")) //nolint:errcheck — buffered, no ETag yet
			w.Header().Set("ETag", `"late"`)
			w.WriteHeader(http.StatusOK) // must flush "part1" and switch to streaming
			w.Write([]byte("part2"))     //nolint:errcheck
		}), false)

		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))

		if got := rec.Body.String(); got != "part1part2" {
			t.Errorf("body = %q, want %q", got, "part1part2")
		}
		if rec.Code != http.StatusOK {
			t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		if rec.headerCalls != 1 {
			t.Errorf("WriteHeader called %d times, want exactly 1", rec.headerCalls)
		}
	})
}

// TestHandlerBuffersErrorResponsesWithoutETag guards that error paths (which
// set no ETag) keep the conventional buffered behavior: status and body are
// flushed together after the handler returns, and no ETag is generated.
func TestHandlerBuffersErrorResponsesWithoutETag(t *testing.T) {
	rec := newCountingRecorder()
	h := Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("oops")) //nolint:errcheck
	}), false)

	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
	if got := rec.Body.String(); got != "oops" {
		t.Errorf("body = %q, want %q", got, "oops")
	}
	if got := rec.Header().Get("ETag"); got != "" {
		t.Errorf("ETag = %q, want none for error responses", got)
	}
	if rec.headerCalls != 1 {
		t.Errorf("WriteHeader called %d times, want exactly 1", rec.headerCalls)
	}
}

// TestHashWriterResetClearsStreamed guards pooled reuse: reset must clear
// every field, otherwise a recycled hashWriter would skip hashing on the next
// request whose handler sets no ETag.
func TestHashWriterResetClearsStreamed(t *testing.T) {
	hw := &hashWriter{
		rw:       httptest.NewRecorder(),
		buf:      bytes.NewBufferString("leftover"),
		len:      9,
		status:   http.StatusOK,
		streamed: true,
	}

	hw.reset()

	if hw.rw != nil {
		t.Error("rw not cleared")
	}
	if hw.buf.Len() != 0 {
		t.Errorf("buf not cleared: %d bytes remain", hw.buf.Len())
	}
	if hw.len != 0 {
		t.Errorf("len = %d, want 0", hw.len)
	}
	if hw.status != 0 {
		t.Errorf("status = %d, want 0", hw.status)
	}
	if hw.streamed {
		t.Error("streamed not cleared")
	}
}

// TestHandlerPoolReuseAlternatesCorrectly hammers the pool with alternating
// streamed and hashed requests: a pooled hashWriter that kept streamed=true
// from a previous request would return early and leave the hashed response
// without its computed ETag.
func TestHandlerPoolReuseAlternatesCorrectly(t *testing.T) {
	body := "hashed body"
	h := Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Stream") == "1" {
			w.Header().Set("ETag", `"v1"`)
			w.Write([]byte("streamed")) //nolint:errcheck
			return
		}
		w.Write([]byte(body)) //nolint:errcheck
	}), false)

	for i := 0; i < 50; i++ {
		rec := newCountingRecorder()
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.Header.Set("X-Stream", "1")
		h.ServeHTTP(rec, req)
		if got := rec.Body.String(); got != "streamed" {
			t.Fatalf("iteration %d: streamed body = %q, want %q", i, got, "streamed")
		}

		rec2 := newCountingRecorder()
		h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/x", nil))
		if got := rec2.Header().Get("ETag"); got == "" {
			t.Fatalf("iteration %d: hashed response has no ETag (pooled hashWriter not reset?)", i)
		}
		if got := rec2.Body.String(); got != body {
			t.Fatalf("iteration %d: hashed body = %q, want %q", i, got, body)
		}
	}
}
