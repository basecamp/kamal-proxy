package server

import (
	"net/http"
	"uuid"
)

const (
	requestIDHeader = "X-Request-ID"
)

func setRequestID(r *http.Request, keepIncoming bool) {
	if keepIncoming && r.Header.Get(requestIDHeader) != "" {
		return
	}
	r.Header.Set(requestIDHeader, uuid.New().String())
}
