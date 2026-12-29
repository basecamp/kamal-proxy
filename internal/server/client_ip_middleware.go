package server

import (
	"context"
	"net/http"
)

var contextKeyClientIPFromHeader = contextKey("client-ip-from-header")

type ClientIPMiddleware struct {
	headerName     string
	forwardHeaders bool
	next           http.Handler
}

func WithClientIPMiddleware(headerName string, forwardHeaders bool, next http.Handler) http.Handler {
	return &ClientIPMiddleware{
		headerName:     http.CanonicalHeaderKey(headerName),
		forwardHeaders: forwardHeaders,
		next:           next,
	}
}

func (h *ClientIPMiddleware) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if clientIP := r.Header.Get(h.headerName); clientIP != "" {
		r.Header.Set("X-Forwarded-For", clientIP)
		r = r.WithContext(context.WithValue(r.Context(), contextKeyClientIPFromHeader, true))
	} else if !h.forwardHeaders {
		r.Header.Del("X-Forwarded-For")
	}
	h.next.ServeHTTP(w, r)
}

// hasClientIPFromHeader reports whether X-Forwarded-For was populated from the
// service's client IP header. If so, it's sent to the target even when we're not
// forwarding the other headers.
func hasClientIPFromHeader(r *http.Request) bool {
	fromHeader, _ := r.Context().Value(contextKeyClientIPFromHeader).(bool)
	return fromHeader
}
