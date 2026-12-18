package server

import (
	"encoding/json"
	"sync"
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

	assert.False(t, ic.Enabled())
	assert.False(t, ic.StartRequest())
	assert.False(t, ic.IsIdle())

	select {
	case state := <-changes:
		t.Fatalf("unexpected state change: %v", state)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestIdleController_EnablingTimeoutTracksSubsequentRequests(t *testing.T) {
	changes := make(chan bool, 2)
	ic := NewIdleController(0, func(idle bool) {
		changes <- idle
	})
	defer ic.Dispose()

	assert.False(t, ic.Enabled())
	ic.UpdateTimeout(40*time.Millisecond, false)
	assert.True(t, ic.Enabled())

	require.True(t, ic.StartRequest())

	select {
	case state := <-changes:
		t.Fatalf("unexpected state change while request in flight: %v", state)
	case <-time.After(90 * time.Millisecond):
	}

	ic.EndRequest()

	select {
	case idle := <-changes:
		assert.True(t, idle)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for idle after request finished")
	}

	ic.UpdateTimeout(0, false)
	assert.False(t, ic.Enabled())
}

func TestIdleController_StartRequestIgnoredWhileSuspended(t *testing.T) {
	changes := make(chan bool, 2)
	ic := NewIdleController(30*time.Millisecond, func(idle bool) {
		changes <- idle
	})
	defer ic.Dispose()

	require.True(t, <-changes)
	ic.Suspend()

	assert.False(t, ic.StartRequest())
	assert.True(t, ic.IsIdle())

	select {
	case state := <-changes:
		t.Fatalf("suspended controller should not emit active, got %v", state)
	case <-time.After(60 * time.Millisecond):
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
	restored.Configure(30*time.Millisecond, false, false, func(idle bool) {
		restoredChanges <- idle
	})
	defer restored.Dispose()

	require.True(t, restored.StartRequest())
	assert.False(t, <-restoredChanges)
	restored.EndRequest()
	assert.True(t, <-restoredChanges)
}

func TestIdleController_SuspendPreventsTimersOnDrainAndUpdate(t *testing.T) {
	t.Run("draining request after suspend does not start timer", func(t *testing.T) {
		changes := make(chan bool, 2)
		ic := NewIdleController(40*time.Millisecond, func(idle bool) {
			changes <- idle
		})
		defer ic.Dispose()

		require.True(t, ic.StartRequest())
		ic.Suspend()
		ic.EndRequest()

		select {
		case state := <-changes:
			t.Fatalf("unexpected state change while suspended after drain: %v", state)
		case <-time.After(100 * time.Millisecond):
		}

		ic.Resume()

		select {
		case idle := <-changes:
			assert.True(t, idle)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for idle after resume")
		}
	})

	t.Run("updating timeout while suspended does not start timer", func(t *testing.T) {
		changes := make(chan bool, 2)
		ic := NewIdleController(40*time.Millisecond, func(idle bool) {
			changes <- idle
		})
		defer ic.Dispose()

		ic.Suspend()
		ic.UpdateTimeout(40*time.Millisecond, false)

		select {
		case state := <-changes:
			t.Fatalf("unexpected state change while suspended after update: %v", state)
		case <-time.After(100 * time.Millisecond):
		}

		ic.Resume()

		select {
		case idle := <-changes:
			assert.True(t, idle)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for idle after resume")
		}
	})

	t.Run("unsuspending restarts idle timer without request or resume", func(t *testing.T) {
		changes := make(chan bool, 2)
		ic := NewIdleController(40*time.Millisecond, func(idle bool) {
			changes <- idle
		})
		defer ic.Dispose()

		ic.Suspend()

		select {
		case state := <-changes:
			t.Fatalf("unexpected state change while suspended: %v", state)
		case <-time.After(80 * time.Millisecond):
		}

		ic.Unsuspend()

		select {
		case idle := <-changes:
			assert.True(t, idle)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for idle after unsuspend")
		}
	})
}

func TestIdleController_PreservesTransitionOrderUnderConcurrency(t *testing.T) {
	idleStarted := make(chan struct{})
	releaseIdle := make(chan struct{})
	var firstIdleOnce sync.Once

	var mu sync.Mutex
	var observed []bool

	ic := NewIdleController(20*time.Millisecond, func(idle bool) {
		if idle {
			firstIdleOnce.Do(func() {
				close(idleStarted)
				<-releaseIdle
			})
		}
		mu.Lock()
		observed = append(observed, idle)
		mu.Unlock()
	})
	defer ic.Dispose()

	select {
	case <-idleStarted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for idle callback")
	}

	requestDone := make(chan struct{})
	go func() {
		defer close(requestDone)
		require.True(t, ic.StartRequest())
		ic.EndRequest()
	}()

	time.Sleep(20 * time.Millisecond)
	close(releaseIdle)

	select {
	case <-requestDone:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for request to finish")
	}

	mu.Lock()
	defer mu.Unlock()
	require.GreaterOrEqual(t, len(observed), 2)
	assert.Equal(t, []bool{true, false}, observed[:2])
}
