package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/quic-go/quic-go/http3"
	"github.com/stretchr/testify/assert"
)

func TestResponseBufferMiddleware(t *testing.T) {
	sendRequest := func(requestBody, responseBody string) *httptest.ResponseRecorder {
		middleware := WithResponseBufferMiddleware(4, 8, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(responseBody))
		}))

		req := httptest.NewRequest("POST", "http://app.example.com/somepath", strings.NewReader(requestBody))
		rec := httptest.NewRecorder()

		middleware.ServeHTTP(rec, req)
		return rec
	}

	t.Run("success", func(t *testing.T) {
		w := sendRequest("hello", "ok")

		assert.Equal(t, http.StatusOK, w.Result().StatusCode)
		assert.Equal(t, "ok", w.Body.String())
	})

	t.Run("response body too large", func(t *testing.T) {
		w := sendRequest("hello", "this response body is much too large")

		assert.Equal(t, http.StatusInternalServerError, w.Result().StatusCode)
	})
}

func TestResponseBufferMiddleware_BufferedResponsesIgnoreFlushes(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://app.example.com/somepath", nil)
	rec := httptest.NewRecorder()

	middleware := WithResponseBufferMiddleware(1024, 1024, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.com", http.StatusFound)

		// Ensure this flush does not bypass the buffered response
		w.(http.Flusher).Flush()

		assert.False(t, rec.Flushed)
	}))

	middleware.ServeHTTP(rec, req)

	// Ensure the buffered response is what we received
	assert.Equal(t, http.StatusFound, rec.Result().StatusCode)
	assert.Contains(t, rec.Body.String(), "http://example.com")
}

func TestResponseBufferMiddleware_StreamingResponsesBypassBuffer(t *testing.T) {
	testCases := []struct {
		name         string
		setupHeaders func(http.Header)
		shouldBypass bool
		description  string
	}{
		{
			name: "text/event-stream bypasses buffer",
			setupHeaders: func(h http.Header) {
				h.Set("Content-Type", "text/event-stream")
			},
			shouldBypass: true,
			description:  "Server-Sent Events should bypass buffering",
		},
		{
			name: "text/event-stream with charset bypasses buffer",
			setupHeaders: func(h http.Header) {
				h.Set("Content-Type", "text/event-stream; charset=utf-8")
			},
			shouldBypass: true,
			description:  "Server-Sent Events with charset should bypass buffering",
		},
		{
			name: "chunked transfer encoding bypasses buffer",
			setupHeaders: func(h http.Header) {
				h.Set("Transfer-Encoding", "chunked")
				h.Set("Content-Type", "text/plain")
			},
			shouldBypass: true,
			description:  "Chunked encoding indicates streaming and should bypass buffering",
		},
		{
			name: "chunked with text/event-stream bypasses buffer",
			setupHeaders: func(h http.Header) {
				h.Set("Transfer-Encoding", "chunked")
				h.Set("Content-Type", "text/event-stream")
			},
			shouldBypass: true,
			description:  "Both chunked and SSE should bypass buffering",
		},
		{
			name: "MessageBus long-polling with chunked bypasses buffer",
			setupHeaders: func(h http.Header) {
				h.Set("Transfer-Encoding", "chunked")
				h.Set("Content-Type", "text/plain")
			},
			shouldBypass: true,
			description:  "MessageBus-style long polling with chunked encoding should bypass buffering",
		},
		{
			name: "streaming JSON with chunked bypasses buffer",
			setupHeaders: func(h http.Header) {
				h.Set("Transfer-Encoding", "chunked")
				h.Set("Content-Type", "application/json")
			},
			shouldBypass: true,
			description:  "Streaming JSON responses with chunked encoding should bypass buffering",
		},
		{
			name: "regular response is buffered",
			setupHeaders: func(h http.Header) {
				h.Set("Content-Type", "text/plain")
				h.Set("Content-Length", "100")
			},
			shouldBypass: false,
			description:  "Regular responses with Content-Length should be buffered",
		},
		{
			name: "regular JSON response is buffered",
			setupHeaders: func(h http.Header) {
				h.Set("Content-Type", "application/json")
				h.Set("Content-Length", "50")
			},
			shouldBypass: false,
			description:  "Regular JSON responses with Content-Length should be buffered",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://app.example.com/somepath", nil)
			rec := httptest.NewRecorder()

			middleware := WithResponseBufferMiddleware(1024, 1024, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Setup headers as specified in test case
				tc.setupHeaders(w.Header())
				w.WriteHeader(http.StatusOK)

				// Write some data
				w.Write([]byte("test data"))

				// Try to flush - this should only work if bypassing buffer
				w.(http.Flusher).Flush()

				// Check if the response was flushed (indicating bypass)
				assert.Equal(t, tc.shouldBypass, rec.Flushed, tc.description)
			}))

			middleware.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusOK, rec.Result().StatusCode)
			assert.Contains(t, rec.Body.String(), "test data")
		})
	}
}

