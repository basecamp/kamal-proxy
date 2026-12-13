package server

import (
	"bufio"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"

	"github.com/quic-go/quic-go/http3"
)

type ResponseBufferMiddleware struct {
	maxMemBytes int64
	maxBytes    int64
	next        http.Handler
}

func WithResponseBufferMiddleware(maxMemBytes, maxBytes int64, next http.Handler) http.Handler {
	return &ResponseBufferMiddleware{
		maxMemBytes: maxMemBytes,
		maxBytes:    maxBytes,
		next:        next,
	}
}

func (h *ResponseBufferMiddleware) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	responseBuffer := NewBufferedWriteCloser(h.maxBytes, h.maxMemBytes)
	responseWriter := &bufferedResponseWriter{ResponseWriter: w, statusCode: http.StatusOK, buffer: responseBuffer}
	defer responseBuffer.Close()

	h.next.ServeHTTP(responseWriter, r)

	err := responseWriter.Send()
	if err != nil {
		if errors.Is(err, ErrMaximumSizeExceeded) {
			slog.Info("Response exceeded max response limit", "path", r.URL.Path)
			SetErrorResponse(w, r, http.StatusInternalServerError, nil)
			return
		}

		slog.Error("Error sending response", "path", r.URL.Path, "error", err)
		if !responseWriter.committed {
			SetErrorResponse(w, r, http.StatusInternalServerError, nil)
			return
		}

		// The status and possibly part of the body have already gone out, so an
		// error page would be appended to the response. Record the failure and
		// abort instead, as ReverseProxy does for an unbuffered copy failure.
		LoggingRequestContext(r).ResponseSendError = responseWriter.sendErrorClass()
		if servedByRecoveringServer(r) {
			panic(http.ErrAbortHandler)
		}
	}
}

// servedByRecoveringServer reports whether the request is being served by a
// server that recovers http.ErrAbortHandler and resets the response. The
// net/http and HTTP/3 servers each set their own context key.
func servedByRecoveringServer(r *http.Request) bool {
	ctx := r.Context()
	return ctx.Value(http.ServerContextKey) != nil || ctx.Value(http3.ServerContextKey) != nil
}

type bufferedResponseWriter struct {
	http.ResponseWriter
	statusCode      int
	buffer          *Buffer
	hijacked        bool
	headerWritten   bool
	bypass          bool
	committed       bool
	downstreamError bool
}

func (w *bufferedResponseWriter) Send() error {
	if w.buffer.Overflowed() {
		return ErrMaximumSizeExceeded
	}

	if w.hijacked || w.bypass {
		return nil
	}

	if w.headerWritten {
		w.ResponseWriter.WriteHeader(w.statusCode)
		w.committed = isFinalStatus(w.statusCode)
	}

	return w.buffer.Send(sendWriter{w})
}

func (w *bufferedResponseWriter) sendErrorClass() string {
	if w.downstreamError {
		return "downstream_write"
	}
	return "buffer_read"
}

// sendWriter marks the response committed on the first downstream write and
// records whether a send error came from the downstream writer.
type sendWriter struct {
	w *bufferedResponseWriter
}

func (s sendWriter) Write(data []byte) (int, error) {
	s.w.committed = true
	n, err := s.w.ResponseWriter.Write(data)
	if err != nil || n < len(data) {
		s.w.downstreamError = true
	}
	return n, err
}

func (w *bufferedResponseWriter) Header() http.Header {
	return w.ResponseWriter.Header()
}

func (w *bufferedResponseWriter) WriteHeader(statusCode int) {
	if !isFinalStatus(statusCode) {
		// Informational responses such as 103 Early Hints precede the final
		// response rather than replace it, so send them now with their own
		// headers instead of buffering them as the response status.
		if !w.headerWritten {
			w.ResponseWriter.WriteHeader(statusCode)
		}
		return
	}

	if !w.headerWritten {
		w.statusCode = statusCode
		w.headerWritten = true

		if w.ShouldSwitchToUnbuffered() {
			w.SwitchToUnbuffered()
		}
	}
}

func (w *bufferedResponseWriter) ShouldSwitchToUnbuffered() bool {
	// Check for explicit streaming content types
	contentType, _, _ := strings.Cut(w.Header().Get("Content-Type"), ";")
	if contentType == "text/event-stream" {
		return true
	}

	// Check for chunked transfer encoding - RFC 7230 indicates this is for streaming
	if w.Header().Get("Transfer-Encoding") == "chunked" {
		return true
	}

	return false
}

func (w *bufferedResponseWriter) SwitchToUnbuffered() {
	_ = w.Send()
	w.bypass = true
}

func (w *bufferedResponseWriter) Write(data []byte) (int, error) {
	if w.bypass {
		return w.ResponseWriter.Write(data)
	}

	n, err := w.buffer.Write(data)
	if errors.Is(err, ErrMaximumSizeExceeded) {
		// Returning an error here will cause the ReverseProxy to panic. If the
		// error is that we're exceeding the limit, just pretend it was all
		// fine. We'll handle the overflow condition when we send the buffer to
		// the client.
		return len(data), nil
	}

	return n, err
}

func (w *bufferedResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hijacker, ok := w.ResponseWriter.(http.Hijacker); ok {
		w.hijacked = true
		return hijacker.Hijack()
	}
	return nil, nil, http.ErrNotSupported
}

func (w *bufferedResponseWriter) Flush() {
	if w.bypass {
		flusher, ok := w.ResponseWriter.(http.Flusher)
		if ok {
			flusher.Flush()
		}
	}
}
