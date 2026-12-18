package server

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRouter_EmitsDeployAndLifecycleEvents(t *testing.T) {
	router := testRouter(t)
	defer router.Close()

	sub, err := router.Events().Subscribe(EventFilter{})
	require.NoError(t, err)
	defer router.Events().Unsubscribe(sub)

	_, target := testBackend(t, "ok", http.StatusOK)
	_, rolloutTarget := testBackend(t, "rollout", http.StatusOK)

	err = router.DeployService("bad", []string{target}, defaultEmptyReaders, ServiceOptions{TLSEnabled: true}, defaultTargetOptions, defaultDeploymentOptions)
	require.Error(t, err)

	event := expectEvent(t, sub.Events())
	assert.Equal(t, EventDeployFailed, event.Event)
	assert.Equal(t, "bad", event.Service)
	failedData, ok := event.Data.(DeployFailedData)
	require.True(t, ok)
	assert.Contains(t, failedData.Error, "host must be set when using TLS")

	serviceOptions := defaultServiceOptions
	serviceOptions.Hosts = []string{"app.example.com"}
	require.NoError(t, router.DeployService("app", []string{target}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	event = expectEvent(t, sub.Events())
	assert.Equal(t, EventDeploySucceeded, event.Event)
	assert.Equal(t, "app", event.Service)
	deployData, ok := event.Data.(DeploySucceededData)
	require.True(t, ok)
	assert.Equal(t, []string{target}, deployData.Targets)
	assert.Equal(t, []string{"app.example.com"}, deployData.Hosts)

	require.NoError(t, router.SetRolloutTargets("app", []string{rolloutTarget}, defaultEmptyReaders, defaultDeploymentOptions))
	assert.Equal(t, EventRolloutDeployed, expectEvent(t, sub.Events()).Event)

	require.NoError(t, router.SetRolloutSplit("app", 25, []string{"user-1"}))
	event = expectEvent(t, sub.Events())
	assert.Equal(t, EventRolloutUpdated, event.Event)
	assert.Equal(t, RolloutUpdatedData{Percentage: 25, Allowlist: []string{"user-1"}}, event.Data)

	require.NoError(t, router.EnableRollout("app"))
	assert.Equal(t, EventRolloutEnabled, expectEvent(t, sub.Events()).Event)

	require.NoError(t, router.DisableRollout("app"))
	assert.Equal(t, EventRolloutDisabled, expectEvent(t, sub.Events()).Event)

	require.NoError(t, router.RemoveRolloutTargets("app", time.Second))
	assert.Equal(t, EventRolloutRemoved, expectEvent(t, sub.Events()).Event)

	require.NoError(t, router.PauseService("app", time.Second, time.Second))
	assert.Equal(t, EventServicePaused, expectEvent(t, sub.Events()).Event)

	require.NoError(t, router.ResumeService("app"))
	assert.Equal(t, EventServiceResumed, expectEvent(t, sub.Events()).Event)

	require.NoError(t, router.StopService("app", time.Second, "maintenance"))
	event = expectEvent(t, sub.Events())
	assert.Equal(t, EventServiceStopped, event.Event)
	assert.Equal(t, ServiceStoppedData{Message: "maintenance"}, event.Data)

	require.NoError(t, router.RemoveService("app"))
	assert.Equal(t, EventServiceRemoved, expectEvent(t, sub.Events()).Event)
}

func TestRouter_IdleWakePausedServiceFlow(t *testing.T) {
	router := testRouter(t)
	defer router.Close()

	sub, err := router.Events().Subscribe(EventFilter{Services: []string{"app"}})
	require.NoError(t, err)
	defer router.Events().Unsubscribe(sub)

	_, target := testBackend(t, "awake", http.StatusOK)

	serviceOptions := defaultServiceOptions
	serviceOptions.IdleTimeout = 60 * time.Millisecond
	require.NoError(t, router.DeployService("app", []string{target}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	assert.Equal(t, EventDeploySucceeded, expectEvent(t, sub.Events()).Event)
	assert.Equal(t, EventServiceIdle, expectEvent(t, sub.Events()).Event)

	require.NoError(t, router.PauseService("app", time.Second, 2*time.Second))
	assert.Equal(t, EventServicePaused, expectEvent(t, sub.Events()).Event)

	status, _ := sendGETRequest(router, "http://example.com/up")
	assert.Equal(t, http.StatusOK, status)

	select {
	case unexpected := <-sub.Events():
		t.Fatalf("health check while paused should not emit event, got %s", unexpected.Event)
	case <-time.After(80 * time.Millisecond):
	}

	type response struct {
		status int
		body   string
	}
	respCh := make(chan response, 1)
	go func() {
		code, body := sendGETRequest(router, "http://example.com/hello")
		respCh <- response{status: code, body: body}
	}()

	assert.Equal(t, EventServiceActive, expectEvent(t, sub.Events()).Event)

	require.NoError(t, router.ResumeService("app"))
	assert.Equal(t, EventServiceResumed, expectEvent(t, sub.Events()).Event)

	select {
	case resp := <-respCh:
		assert.Equal(t, http.StatusOK, resp.status)
		assert.Equal(t, "awake", resp.body)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for woken request to complete")
	}

	assert.Equal(t, EventServiceIdle, expectEvent(t, sub.Events()).Event)
}

func TestRouter_StoppedServiceDoesNotEmitActiveOrIdle(t *testing.T) {
	router := testRouter(t)
	defer router.Close()

	sub, err := router.Events().Subscribe(EventFilter{Services: []string{"app"}})
	require.NoError(t, err)
	defer router.Events().Unsubscribe(sub)

	requestStarted := make(chan struct{})
	releaseRequest := make(chan struct{})
	_, slowTarget := testBackendWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			close(requestStarted)
			<-releaseRequest
		}
		w.WriteHeader(http.StatusOK)
	})
	_, target := testBackend(t, "ok", http.StatusOK)

	serviceOptions := defaultServiceOptions
	serviceOptions.IdleTimeout = 50 * time.Millisecond
	require.NoError(t, router.DeployService("app", []string{slowTarget}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))
	assert.Equal(t, EventDeploySucceeded, expectEvent(t, sub.Events()).Event)

	reqDone := make(chan int, 1)
	go func() {
		code, _ := sendGETRequest(router, "http://example.com/slow")
		reqDone <- code
	}()

	<-requestStarted

	stopDone := make(chan error, 1)
	go func() {
		stopDone <- router.StopService("app", time.Second, "down")
	}()

	close(releaseRequest)
	assert.Equal(t, http.StatusOK, <-reqDone)
	require.NoError(t, <-stopDone)
	assert.Equal(t, EventServiceStopped, expectEvent(t, sub.Events()).Event)

	status, _ := sendGETRequest(router, "http://example.com/hello")
	assert.Equal(t, http.StatusServiceUnavailable, status)

	require.NoError(t, router.DeployService("app", []string{target}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))
	assert.Equal(t, EventDeploySucceeded, expectEvent(t, sub.Events()).Event)

	select {
	case unexpected := <-sub.Events():
		t.Fatalf("stopped service should not emit event, got %s", unexpected.Event)
	case <-time.After(120 * time.Millisecond):
	}

	require.NoError(t, router.ResumeService("app"))
	assert.Equal(t, EventServiceResumed, expectEvent(t, sub.Events()).Event)
	assert.Equal(t, EventServiceIdle, expectEvent(t, sub.Events()).Event)
}

func TestRouter_RestoresIdleStateImmediatelyAfterIdleTransition(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	_, target := testBackend(t, "restored", http.StatusOK)

	router := NewRouter(statePath)
	sub, err := router.Events().Subscribe(EventFilter{Services: []string{"app"}})
	require.NoError(t, err)

	serviceOptions := defaultServiceOptions
	serviceOptions.IdleTimeout = 50 * time.Millisecond
	require.NoError(t, router.DeployService("app", []string{target}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))
	assert.Equal(t, EventDeploySucceeded, expectEvent(t, sub.Events()).Event)
	assert.Equal(t, EventServiceIdle, expectEvent(t, sub.Events()).Event)
	router.Close()

	restoredRouter := NewRouter(statePath)
	defer restoredRouter.Close()
	require.NoError(t, restoredRouter.RestoreLastSavedState())

	restoredSub, err := restoredRouter.Events().Subscribe(EventFilter{Services: []string{"app"}})
	require.NoError(t, err)
	defer restoredRouter.Events().Unsubscribe(restoredSub)

	status, body := sendGETRequest(restoredRouter, "http://example.com/")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "restored", body)
	assert.Equal(t, EventServiceActive, expectEvent(t, restoredSub.Events()).Event)
}