func TestBufferedResponseWriter_ShouldSwitchToUnbuffered(t *testing.T) {
	testCases := []struct {
		name         string
		setupHeaders func(http.Header)
		expected     bool
		description  string
	}{
		{
			name: "text/event-stream should switch",
			setupHeaders: func(h http.Header) {
				h.Set("Content-Type", "text/event-stream")
			},
			expected:    true,
			description: "Server-Sent Events should switch to unbuffered",
		},
		{
			name: "text/event-stream with charset should switch",
			setupHeaders: func(h http.Header) {
				h.Set("Content-Type", "text/event-stream; charset=utf-8")
			},
			expected:    true,
			description: "Server-Sent Events with charset should switch to unbuffered",
		},
		{
			name: "chunked transfer encoding should switch",
			setupHeaders: func(h http.Header) {
				h.Set("Transfer-Encoding", "chunked")
			},
			expected:    true,
			description: "Chunked transfer encoding should switch to unbuffered",
		},
		{
			name: "chunked with any content type should switch",
			setupHeaders: func(h http.Header) {
				h.Set("Transfer-Encoding", "chunked")
				h.Set("Content-Type", "application/json")
			},
			expected:    true,
			description: "Chunked encoding should switch regardless of content type",
		},
		{
			name: "regular content should not switch",
			setupHeaders: func(h http.Header) {
				h.Set("Content-Type", "text/plain")
			},
			expected:    false,
			description: "Regular content without streaming indicators should not switch",
		},
		{
			name: "empty headers should not switch",
			setupHeaders: func(h http.Header) {
				// No headers set
			},
			expected:    false,
			description: "Empty headers should not switch to unbuffered",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writer := &bufferedResponseWriter{
				ResponseWriter: rec,
				statusCode:     http.StatusOK,
			}

			// Setup headers as specified in test case
			tc.setupHeaders(writer.Header())

			result := writer.ShouldSwitchToUnbuffered()
			assert.Equal(t, tc.expected, result, tc.description)
		})
	}
}

