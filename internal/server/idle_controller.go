package server

import (
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"
)

type IdleController struct {
	enabled    atomic.Bool
	lock       sync.Mutex
	notifyLock sync.Mutex
	idle       bool
	suspended  bool
	timeout    time.Duration
	inflight   int
	timer      *time.Timer
	generation uint64
	disposed   bool
	onChange   func(idle bool)
	pending    []bool
}

func NewIdleController(timeout time.Duration, onChange func(idle bool)) *IdleController {
	c := &IdleController{
		timeout:  timeout,
		onChange: onChange,
	}

	if timeout > 0 {
		c.enabled.Store(true)
		c.lock.Lock()
		c.startTimerLocked()
		c.lock.Unlock()
	}

	return c
}

func (c *IdleController) Enabled() bool {
	return c.enabled.Load()
}

func (c *IdleController) IsIdle() bool {
	c.lock.Lock()
	defer c.lock.Unlock()

	return c.idle
}

func (c *IdleController) StartRequest() bool {
	tracked, notify := c.StartRequestDeferred()
	if notify {
		c.FlushNotifications()
	}
	return tracked
}

func (c *IdleController) StartRequestDeferred() (tracked bool, notify bool) {
	if !c.enabled.Load() {
		return false, false
	}

	c.lock.Lock()
	defer c.lock.Unlock()

	if c.timeout <= 0 || c.disposed || c.suspended {
		return false, false
	}

	c.inflight++
	c.stopTimerLocked()

	becameActive := c.idle
	if becameActive {
		c.idle = false
		c.pending = append(c.pending, false)
	}

	return true, becameActive
}

func (c *IdleController) FlushNotifications() {
	c.flushNotifications()
}

func (c *IdleController) EndRequest() {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.inflight--
	if c.inflight == 0 && !c.disposed && !c.suspended && c.timeout > 0 && !c.idle {
		c.startTimerLocked()
	}
}

func (c *IdleController) UpdateTimeout(timeout time.Duration, preserveIdle bool) {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.timeout = timeout
	c.enabled.Store(!c.disposed && timeout > 0)
	c.stopTimerLocked()

	if c.timeout <= 0 {
		c.idle = false
		return
	}

	if preserveIdle && c.idle {
		return
	}

	c.idle = false
	if !c.disposed && !c.suspended && c.inflight == 0 {
		c.startTimerLocked()
	}
}

func (c *IdleController) Configure(timeout time.Duration, suspended, startIdle bool, onChange func(idle bool)) {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.timeout = timeout
	c.enabled.Store(!c.disposed && timeout > 0)
	c.suspended = suspended
	c.onChange = onChange
	c.stopTimerLocked()

	if c.timeout <= 0 {
		c.idle = false
		return
	}

	if startIdle {
		c.idle = true
		return
	}

	if !c.suspended && !c.disposed && !c.idle && c.inflight == 0 {
		c.startTimerLocked()
	}
}

func (c *IdleController) Suspend() {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.suspended = true
	c.stopTimerLocked()
}

func (c *IdleController) Unsuspend() {
	c.lock.Lock()
	defer c.lock.Unlock()

	if !c.suspended {
		return
	}

	c.suspended = false
	if !c.disposed && c.timeout > 0 && !c.idle && c.inflight == 0 {
		c.startTimerLocked()
	}
}

func (c *IdleController) Resume() {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.suspended = false
	if c.disposed || c.timeout <= 0 {
		return
	}

	c.idle = false
	if c.inflight == 0 {
		c.startTimerLocked()
	}
}

func (c *IdleController) Dispose() {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.disposed = true
	c.enabled.Store(false)
	c.pending = nil
	c.stopTimerLocked()
}

type marshalledIdleController struct {
	Idle bool `json:"idle"`
}

func (c *IdleController) MarshalJSON() ([]byte, error) {
	c.lock.Lock()
	idle := c.idle
	c.lock.Unlock()

	return json.Marshal(marshalledIdleController{Idle: idle})
}

func (c *IdleController) UnmarshalJSON(data []byte) error {
	var state marshalledIdleController
	if err := json.Unmarshal(data, &state); err != nil {
		return err
	}

	c.lock.Lock()
	c.idle = state.Idle
	c.lock.Unlock()

	return nil
}

func (c *IdleController) startTimerLocked() {
	c.stopTimerLocked()
	gen := c.generation
	c.timer = time.AfterFunc(c.timeout, func() {
		c.handleTimerExpired(gen)
	})
}

func (c *IdleController) stopTimerLocked() {
	c.generation++
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
}

func (c *IdleController) handleTimerExpired(gen uint64) {
	c.lock.Lock()
	if c.disposed || c.suspended || c.generation != gen || c.inflight > 0 || c.idle || c.timeout <= 0 {
		c.lock.Unlock()
		return
	}

	c.idle = true
	c.timer = nil
	c.pending = append(c.pending, true)
	c.lock.Unlock()

	c.flushNotifications()
}

func (c *IdleController) flushNotifications() {
	c.notifyLock.Lock()
	defer c.notifyLock.Unlock()

	for {
		c.lock.Lock()
		if c.disposed || len(c.pending) == 0 {
			c.pending = nil
			c.lock.Unlock()
			return
		}
		idle := c.pending[0]
		c.pending = c.pending[1:]
		onChange := c.onChange
		c.lock.Unlock()

		if onChange != nil {
			onChange(idle)
		}
	}
}
