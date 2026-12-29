package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReplaceRequestIDMiddleware(t *testing.T) {
	tests := map[string]struct {
		headers  http.Header
		clientID []string
	}{
		"no ID": {
			headers: http.Header{},
		},
		"an ID": {
			headers:  http.Header{"X-Request-Id": {"client-id"}},
			clientID: []string{"client-id"},
		},
		"an empty ID": {
			headers: http.Header{"X-Request-Id": {""}},
		},
		"several IDs": {
			headers:  http.Header{"X-Request-Id": {"first", "second"}},
			clientID: []string{"first"},
		},
		"an ID that is as long as allowed": {
			headers:  http.Header{"X-Request-Id": {strings.Repeat("a", 255)}},
			clientID: []string{strings.Repeat("a", 255)},
		},
		"an ID that is too long": {
			headers:  http.Header{"X-Request-Id": {strings.Repeat("a", 256)}},
			clientID: []string{strings.Repeat("a", 255)},
		},
		"a client ID header, without an ID": {
			headers: http.Header{"X-Client-Request-Id": {"forged"}},
		},
		"a client ID header, with an ID": {
			headers:  http.Header{"X-Request-Id": {"client-id"}, "X-Client-Request-Id": {"forged", "forged-again"}},
			clientID: []string{"client-id"},
		},
		"underscores, without an ID": {
			headers: http.Header{"X_request_id": {"forged"}, "X-Request_id": {"forged"}, "X_client_request_id": {"forged"}},
		},
		"underscores, with an ID": {
			headers:  http.Header{"X-Request-Id": {"client-id"}, "X_REQUEST_ID": {"forged"}, "X_Client-Request_Id": {"forged"}},
			clientID: []string{"client-id"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var received http.Header
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { received = r.Header })
			handler := WithRequestIDMiddleware(WithReplaceRequestIDMiddleware(next))

			r := httptest.NewRequest("GET", "/", nil)
			r.Header = tc.headers
			r.Header.Set("X-Other", "other")
			handler.ServeHTTP(httptest.NewRecorder(), r)

			expected := http.Header{"X-Other": {"other"}, "X-Request-Id": received["X-Request-Id"]}
			if tc.clientID != nil {
				expected["X-Client-Request-Id"] = tc.clientID
			}
			assert.Equal(t, expected, received)
			assertGeneratedRequestID(t, received["X-Request-Id"])
		})
	}
}

func TestReplaceRequestIDMiddleware_KeepsTheIDThatTheProxyAlreadyGenerated(t *testing.T) {
	var before, after string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { after = r.Header.Get("X-Request-ID") })
	replace := WithReplaceRequestIDMiddleware(next)
	handler := WithRequestIDMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		before = r.Header.Get("X-Request-ID")
		replace.ServeHTTP(w, r)
	}))

	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))

	assert.NotEmpty(t, before)
	assert.Equal(t, before, after)
}

func TestServer_ReplaceRequestID(t *testing.T) {
	server, logs := testServerWithLogs(t)
	received := testDeployHeaderRecorder(t, server, ServiceOptions{ReplaceRequestID: true})

	testRawRequest(t, server, "X-Request-ID: client-id", "X-Request-ID: another", "X_Request_ID: forged", "X-Client-Request-ID: forged", "X_Client_Request_ID: forged")

	headers := <-received
	assertGeneratedRequestID(t, headers["X-Request-Id"])
	assert.Equal(t, []string{"client-id"}, headers["X-Client-Request-Id"])
	assert.NotContains(t, fmt.Sprint(headers), "forged")

	logline := logs.next(t)
	assert.Equal(t, headers.Get("X-Request-ID"), logline.RequestID)
	assert.Equal(t, "client-id", logline.ClientRequestID)

	// An ID that the proxy made is not reported as the client's.
	testRawRequest(t, server, "X-Client-Request-ID: forged")

	headers = <-received
	assertGeneratedRequestID(t, headers["X-Request-Id"])
	assert.NotContains(t, headers, "X-Client-Request-Id")

	logline = logs.next(t)
	assert.Equal(t, headers.Get("X-Request-ID"), logline.RequestID)
	assert.Empty(t, logline.ClientRequestID)
}

func TestServer_ReplaceRequestIDCannotBeDroppedUsingConnectionHeader(t *testing.T) {
	server, logs := testServerWithLogs(t)
	received := testDeployHeaderRecorder(t, server, ServiceOptions{ReplaceRequestID: true})

	testRawRequest(t, server, "X-Request-ID: client-id", "X-Other: other", "Connection: x-request-id, X-Other", "Connection: X-Client-Request-ID")

	headers := <-received
	assertGeneratedRequestID(t, headers["X-Request-Id"])
	assert.Equal(t, []string{"client-id"}, headers["X-Client-Request-Id"])
	assert.NotContains(t, headers, "X-Other")
	assert.Equal(t, headers.Get("X-Request-ID"), logs.next(t).RequestID)
}

func TestServer_RequestIDHeadersAreUnchangedByDefault(t *testing.T) {
	server, logs := testServerWithLogs(t)
	received := testDeployHeaderRecorder(t, server, defaultServiceOptions)

	testRawRequest(t, server, "X-Request-ID: first", "X-Request-ID: second", "X_Request_ID: underscores", "X-Client-Request-ID: client", "X_Client_Request_ID: client-underscores")

	headers := <-received
	assert.Equal(t, []string{"first", "second"}, headers["X-Request-Id"])
	assert.Equal(t, []string{"underscores"}, headers["X_request_id"])
	assert.Equal(t, []string{"client"}, headers["X-Client-Request-Id"])
	assert.Equal(t, []string{"client-underscores"}, headers["X_client_request_id"])

	logline := logs.next(t)
	assert.Equal(t, "first", logline.RequestID)
	assert.Equal(t, "client", logline.ClientRequestID)

	testRawRequest(t, server)

	headers = <-received
	assertGeneratedRequestID(t, headers["X-Request-Id"])
	assert.NotContains(t, headers, "X-Client-Request-Id")
	assert.Equal(t, headers.Get("X-Request-ID"), logs.next(t).RequestID)
}

