package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/basecamp/kamal-proxy/internal/server"
)

func TestWatchCommand_Validation(t *testing.T) {
	t.Run("accepts valid event types", func(t *testing.T) {
		watch := newWatchCommand()
		require.NoError(t, watch.cmd.ParseFlags([]string{
			"--service", "app",
			"--event", "deploy.succeeded",
			"--event", "service.idle,service.active",
		}))

		require.NoError(t, watch.preRun(watch.cmd, nil))
		assert.Equal(t, []string{"app"}, watch.filter.Services)
		assert.Equal(t, []server.EventType{
			server.EventDeploySucceeded,
			server.EventServiceIdle,
			server.EventServiceActive,
		}, watch.filter.Events)
	})

	t.Run("rejects unknown event type", func(t *testing.T) {
		watch := newWatchCommand()
		require.NoError(t, watch.cmd.ParseFlags([]string{"--event", "not.an.event"}))

		err := watch.preRun(watch.cmd, nil)
		require.ErrorContains(t, err, "unknown event type")
		require.ErrorContains(t, err, "valid events:")
	})
}

func TestWatchCommand_StreamsJSONLines(t *testing.T) {
	tempDir := t.TempDir()
	socketPath := filepath.Join(tempDir, "kamal-proxy.sock")
	t.Setenv("KAMAL_PROXY_SOCKET", socketPath)

	router := server.NewRouter(filepath.Join(tempDir, "state.json"))
	defer router.Close()

	handler := server.NewCommandHandler(router)
	require.NoError(t, handler.Start(socketPath))
	defer handler.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var output syncBuffer
	watch := newWatchCommand()
	watch.cmd.SetContext(ctx)
	watch.cmd.SetOut(&output)
	require.NoError(t, watch.cmd.ParseFlags([]string{"--service", "app"}))
	require.NoError(t, watch.preRun(watch.cmd, nil))

	errCh := make(chan error, 1)
	go func() {
		errCh <- watch.run(watch.cmd, nil)
	}()

	require.Eventually(t, func() bool {
		router.Events().Publish(server.Event{Event: server.EventServicePaused, Service: "app"})
		router.Events().Publish(server.Event{Event: server.EventServicePaused, Service: "ignored"})
		return output.Len() > 0
	}, 2*time.Second, 20*time.Millisecond)

	cancel()
	require.NoError(t, <-errCh)

	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	require.NotEmpty(t, lines)

	for _, line := range lines {
		var event server.Event
		require.NoError(t, json.Unmarshal([]byte(line), &event))
		assert.Equal(t, "app", event.Service)
		assert.Equal(t, server.EventServicePaused, event.Event)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestCopyEventStream_DiscardsTruncatedTrailingLine(t *testing.T) {
	complete := `{"event":"service.idle","service":"app","time":"2026-12-18T10:00:00Z"}` + "\n"
	truncated := `{"event":"service.active","serv`

	var output bytes.Buffer
	err := copyEventStream(context.Background(), strings.NewReader(complete+truncated), &output)
	require.ErrorContains(t, err, "event stream closed by server")
	assert.Equal(t, complete, output.String())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	output.Reset()
	err = copyEventStream(ctx, strings.NewReader(complete+truncated), &output)
	require.NoError(t, err)
	assert.Equal(t, complete, output.String())
}

func TestDeployCommand_TrafficIdleTimeoutValidation(t *testing.T) {
	t.Run("accepts positive traffic idle timeout", func(t *testing.T) {
		cmd := newDeployCommand()
		require.NoError(t, cmd.cmd.ParseFlags([]string{"--target", "web:3000", "--traffic-idle-timeout", "5m"}))
		require.NoError(t, cmd.preRun(cmd.cmd, []string{"app"}))
		assert.Equal(t, 5*time.Minute, cmd.args.ServiceOptions.TrafficIdleTimeout)
	})

	t.Run("rejects negative traffic idle timeout", func(t *testing.T) {
		cmd := newDeployCommand()
		require.NoError(t, cmd.cmd.ParseFlags([]string{"--target", "web:3000", "--traffic-idle-timeout", "-1s"}))
		err := cmd.preRun(cmd.cmd, []string{"app"})
		require.ErrorContains(t, err, "traffic idle timeout cannot be negative")
		require.ErrorIs(t, err, server.ErrServiceOptionsInvalid)
	})
}
