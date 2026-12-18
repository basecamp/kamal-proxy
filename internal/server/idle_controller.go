package server

import (
	"encoding/json"
	"sync"
	"time"
)

type IdleController struct {
	lock       sync.Mutex
	idle       bool
	timeout    time.Duration
	inflight   int
	timer      *time.Timer
	generation uint64
	disposed   bool
	onChange   func(idle bool)
}

func NewIdleController(timeout time.Duration, onChange func(idle bool)) *IdleController {
	c := &IdleController{
		timeout:  timeout,
		onChange: onChange,
	}

	if timeout > 0 {
		c.lock.Lock()
		c.startTimerLocked()
		c.lock.Unlock()
	}

	return c
}

func (c *IdleController) IsIdle() bool {
	c.lock.Lock()
	defer c.lock.Unlock()

	return c.idle
}

func (c *IdleController) StartRequest() bool {
	c.lock.Lock()
	if c.timeout <= 0 || c.disposed {
		c.lock.Unlock()
		return false
	}

	c.inflight++
	c.stopTimerLocked()

	becameActive := c.idle
	c.idle = false
	onChange := c.onChange
	c.lock.Unlock()

	if becameActive && onChange != nil {
		onChange(false)
	}

	return true
}

func (c *IdleController) EndRequest() {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.inflight--
	if c.inflight == 0 && !c.disposed && c.timeout > 0 && !c.idle {
		c.startTimerLocked()
	}
}

func (c *IdleController) UpdateTimeout(timeout time.Duration) {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.timeout = timeout
	c.stopTimerLocked()
	c.idle = false

	if !c.disposed && c.timeout > 0 && c.inflight == 0 {
		c.startTimerLocked()
	}
}

func (c *IdleController) Configure(timeout time.Duration, startTimer bool, onChange func(idle bool)) {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.timeout = timeout
	c.onChange = onChange
	c.stopTimerLocked()

	if c.timeout <= 0 {
		c.idle = false
		return
	}

	if startTimer && !c.disposed && !c.idle && c.inflight == 0 {
		c.startTimerLocked()
	}
}

func (c *IdleController) Reset() {
	c.lock.Lock()
	defer c.lock.Unlock()

	if c.disposed || c.timeout <= 0 {
		return
	}

	c.idle = false
	if c.inflight == 0 {
		c.startTimerLocked()
	}
}

func (c *IdleController) PauseTimer() {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.stopTimerLocked()
}

func (c *IdleController) Dispose() {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.disposed = true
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
	if c.disposed || c.generation != gen || c.inflight > 0 || c.idle || c.timeout <= 0 {
		c.lock.Unlock()
		return
	}

	c.idle = true
	c.timer = nil
	onChange := c.onChange
	c.lock.Unlock()

	if onChange != nil {
		onChange(true)
	}
}