func TestResponseBufferMiddleware_SendFailures(t *testing.T) {
	sendRequest := func(t *testing.T, ctx context.Context, downstream *failingResponseWriter, maxMemBytes, maxBytes int64, handler http.HandlerFunc) (*loggingRequestContext, *errorResponse) {
		t.Helper()
		loggingContext := &loggingRequestContext{}
		errorResp := &errorResponse{}
		ctx = context.WithValue(ctx, contextKeyRequestContext, loggingContext)
		ctx = context.WithValue(ctx, contextKeyErrorResponse, errorResp)
		req := httptest.NewRequest(http.MethodGet, "http://app.example.com/asset", nil).WithContext(ctx)

		WithResponseBufferMiddleware(maxMemBytes, maxBytes, handler).ServeHTTP(downstream, req)
		return loggingContext, errorResp
	}

	writeBody := func(status int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			w.Write([]byte("body"))
		}
	}

	t.Run("successful send is unchanged", func(t *testing.T) {
		downstream := newFailingResponseWriter(nil)
		loggingContext, errorResp := sendRequest(t, context.Background(), downstream, 1024, 0, writeBody(http.StatusOK))

		assert.Equal(t, []int{http.StatusOK}, downstream.statuses)
		assert.Equal(t, "body", downstream.body.String())
		assert.Zero(t, errorResp.StatusCode)
		assert.Empty(t, loggingContext.ResponseSendError)
	})

	t.Run("failure after commit does not append an error page", func(t *testing.T) {
		downstream := newFailingResponseWriter(errors.New("broken pipe"))
		loggingContext, errorResp := sendRequest(t, context.Background(), downstream, 1024, 0, writeBody(http.StatusPartialContent))

		assert.Equal(t, []int{http.StatusPartialContent}, downstream.statuses)
		assert.Zero(t, errorResp.StatusCode)
		assert.Equal(t, "downstream_write", loggingContext.ResponseSendError)
	})

	t.Run("short write is a downstream failure", func(t *testing.T) {
		downstream := newFailingResponseWriter(nil)
		downstream.shortWrite = true
		loggingContext, errorResp := sendRequest(t, context.Background(), downstream, 1024, 0, writeBody(http.StatusOK))

		assert.Zero(t, errorResp.StatusCode)
		assert.Equal(t, "downstream_write", loggingContext.ResponseSendError)
	})

	t.Run("read failure before commit still renders an error page", func(t *testing.T) {
		downstream := newFailingResponseWriter(nil)
		loggingContext, errorResp := sendRequest(t, context.Background(), downstream, 0, 0, func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("spilled body"))
			w.(*bufferedResponseWriter).buffer.diskBuffer.Close()
		})

		assert.Empty(t, downstream.statuses)
		assert.Zero(t, downstream.writes)
		assert.Equal(t, http.StatusInternalServerError, errorResp.StatusCode)
		assert.Empty(t, loggingContext.ResponseSendError)
	})

	t.Run("overflow still renders an error page", func(t *testing.T) {
		downstream := newFailingResponseWriter(nil)
		loggingContext, errorResp := sendRequest(t, context.Background(), downstream, 4, 8, func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("more than eight bytes"))
		})

		assert.Empty(t, downstream.statuses)
		assert.Zero(t, downstream.writes)
		assert.Equal(t, http.StatusInternalServerError, errorResp.StatusCode)
		assert.Empty(t, loggingContext.ResponseSendError)
	})

	for name, ctx := range map[string]context.Context{
		"net/http": context.WithValue(context.Background(), http.ServerContextKey, &http.Server{}),
		"http3":    context.WithValue(context.Background(), http3.ServerContextKey, &http3.Server{}),
	} {
		t.Run("failure after commit aborts under "+name+" server", func(t *testing.T) {
			downstream := newFailingResponseWriter(errors.New("stream reset"))
			loggingContext := &loggingRequestContext{}
			errorResp := &errorResponse{}
			ctx := context.WithValue(ctx, contextKeyRequestContext, loggingContext)
			ctx = context.WithValue(ctx, contextKeyErrorResponse, errorResp)

			req := httptest.NewRequest(http.MethodGet, "http://app.example.com/asset", nil).WithContext(ctx)
			middleware := WithResponseBufferMiddleware(1024, 0, writeBody(http.StatusPartialContent))

			assert.PanicsWithValue(t, http.ErrAbortHandler, func() { middleware.ServeHTTP(downstream, req) })
			assert.Zero(t, errorResp.StatusCode, "abort should happen before an error page is requested")
			assert.Equal(t, "downstream_write", loggingContext.ResponseSendError)
			assert.Equal(t, []int{http.StatusPartialContent}, downstream.statuses)
		})
	}
}

