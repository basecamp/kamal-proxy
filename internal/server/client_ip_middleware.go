package server

import (
	"context"
	"net/http"
)

var contextKeyClientIPFromHeader = contextKey("client-ip-from-header")

type ClientIPMiddleware struct {
	headerName string
	next       http.Handler
}

func WithClientIPMiddleware(headerName string, next http.Handler) http.Handler {
	return &ClientIPMiddleware{
		headerName: http.CanonicalHeaderKey(headerName),
		next:       next,
	}
}

func (h *ClientIPMiddleware) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if clientIP := r.Header.Get(h.headerName); clientIP != "" {
		r.Header.Set("X-Forwarded-For", clientIP)
		r = r.WithContext(context.WithValue(r.Context(), contextKeyClientIPFromHeader, true))
	}
	h.next.ServeHTTP(w, r)
}

func hasClientIPFromHeader(r *http.Request) bool {
	fromHeader, _ := r.Context().Value(contextKeyClientIPFromHeader).(bool)
	return fromHeader
}
