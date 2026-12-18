package server

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEventHub_BroadcastAndFiltering(t *testing.T) {
	hub := NewEventHub()
	defer hub.Close()

	allSub, err := hub.Subscribe(EventFilter{})
	require.NoError(t, err)
	defer hub.Unsubscribe(allSub)

	serviceSub, err := hub.Subscribe(EventFilter{Services: []string{"app"}})
	require.NoError(t, err)
	defer hub.Unsubscribe(serviceSub)

	eventSub, err := hub.Subscribe(EventFilter{Events: []EventType{EventServiceIdle, EventServiceActive}})
	require.NoError(t, err)
	defer hub.Unsubscribe(eventSub)

	hub.Publish(Event{Event: EventDeploySucceeded, Service: "app"})
	hub.Publish(Event{Event: EventServiceIdle, Service: "other"})
	hub.Publish(Event{Event: EventServiceActive, Service: "app"})

	assert.Equal(t, EventDeploySucceeded, (<-allSub.Events()).Event)
	assert.Equal(t, EventServiceIdle, (<-allSub.Events()).Event)
	assert.Equal(t, EventServiceActive, (<-allSub.Events()).Event)

	first := <-serviceSub.Events()
	assert.Equal(t, EventDeploySucceeded, first.Event)
	assert.Equal(t, "app", first.Service)
	assert.False(t, first.Time.IsZero())

	second := <-serviceSub.Events()
	assert.Equal(t, EventServiceActive, second.Event)
	assert.Equal(t, "app", second.Service)

	assert.Equal(t, EventServiceIdle, (<-eventSub.Events()).Event)
	assert.Equal(t, EventServiceActive, (<-eventSub.Events()).Event)
}

func TestEventHub_SlowSubscriberDoesNotBlock(t *testing.T) {
	hub := NewEventHub()
	defer hub.Close()

	slowSub, err := hub.Subscribe(EventFilter{})
	require.NoError(t, err)
	defer hub.Unsubscribe(slowSub)

	fastSub, err := hub.Subscribe(EventFilter{})
	require.NoError(t, err)
	defer hub.Unsubscribe(fastSub)

	total := eventSubscriberBufferSize + 20
	for range total {
		hub.Publish(Event{Event: EventServiceActive, Service: "app"})
		<-fastSub.Events()
	}

	assert.Len(t, slowSub.Events(), eventSubscriberBufferSize)
}

func TestEventHub_CloseEndsSubscribersAndRejectsNewOnes(t *testing.T) {
	hub := NewEventHub()

	sub, err := hub.Subscribe(EventFilter{})
	require.NoError(t, err)

	hub.Close()

	_, open := <-sub.Events()
	assert.False(t, open)

	_, err = hub.Subscribe(EventFilter{})
	assert.ErrorIs(t, err, ErrorEventHubClosed)

	hub.Publish(Event{Event: EventServicePaused, Service: "app"})
}

func TestEvent_JSONShape(t *testing.T) {
	ts := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

	t.Run("with data", func(t *testing.T) {
		raw, err := json.Marshal(Event{
			Event:   EventDeployFailed,
			Service: "app",
			Time:    ts,
			Data:    DeployFailedData{Targets: []string{"web:3000"}, Error: "unhealthy"},
		})
		require.NoError(t, err)
		assert.JSONEq(t, `{
			"event": "deploy.failed",
			"service": "app",
			"time": "2026-12-18T10:00:00Z",
			"data": {
				"targets": ["web:3000"],
				"error": "unhealthy"
			}
		}`, string(raw))
	})

	t.Run("without data omits data field", func(t *testing.T) {
		raw, err := json.Marshal(Event{
			Event:   EventServiceIdle,
			Service: "app",
			Time:    ts,
		})
		require.NoError(t, err)
		assert.JSONEq(t, `{
			"event": "service.idle",
			"service": "app",
			"time": "2026-12-18T10:00:00Z"
		}`, string(raw))
	})

	t.Run("service stopped flattens targets and message", func(t *testing.T) {
		targets := ServiceTargetsData{Targets: []string{"web:3000"}}
		raw, err := json.Marshal(Event{
			Event:   EventServiceStopped,
			Service: "app",
			Time:    ts,
			Data: ServiceStoppedData{
				ServiceTargetsData: targets,
				Message:            "maintenance",
			},
		})
		require.NoError(t, err)
		assert.JSONEq(t, `{
			"event": "service.stopped",
			"service": "app",
			"time": "2026-12-18T10:00:00Z",
			"data": {
				"targets": ["web:3000"],
				"message": "maintenance"
			}
		}`, string(raw))
	})
}

func TestParseEventType(t *testing.T) {
	eventType, err := ParseEventType("service.idle")
	require.NoError(t, err)
	assert.Equal(t, EventServiceIdle, eventType)

	_, err = ParseEventType("service.unknown")
	assert.ErrorIs(t, err, ErrorInvalidEvent)
}