func TestResponseBufferMiddleware_ReadFailureAfterCommitAbortsResponse(t *testing.T) {
	handler := WithResponseBufferMiddleware(4, 0, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("length") {
			w.Header().Set("Content-Length", "16")
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("0123456789abcdef"))
		w.(*bufferedResponseWriter).buffer.diskBuffer.Close()
	}))

	http1 := httptest.NewServer(handler)
	t.Cleanup(http1.Close)
	http2 := httptest.NewUnstartedServer(handler)
	http2.EnableHTTP2 = true
	http2.StartTLS()
	t.Cleanup(http2.Close)

	for _, server := range []*httptest.Server{http1, http2} {
		for _, query := range []string{"", "?length"} {
			resp, err := server.Client().Get(server.URL + "/" + query)
			if err == nil {
				var body []byte
				body, err = io.ReadAll(resp.Body)
				resp.Body.Close()
				assert.NotContains(t, string(body), http.StatusText(http.StatusInternalServerError))
			}
			assert.Error(t, err, "%s%s: a truncated response must not look complete", server.URL, query)
		}
	}
}

type failingResponseWriter struct {
	header     http.Header
	statuses   []int
	body       strings.Builder
	writes     int
	writeError error
	shortWrite bool
}

func newFailingResponseWriter(writeError error) *failingResponseWriter {
	return &failingResponseWriter{header: http.Header{}, writeError: writeError}
}

func (w *failingResponseWriter) Header() http.Header { return w.header }
func (w *failingResponseWriter) WriteHeader(statusCode int) {
	w.statuses = append(w.statuses, statusCode)
}

func (w *failingResponseWriter) Write(data []byte) (int, error) {
	w.writes++
	if w.writeError != nil {
		return 0, w.writeError
	}
	if w.shortWrite {
		data = data[:len(data)/2]
	}
	return w.body.Write(data)
}

func TestResponseBufferMiddleware_InformationalResponses(t *testing.T) {
	serve := func(downstream *failingResponseWriter, handler http.HandlerFunc) {
		req := httptest.NewRequest(http.MethodGet, "http://app.example.com/", nil)
		WithResponseBufferMiddleware(1024, 1024, handler).ServeHTTP(downstream, req)
	}

	t.Run("sent ahead of the buffered final response", func(t *testing.T) {
		downstream := newFailingResponseWriter(nil)
		serve(downstream, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Link", "</style.css>; rel=preload")
			w.WriteHeader(http.StatusEarlyHints)
			assert.Equal(t, []int{http.StatusEarlyHints}, downstream.statuses, "should not wait for the buffer")
			assert.Equal(t, "</style.css>; rel=preload", downstream.header.Get("Link"))
			w.Header().Del("Link")

			w.WriteHeader(http.StatusUnprocessableEntity)
			w.Write([]byte("invalid"))
		})

		assert.Equal(t, []int{http.StatusEarlyHints, http.StatusUnprocessableEntity}, downstream.statuses)
		assert.Equal(t, "invalid", downstream.body.String())
	})

	t.Run("do not prevent a streaming response from bypassing the buffer", func(t *testing.T) {
		downstream := newFailingResponseWriter(nil)
		serve(downstream, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusEarlyHints)

			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("data: hello\n\n"))
			assert.Equal(t, "data: hello\n\n", downstream.body.String(), "should be written without buffering")
		})

		assert.Equal(t, []int{http.StatusEarlyHints, http.StatusOK}, downstream.statuses)
	})

	t.Run("ignored after the final status", func(t *testing.T) {
		downstream := newFailingResponseWriter(nil)
		serve(downstream, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusCreated)
			w.WriteHeader(http.StatusEarlyHints)
			w.Write([]byte("created"))
		})

		assert.Equal(t, []int{http.StatusCreated}, downstream.statuses)
		assert.Equal(t, "created", downstream.body.String())
	})
}