func TestRouter_RestoresIdleStateAcrossRestart(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	_, target := testBackend(t, "restored", http.StatusOK)

	router := NewRouter(statePath)
	sub, err := router.Events().Subscribe(EventFilter{Services: []string{"app"}})
	require.NoError(t, err)

	serviceOptions := defaultServiceOptions
	serviceOptions.IdleTimeout = 50 * time.Millisecond
	require.NoError(t, router.DeployService("app", []string{target}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))
	assert.Equal(t, EventDeploySucceeded, expectEvent(t, sub.Events()).Event)
	assert.Equal(t, EventServiceIdle, expectEvent(t, sub.Events()).Event)

	require.NoError(t, router.PauseService("app", time.Second, 2*time.Second))
	assert.Equal(t, EventServicePaused, expectEvent(t, sub.Events()).Event)
	router.Close()

	restoredRouter := NewRouter(statePath)
	defer restoredRouter.Close()
	require.NoError(t, restoredRouter.RestoreLastSavedState())

	restoredSub, err := restoredRouter.Events().Subscribe(EventFilter{Services: []string{"app"}})
	require.NoError(t, err)
	defer restoredRouter.Events().Unsubscribe(restoredSub)

	respCh := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
		w := httptest.NewRecorder()
		restoredRouter.ServeHTTP(w, req)
		respCh <- w.Result().StatusCode
	}()

	assert.Equal(t, EventServiceActive, expectEvent(t, restoredSub.Events()).Event)
	require.NoError(t, restoredRouter.ResumeService("app"))
	assert.Equal(t, EventServiceResumed, expectEvent(t, restoredSub.Events()).Event)

	assert.Equal(t, http.StatusOK, <-respCh)
}
