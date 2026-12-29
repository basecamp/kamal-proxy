package server

import (
	"net/http"
	"strings"
)

const (
	clientRequestIDHeader = "X-Client-Request-ID"

	maxClientRequestIDLength = 255
)

// ReplaceRequestIDMiddleware ensures that a request's ID is always one that the
// proxy made. An ID sent by the client is moved to X-Client-Request-ID.
type ReplaceRequestIDMiddleware struct {
	next http.Handler
}

func WithReplaceRequestIDMiddleware(next http.Handler) http.Handler {
	return &ReplaceRequestIDMiddleware{
		next: next,
	}
}

func (h *ReplaceRequestIDMiddleware) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	requestID, clientRequestID := h.requestIDs(r)

	h.removeClientHeaders(r.Header)

	r.Header.Set(requestIDHeader, requestID)
	if clientRequestID != "" {
		r.Header.Set(clientRequestIDHeader, clientRequestID)
	}

	h.next.ServeHTTP(w, r)
}

func (h *ReplaceRequestIDMiddleware) requestIDs(r *http.Request) (requestID, clientRequestID string) {
	id := r.Header.Get(requestIDHeader)
	if hasGeneratedRequestID(r) {
		return id, ""
	}

	return generateRequestID(), id[:min(len(id), maxClientRequestIDLength)]
}

func (h *ReplaceRequestIDMiddleware) removeClientHeaders(header http.Header) {
	for name := range header {
		if h.isRequestIDHeader(name) {
			delete(header, name)
		}
	}

	// Headers named in Connection are dropped before the request is forwarded,
	// so a client could use it to stop the target from receiving the ID.
	if connection, ok := header["Connection"]; ok {
		header["Connection"] = h.withoutRequestIDOptions(connection)
	}
}

func (h *ReplaceRequestIDMiddleware) withoutRequestIDOptions(connection []string) []string {
	options := []string{}
	for option := range strings.SplitSeq(strings.Join(connection, ","), ",") {
		if option = strings.TrimSpace(option); !h.isRequestIDHeader(option) {
			options = append(options, option)
		}
	}
	return []string{strings.Join(options, ", ")}
}

// isRequestIDHeader also matches spellings that use underscores, because some
// application servers treat those as the same header.
func (h *ReplaceRequestIDMiddleware) isRequestIDHeader(name string) bool {
	name = strings.ReplaceAll(name, "_", "-")
	return strings.EqualFold(name, requestIDHeader) || strings.EqualFold(name, clientRequestIDHeader)
}
