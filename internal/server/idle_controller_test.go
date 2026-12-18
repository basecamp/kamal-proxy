package server

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIdleController_TransitionsIdleAndActive(t *testing.T) {
	changes := make(chan bool, 4)
	ic := NewIdleController(40*time.Millisecond, func(idle bool) {
		changes <- idle
	})
	defer ic.Dispose()

	assert.False(t, ic.IsIdle())

	select {
	case idle := <-changes:
		assert.True(t, idle)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for idle transition")
	}
	assert.True(t, ic.IsIdle())

	require.True(t, ic.StartRequest())
	assert.False(t, ic.IsIdle())

	select {
	case idle := <-changes:
		assert.False(t, idle)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for active transition")
	}

	require.True(t, ic.StartRequest())
	ic.EndRequest()

	select {
	case state := <-changes:
		t.Fatalf("unexpected state change while request in flight: %v", state)
	case <-time.After(80 * time.Millisecond):
	}

	ic.EndRequest()

	select {
	case idle := <-changes:
		assert.True(t, idle)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for second idle transition")
	}
}

func TestIdleController_DisabledWhenZeroTimeout(t *testing.T) {
	changes := make(chan bool, 1)
	ic := NewIdleController(0, func(idle bool) {
		changes <- idle
	})
	defer ic.Dispose()

	assert.False(t, ic.StartRequest())
	assert.False(t, ic.IsIdle())

	select {
	case state := <-changes:
		t.Fatalf("unexpected state change: %v", state)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestIdleController_DisposePreventsIdleCallback(t *testing.T) {
	changes := make(chan bool, 1)
	ic := NewIdleController(40*time.Millisecond, func(idle bool) {
		changes <- idle
	})

	ic.Dispose()

	select {
	case state := <-changes:
		t.Fatalf("unexpected state change after dispose: %v", state)
	case <-time.After(80 * time.Millisecond):
	}
}

func TestIdleController_JSONPersistence(t *testing.T) {
	changes := make(chan bool, 2)
	ic := NewIdleController(30*time.Millisecond, func(idle bool) {
		changes <- idle
	})
	defer ic.Dispose()

	require.True(t, <-changes)

	raw, err := json.Marshal(ic)
	require.NoError(t, err)

	var restored IdleController
	require.NoError(t, json.Unmarshal(raw, &restored))
	assert.True(t, restored.IsIdle())

	restoredChanges := make(chan bool, 2)
	restored.Configure(30*time.Millisecond, true, func(idle bool) {
		restoredChanges <- idle
	})
	defer restored.Dispose()

	require.True(t, restored.StartRequest())
	assert.False(t, <-restoredChanges)
	restored.EndRequest()
	assert.True(t, <-restoredChanges)
}
