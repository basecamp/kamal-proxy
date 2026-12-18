package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/rpc"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCommandHandler_DeployRejectsInvalidServiceOptions(t *testing.T) {
	handler := NewCommandHandler(testRouter(t))

	var result bool
	err := handler.Deploy(DeployArgs{
		ServiceOptions: ServiceOptions{TLSEnabled: true},
	}, &result)

	require.ErrorContains(t, err, "host must be set when using TLS")
	require.ErrorIs(t, err, ErrServiceOptionsInvalid)
}

func TestCommandHandler_StreamsEventsAlongsideRPC(t *testing.T) {
	router := testRouter(t)
	defer router.Close()

	socketPath := filepath.Join(t.TempDir(), "kamal-proxy.sock")
	handler := NewCommandHandler(router)
	require.NoError(t, handler.Start(socketPath))
	defer handler.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	streamAll, err := OpenEventStream(ctx, socketPath, EventFilter{})
	require.NoError(t, err)
	defer streamAll.Close()

	streamFiltered, err := OpenEventStream(ctx, socketPath, EventFilter{
		Services: []string{"app"},
		Events:   []EventType{EventServicePaused, EventServiceResumed},
	})
	require.NoError(t, err)
	defer streamFiltered.Close()

	allEvents := readEventsAsync(t, streamAll)
	filteredEvents := readEventsAsync(t, streamFiltered)

	_, target := testBackend(t, "ok", http.StatusOK)

	rpcClient, err := rpc.Dial("unix", socketPath)
	require.NoError(t, err)
	defer rpcClient.Close()

	var ok bool
	require.NoError(t, rpcClient.Call("kamal-proxy.Deploy", DeployArgs{
		Service:           "app",
		TargetURLs:        []string{target},
		DeploymentOptions: defaultDeploymentOptions,
		ServiceOptions:    defaultServiceOptions,
		TargetOptions:     defaultTargetOptions,
	}, &ok))

	var listResp ListResponse
	require.NoError(t, rpcClient.Call("kamal-proxy.List", true, &listResp))
	assert.Contains(t, listResp.Targets, "app")

	require.NoError(t, rpcClient.Call("kamal-proxy.Pause", PauseArgs{
		Service:      "app",
		DrainTimeout: time.Second,
		PauseTimeout: time.Second,
	}, &ok))

	require.NoError(t, rpcClient.Call("kamal-proxy.Resume", ResumeArgs{
		Service: "app",
	}, &ok))

	require.NoError(t, rpcClient.Call("kamal-proxy.Stop", StopArgs{
		Service:      "app",
		DrainTimeout: time.Second,
		Message:      "maintenance",
	}, &ok))

	require.NoError(t, rpcClient.Call("kamal-proxy.Remove", RemoveArgs{
		Service: "app",
	}, &ok))

	assert.Equal(t, EventDeploySucceeded, expectEvent(t, allEvents).Event)
	assert.Equal(t, EventServicePaused, expectEvent(t, allEvents).Event)
	assert.Equal(t, EventServiceResumed, expectEvent(t, allEvents).Event)
	stopped := expectEvent(t, allEvents)
	assert.Equal(t, EventServiceStopped, stopped.Event)
	assert.Equal(t, EventServiceRemoved, expectEvent(t, allEvents).Event)

	assert.Equal(t, EventServicePaused, expectEvent(t, filteredEvents).Event)
	assert.Equal(t, EventServiceResumed, expectEvent(t, filteredEvents).Event)

	data, okMap := stopped.Data.(map[string]any)
	require.True(t, okMap)
	assert.Equal(t, "maintenance", data["message"])
}

func TestCommandHandler_RejectsInvalidEventFilter(t *testing.T) {
	router := testRouter(t)
	defer router.Close()

	socketPath := filepath.Join(t.TempDir(), "kamal-proxy.sock")
	handler := NewCommandHandler(router)
	require.NoError(t, handler.Start(socketPath))
	defer handler.Close()

	_, err := OpenEventStream(context.Background(), socketPath, EventFilter{
		Events: []EventType{"not.real"},
	})
	require.ErrorContains(t, err, "unknown event type")
}

func TestCommandHandler_CloseEndsActiveEventStreams(t *testing.T) {
	router := testRouter(t)
	defer router.Close()

	socketPath := filepath.Join(t.TempDir(), "kamal-proxy.sock")
	handler := NewCommandHandler(router)
	require.NoError(t, handler.Start(socketPath))

	stream, err := OpenEventStream(context.Background(), socketPath, EventFilter{})
	require.NoError(t, err)
	defer stream.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		scanner := bufio.NewScanner(stream)
		for scanner.Scan() {
		}
	}()

	require.NoError(t, handler.Close())

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for event stream to close")
	}
}

func readEventsAsync(t *testing.T, stream interface{ Read([]byte) (int, error) }) <-chan Event {
	t.Helper()

	ch := make(chan Event, 32)
	go func() {
		defer close(ch)
		scanner := bufio.NewScanner(stream)
		for scanner.Scan() {
			var event Event
			if err := json.Unmarshal(scanner.Bytes(), &event); err == nil {
				ch <- event
			}
		}
	}()
	return ch
}

func expectEvent(t *testing.T, ch <-chan Event) Event {
	t.Helper()

	select {
	case event, ok := <-ch:
		require.True(t, ok, "event channel closed unexpectedly")
		return event
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for event")
		return Event{}
	}
}
