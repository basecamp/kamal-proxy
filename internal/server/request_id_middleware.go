package server

import (
	"context"
	"net/http"
	"uuid"
)

const (
	requestIDHeader = "X-Request-ID"
)

var contextKeyGeneratedRequestID = contextKey("generated-request-id")

type RequestIDMiddleware struct {
	next http.Handler
}

func WithRequestIDMiddleware(next http.Handler) http.Handler {
	return &RequestIDMiddleware{
		next: next,
	}
}

func (h *RequestIDMiddleware) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(requestIDHeader) == "" {
		r.Header.Set(requestIDHeader, generateRequestID())
		r = r.WithContext(context.WithValue(r.Context(), contextKeyGeneratedRequestID, true))
	}
	h.next.ServeHTTP(w, r)
}

func generateRequestID() string {
	return uuid.New().String()
}

// hasGeneratedRequestID reports whether the proxy made the request's ID, rather
// than the client sending it.
func hasGeneratedRequestID(r *http.Request) bool {
	generated, _ := r.Context().Value(contextKeyGeneratedRequestID).(bool)
	return generated
}
