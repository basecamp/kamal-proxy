package server

import (
	"errors"
	"log/slog"
	"net/http"
)

type RequestBufferMiddleware struct {
	maxMemBytes int64
	maxBytes    int64
	next        http.Handler
}

func WithRequestBufferMiddleware(maxMemBytes, maxBytes int64, next http.Handler) http.Handler {
	return &RequestBufferMiddleware{
		maxMemBytes: maxMemBytes,
		maxBytes:    maxBytes,
		next:        next,
	}
}

func (h *RequestBufferMiddleware) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// A body that declares a length over the limit would only be buffered to
	// be refused, so refuse it before reading any of it. A body with no
	// declared length is still capped as it's buffered.
	if h.maxBytes > 0 && r.ContentLength > h.maxBytes {
		SetErrorResponse(w, r, http.StatusRequestEntityTooLarge, nil)
		return
	}

	requestBuffer, err := NewBufferedReadCloser(r.Body, h.maxBytes, h.maxMemBytes)
	if err != nil {
		if errors.Is(err, ErrMaximumSizeExceeded) {
			SetErrorResponse(w, r, http.StatusRequestEntityTooLarge, nil)
		} else if errors.Is(err, ErrRequestBodyTimeout) {
			slog.Info("Timed out reading request body", "path", r.URL.Path, "error", err)
			SetErrorResponse(w, r, http.StatusRequestTimeout, nil)
		} else if isChunkedEncodingError(err) {
			slog.Info("Malformed chunked request", "path", r.URL.Path, "error", err)
			SetErrorResponse(w, r, http.StatusBadRequest, nil)
		} else {
			slog.Error("Error buffering request", "path", r.URL.Path, "error", err)
			SetErrorResponse(w, r, http.StatusInternalServerError, nil)
		}
		return
	}

	// Close the buffer ourselves once the request is done, so the spill file
	// is always removed (even if the downstream handler doesn't close it).
	defer requestBuffer.Close()

	r.Body = requestBuffer
	h.next.ServeHTTP(w, r)
}