func TestServer_ReplaceRequestIDInFrontOfAnotherProxy(t *testing.T) {
	inner, innerLogs := testServerWithLogs(t)
	received := testDeployHeaderRecorder(t, inner, defaultServiceOptions)

	outer, outerLogs := testServerWithLogs(t)
	testDeployWithClientRequestIDLogging(t, outer, fmt.Sprintf("127.0.0.1:%d", inner.HttpPort()), ServiceOptions{ReplaceRequestID: true})

	testRawRequest(t, outer, "X-Request-ID: client-id")

	headers := <-received
	assertGeneratedRequestID(t, headers["X-Request-Id"])

	for _, logs := range []*testLogs{outerLogs, innerLogs} {
		logline := logs.next(t)
		assert.Equal(t, headers.Get("X-Request-ID"), logline.RequestID)
		assert.Equal(t, "client-id", logline.ClientRequestID)
	}
}

func TestServer_ReplaceRequestIDForWebSockets(t *testing.T) {
	server, logs := testServerWithLogs(t)
	received := make(chan http.Header, 1)
	_, target := testBackendWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == DefaultHealthCheckPath {
			return
		}
		received <- r.Header.Clone()

		conn, err := websocket.Accept(w, r, nil)
		if err == nil {
			conn.Close(websocket.StatusNormalClosure, "")
		}
	})
	testDeployWithClientRequestIDLogging(t, server, target, ServiceOptions{ReplaceRequestID: true})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/", server.HttpPort()), &websocket.DialOptions{
		HTTPHeader: http.Header{"X-Request-ID": {"client-id"}},
	})
	require.NoError(t, err)
	_, _, err = conn.Read(ctx)
	assert.Equal(t, websocket.StatusNormalClosure, websocket.CloseStatus(err))

	headers := <-received
	assertGeneratedRequestID(t, headers["X-Request-Id"])
	assert.Equal(t, []string{"client-id"}, headers["X-Client-Request-Id"])

	logline := logs.next(t)
	assert.Equal(t, http.StatusSwitchingProtocols, logline.Status)
	assert.Equal(t, headers.Get("X-Request-ID"), logline.RequestID)
	assert.Equal(t, "client-id", logline.ClientRequestID)
}

// Helpers

func assertGeneratedRequestID(t *testing.T, ids []string) {
	t.Helper()

	require.Len(t, ids, 1)
	id, err := uuid.Parse(ids[0])
	require.NoError(t, err)
	assert.Equal(t, id.String(), ids[0])
}

type testLogline struct {
	Message         string `json:"msg"`
	Path            string `json:"path"`
	Status          int    `json:"status"`
	RequestID       string `json:"request_id"`
	ClientRequestID string `json:"req_x_client_request_id"`
}

type testLogs struct {
	lines chan testLogline
}

func (l *testLogs) Write(b []byte) (int, error) {
	var line testLogline
	if err := json.NewDecoder(bytes.NewReader(b)).Decode(&line); err != nil {
		return 0, err
	}
	if line.Message == "Request" && line.Path != DefaultHealthCheckPath {
		l.lines <- line
	}
	return len(b), nil
}

func (l *testLogs) next(t *testing.T) testLogline {
	t.Helper()

	select {
	case line := <-l.lines:
		return line
	case <-time.After(5 * time.Second):
		require.Fail(t, "request was not logged")
		return testLogline{}
	}
}

// testServerWithLogs starts a server that keeps its request logs. The server
// takes the default logger when it starts, so each one has its own logs.
func testServerWithLogs(t *testing.T) (*Server, *testLogs) {
	t.Helper()

	logs := &testLogs{lines: make(chan testLogline, 10)}
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
	defer slog.SetDefault(original)

	return testServer(t, false), logs
}

func testDeployWithClientRequestIDLogging(t *testing.T, server *Server, target string, serviceOptions ServiceOptions) {
	t.Helper()

	targetOptions := defaultTargetOptions
	targetOptions.LogRequestHeaders = []string{"X-Client-Request-ID"}

	var result bool
	require.NoError(t, server.commandHandler.Deploy(DeployArgs{
		TargetURLs:        []string{target},
		DeploymentOptions: defaultDeploymentOptions,
		ServiceOptions:    serviceOptions,
		TargetOptions:     targetOptions,
	}, &result))
}

func testDeployHeaderRecorder(t *testing.T, server *Server, serviceOptions ServiceOptions) <-chan http.Header {
	t.Helper()

	received := make(chan http.Header, 1)
	_, target := testBackendWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != DefaultHealthCheckPath {
			received <- r.Header.Clone()
		}
	})
	testDeployWithClientRequestIDLogging(t, server, target, serviceOptions)

	return received
}

// testRawRequest sends the headers exactly as they are given, including any
// that are repeated.
func testRawRequest(t *testing.T, server *Server, headers ...string) {
	t.Helper()

	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", server.HttpPort()))
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))

	lines := append([]string{"GET / HTTP/1.1", "Host: example.com"}, headers...)
	_, err = conn.Write([]byte(strings.Join(lines, "\r\n") + "\r\n\r\n"))
	require.NoError(t, err)

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
}
