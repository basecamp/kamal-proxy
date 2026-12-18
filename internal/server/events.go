package server

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"
)

type EventType string

const (
	EventDeploySucceeded EventType = "deploy.succeeded"
	EventDeployFailed    EventType = "deploy.failed"

	EventServicePaused  EventType = "service.paused"
	EventServiceStopped EventType = "service.stopped"
	EventServiceResumed EventType = "service.resumed"
	EventServiceRemoved EventType = "service.removed"
	EventServiceIdle    EventType = "service.idle"
	EventServiceActive  EventType = "service.active"

	EventRolloutDeployed EventType = "rollout.deployed"
	EventRolloutFailed   EventType = "rollout.failed"
	EventRolloutUpdated  EventType = "rollout.updated"
	EventRolloutEnabled  EventType = "rollout.enabled"
	EventRolloutDisabled EventType = "rollout.disabled"
	EventRolloutRemoved  EventType = "rollout.removed"
)

const eventSubscriberBufferSize = 256

var (
	ErrorEventHubClosed = errors.New("event hub closed")
	ErrorInvalidEvent   = errors.New("unknown event type")
	allEventTypes       = []EventType{
		EventDeploySucceeded,
		EventDeployFailed,
		EventServicePaused,
		EventServiceStopped,
		EventServiceResumed,
		EventServiceRemoved,
		EventServiceIdle,
		EventServiceActive,
		EventRolloutDeployed,
		EventRolloutFailed,
		EventRolloutUpdated,
		EventRolloutEnabled,
		EventRolloutDisabled,
		EventRolloutRemoved,
	}
)

func ValidEventTypes() []EventType {
	return slices.Clone(allEventTypes)
}

func ParseEventType(raw string) (EventType, error) {
	eventType := EventType(raw)
	if !slices.Contains(allEventTypes, eventType) {
		return "", fmt.Errorf("%w %q", ErrorInvalidEvent, raw)
	}
	return eventType, nil
}

type Event struct {
	Event   EventType `json:"event"`
	Service string    `json:"service"`
	Time    time.Time `json:"time"`
	Data    any       `json:"data,omitempty"`
}

type DeploySucceededData struct {
	Targets      []string `json:"targets,omitempty"`
	ReadTargets  []string `json:"read_targets,omitempty"`
	Hosts        []string `json:"hosts,omitempty"`
	PathPrefixes []string `json:"path_prefixes,omitempty"`
}

type DeployFailedData struct {
	Targets     []string `json:"targets,omitempty"`
	ReadTargets []string `json:"read_targets,omitempty"`
	Error       string   `json:"error"`
}

type ServiceTargetsData struct {
	Targets            []string `json:"targets,omitempty"`
	ReadTargets        []string `json:"read_targets,omitempty"`
	RolloutTargets     []string `json:"rollout_targets,omitempty"`
	RolloutReadTargets []string `json:"rollout_read_targets,omitempty"`
}

type ServiceStoppedData struct {
	ServiceTargetsData
	Message string `json:"message,omitempty"`
}

type RolloutTargetsData struct {
	Targets     []string `json:"targets,omitempty"`
	ReadTargets []string `json:"read_targets,omitempty"`
}

type RolloutDeployedData struct {
	Targets     []string `json:"targets,omitempty"`
	ReadTargets []string `json:"read_targets,omitempty"`
}

type RolloutFailedData struct {
	Targets     []string `json:"targets,omitempty"`
	ReadTargets []string `json:"read_targets,omitempty"`
	Error       string   `json:"error"`
}

type RolloutUpdatedData struct {
	RolloutTargetsData
	Percentage int      `json:"percentage"`
	Allowlist  []string `json:"allowlist,omitempty"`
}

type EventFilter struct {
	Services []string
	Events   []EventType
}

func (f EventFilter) Matches(event Event) bool {
	if len(f.Services) > 0 && !slices.Contains(f.Services, event.Service) {
		return false
	}
	if len(f.Events) > 0 && !slices.Contains(f.Events, event.Event) {
		return false
	}
	return true
}

type EventSubscription struct {
	filter EventFilter
	events chan Event
}

func (s *EventSubscription) Events() <-chan Event {
	return s.events
}

type EventHub struct {
	lock        sync.RWMutex
	subscribers map[*EventSubscription]struct{}
	closed      bool
}

func NewEventHub() *EventHub {
	return &EventHub{
		subscribers: make(map[*EventSubscription]struct{}),
	}
}

func (h *EventHub) Subscribe(filter EventFilter) (*EventSubscription, error) {
	h.lock.Lock()
	defer h.lock.Unlock()

	if h.closed {
		return nil, ErrorEventHubClosed
	}

	sub := &EventSubscription{
		filter: EventFilter{
			Services: slices.Clone(filter.Services),
			Events:   slices.Clone(filter.Events),
		},
		events: make(chan Event, eventSubscriberBufferSize),
	}
	h.subscribers[sub] = struct{}{}
	return sub, nil
}

func (h *EventHub) Unsubscribe(sub *EventSubscription) {
	h.lock.Lock()
	defer h.lock.Unlock()

	if _, ok := h.subscribers[sub]; ok {
		delete(h.subscribers, sub)
		close(sub.events)
	}
}

func (h *EventHub) Publish(event Event) {
	if event.Time.IsZero() {
		event.Time = time.Now().UTC()
	}

	h.lock.RLock()
	defer h.lock.RUnlock()

	if h.closed {
		return
	}

	for sub := range h.subscribers {
		if !sub.filter.Matches(event) {
			continue
		}

		select {
		case sub.events <- event:
		default:
			slog.Warn("Dropping event for slow subscriber", "event", event.Event, "service", event.Service)
		}
	}
}

func (h *EventHub) Close() {
	h.lock.Lock()
	defer h.lock.Unlock()

	if h.closed {
		return
	}

	h.closed = true
	for sub := range h.subscribers {
		delete(h.subscribers, sub)
		close(sub.events)
	}
}
