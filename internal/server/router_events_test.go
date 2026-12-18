package server

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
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

	expectedRolloutTargets := RolloutTargetsData{Targets: []string{rolloutTarget}, ReadTargets: []string{}}
	require.NoError(t, router.SetRolloutTargets("app", []string{rolloutTarget}, defaultEmptyReaders, defaultDeploymentOptions))
	event = expectEvent(t, sub.Events())
	assert.Equal(t, EventRolloutDeployed, event.Event)
	assert.Equal(t, RolloutDeployedData{Targets: []string{rolloutTarget}, ReadTargets: []string{}}, event.Data)

	require.NoError(t, router.SetRolloutSplit("app", 25, []string{"user-1"}))
	event = expectEvent(t, sub.Events())
	assert.Equal(t, EventRolloutUpdated, event.Event)
	assert.Equal(t, RolloutUpdatedData{
		RolloutTargetsData: expectedRolloutTargets,
		Percentage:         25,
		Allowlist:          []string{"user-1"},
	}, event.Data)

	require.NoError(t, router.EnableRollout("app"))
	event = expectEvent(t, sub.Events())
	assert.Equal(t, EventRolloutEnabled, event.Event)
	assert.Equal(t, expectedRolloutTargets, event.Data)

	require.NoError(t, router.DisableRollout("app"))
	event = expectEvent(t, sub.Events())
	assert.Equal(t, EventRolloutDisabled, event.Event)
	assert.Equal(t, expectedRolloutTargets, event.Data)

	require.NoError(t, router.PauseService("app", time.Second, time.Second))
	event = expectEvent(t, sub.Events())
	assert.Equal(t, EventServicePaused, event.Event)
	assert.Equal(t, ServiceTargetsData{
		Targets:            []string{target},
		ReadTargets:        []string{},
		RolloutTargets:     []string{rolloutTarget},
		RolloutReadTargets: []string{},
	}, event.Data)

	require.NoError(t, router.ResumeService("app"))
	event = expectEvent(t, sub.Events())
	assert.Equal(t, EventServiceResumed, event.Event)
	assert.Equal(t, ServiceTargetsData{
		Targets:            []string{target},
		ReadTargets:        []string{},
		RolloutTargets:     []string{rolloutTarget},
		RolloutReadTargets: []string{},
	}, event.Data)

	require.NoError(t, router.RemoveRolloutTargets("app", time.Second))
	event = expectEvent(t, sub.Events())
	assert.Equal(t, EventRolloutRemoved, event.Event)
	assert.Equal(t, expectedRolloutTargets, event.Data)

	expectedServiceTargets := ServiceTargetsData{Targets: []string{target}, ReadTargets: []string{}}
	require.NoError(t, router.StopService("app", time.Second, "maintenance"))
	event = expectEvent(t, sub.Events())
	assert.Equal(t, EventServiceStopped, event.Event)
	assert.Equal(t, ServiceStoppedData{
		ServiceTargetsData: expectedServiceTargets,
		Message:            "maintenance",
	}, event.Data)

	require.NoError(t, router.RemoveService("app"))
	event = expectEvent(t, sub.Events())
	assert.Equal(t, EventServiceRemoved, event.Event)
	assert.Equal(t, expectedServiceTargets, event.Data)
}

func TestRouter_IdleWakePausedServiceFlow(t *testing.T) {
	router := testRouter(t)
	defer router.Close()

	sub, err := router.Events().Subscribe(EventFilter{Services: []string{"app"}})
	require.NoError(t, err)
	defer router.Events().Unsubscribe(sub)

	_, target := testBackend(t, "awake", http.StatusOK)

	serviceOptions := defaultServiceOptions
	serviceOptions.TrafficIdleTimeout = 60 * time.Millisecond
	require.NoError(t, router.DeployService("app", []string{target}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	assert.Equal(t, EventDeploySucceeded, expectEvent(t, sub.Events()).Event)
	idleEvent := expectEvent(t, sub.Events())
	assert.Equal(t, EventServiceIdle, idleEvent.Event)
	assert.Equal(t, ServiceTargetsData{Targets: []string{target}, ReadTargets: []string{}}, idleEvent.Data)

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

	activeEvent := expectEvent(t, sub.Events())
	assert.Equal(t, EventServiceActive, activeEvent.Event)
	assert.Equal(t, ServiceTargetsData{Targets: []string{target}, ReadTargets: []string{}}, activeEvent.Data)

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
	serviceOptions.TrafficIdleTimeout = 50 * time.Millisecond
	require.NoError(t, router.DeployService("app", []string{slowTarget}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))
	assert.Equal(t, EventDeploySucceeded, expectEvent(t, sub.Events()).Event)

	reqDone := make(chan int, 1)
	go func() {
		code, _ := sendGETRequest(router, "http://example.com/slow")
		reqDone <- code
	}()

	<-requestStarted

	service := router.serviceForName("app")
	require.NotNil(t, service)

	stopDone := make(chan error, 1)
	go func() {
		stopDone <- router.StopService("app", time.Second, "down")
	}()

	require.Eventually(t, func() bool {
		service.lifecycleLock.Lock()
		defer service.lifecycleLock.Unlock()
		service.idleController.lock.Lock()
		suspended := service.idleController.suspended
		service.idleController.lock.Unlock()
		return service.pauseController.GetState() == PauseStateStopped && suspended
	}, time.Second, time.Millisecond)

	close(releaseRequest)
	assert.Equal(t, http.StatusOK, <-reqDone)
	require.NoError(t, <-stopDone)
	assert.Equal(t, EventServiceStopped, expectEvent(t, sub.Events()).Event)

	status, _ := sendGETRequest(router, "http://example.com/hello")
	assert.Equal(t, http.StatusServiceUnavailable, status)

	select {
	case unexpected := <-sub.Events():
		t.Fatalf("stopped service should not emit event after drain, got %s", unexpected.Event)
	case <-time.After(120 * time.Millisecond):
	}

	require.NoError(t, router.DeployService("app", []string{target}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))
	assert.Equal(t, EventDeploySucceeded, expectEvent(t, sub.Events()).Event)

	select {
	case unexpected := <-sub.Events():
		t.Fatalf("stopped service should not emit event after redeploy, got %s", unexpected.Event)
	case <-time.After(120 * time.Millisecond):
	}

	require.NoError(t, router.ResumeService("app"))
	assert.Equal(t, EventServiceResumed, expectEvent(t, sub.Events()).Event)
	assert.Equal(t, EventServiceIdle, expectEvent(t, sub.Events()).Event)
}

func TestRouter_ConcurrentIdleLifecycleAndRedeploy(t *testing.T) {
	t.Run("concurrent redeploy, lifecycle commands, and idle snapshots", func(t *testing.T) {
		router := testRouter(t)
		defer router.Close()

		_, target1 := testBackend(t, "one", http.StatusOK)
		_, target2 := testBackend(t, "two", http.StatusOK)

		serviceOptions := defaultServiceOptions
		serviceOptions.TrafficIdleTimeout = 5 * time.Millisecond
		require.NoError(t, router.DeployService("app", []string{target1}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

		var wg sync.WaitGroup
		wg.Go(func() {
			for i := range 20 {
				opts := serviceOptions
				if i%2 == 0 {
					opts.TrafficIdleTimeout = 5 * time.Millisecond
				} else {
					opts.TrafficIdleTimeout = 8 * time.Millisecond
				}
				_ = router.DeployService("app", []string{target2}, defaultEmptyReaders, opts, defaultTargetOptions, defaultDeploymentOptions)
			}
		})
		wg.Go(func() {
			for range 30 {
				_ = router.StopService("app", 10*time.Millisecond, "down")
			}
		})
		wg.Go(func() {
			for range 30 {
				_ = router.ResumeService("app")
			}
		})
		wg.Go(func() {
			for range 30 {
				_ = router.PauseService("app", 10*time.Millisecond, 10*time.Millisecond)
			}
		})
		wg.Wait()

		service := router.serviceForName("app")
		require.NotNil(t, service)

		service.lifecycleLock.Lock()
		pauseState := service.pauseController.GetState()
		service.idleController.lock.Lock()
		suspended := service.idleController.suspended
		service.idleController.lock.Unlock()
		service.lifecycleLock.Unlock()

		assert.Equal(t, pauseState == PauseStateStopped, suspended)
	})

	t.Run("concurrent requests, lifecycle commands, and idle snapshots", func(t *testing.T) {
		router := testRouter(t)
		defer router.Close()

		_, target := testBackend(t, "ok", http.StatusOK)

		serviceOptions := defaultServiceOptions
		serviceOptions.TrafficIdleTimeout = 5 * time.Millisecond
		require.NoError(t, router.DeployService("app", []string{target}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

		var wg sync.WaitGroup
		wg.Go(func() {
			for range 30 {
				_ = router.StopService("app", 10*time.Millisecond, "down")
			}
		})
		wg.Go(func() {
			for range 30 {
				_ = router.ResumeService("app")
			}
		})
		wg.Go(func() {
			for range 30 {
				_ = router.PauseService("app", 10*time.Millisecond, 10*time.Millisecond)
			}
		})
		wg.Go(func() {
			for range 40 {
				sendGETRequest(router, "http://example.com/")
			}
		})
		wg.Wait()

		service := router.serviceForName("app")
		require.NotNil(t, service)

		service.lifecycleLock.Lock()
		pauseState := service.pauseController.GetState()
		service.idleController.lock.Lock()
		suspended := service.idleController.suspended
		service.idleController.lock.Unlock()
		service.lifecycleLock.Unlock()

		assert.Equal(t, pauseState == PauseStateStopped, suspended)
	})
}

func TestRouter_RestoresIdleStateImmediatelyAfterIdleTransition(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	_, target := testBackend(t, "restored", http.StatusOK)

	router := NewRouter(statePath)
	sub, err := router.Events().Subscribe(EventFilter{Services: []string{"app"}})
	require.NoError(t, err)

	serviceOptions := defaultServiceOptions
	serviceOptions.TrafficIdleTimeout = 50 * time.Millisecond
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
	serviceOptions.TrafficIdleTimeout = 50 * time.Millisecond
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

func TestRouter_RedeployingPausedIdleServicePreservesWakeSignal(t *testing.T) {
	router := testRouter(t)
	defer router.Close()

	sub, err := router.Events().Subscribe(EventFilter{Services: []string{"app"}})
	require.NoError(t, err)
	defer router.Events().Unsubscribe(sub)

	_, target1 := testBackend(t, "one", http.StatusOK)
	_, target2 := testBackend(t, "two", http.StatusOK)

	serviceOptions := defaultServiceOptions
	serviceOptions.TrafficIdleTimeout = 50 * time.Millisecond
	require.NoError(t, router.DeployService("app", []string{target1}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))
	assert.Equal(t, EventDeploySucceeded, expectEvent(t, sub.Events()).Event)
	assert.Equal(t, EventServiceIdle, expectEvent(t, sub.Events()).Event)

	require.NoError(t, router.PauseService("app", time.Second, 2*time.Second))
	assert.Equal(t, EventServicePaused, expectEvent(t, sub.Events()).Event)

	serviceOptions.TrafficIdleTimeout = time.Hour
	require.NoError(t, router.DeployService("app", []string{target2}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))
	assert.Equal(t, EventDeploySucceeded, expectEvent(t, sub.Events()).Event)

	respCh := make(chan string, 1)
	go func() {
		_, body := sendGETRequest(router, "http://example.com/")
		respCh <- body
	}()

	active := expectEvent(t, sub.Events())
	assert.Equal(t, EventServiceActive, active.Event)
	assert.Equal(t, ServiceTargetsData{Targets: []string{target2}, ReadTargets: []string{}}, active.Data)

	require.NoError(t, router.ResumeService("app"))
	assert.Equal(t, EventServiceResumed, expectEvent(t, sub.Events()).Event)
	assert.Equal(t, "two", <-respCh)
}

func TestRouter_RestoredPausedActiveServiceStillWakesOnNextRequest(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	_, target := testBackend(t, "awake", http.StatusOK)

	router := NewRouter(statePath)
	serviceOptions := defaultServiceOptions
	serviceOptions.TrafficIdleTimeout = time.Hour
	require.NoError(t, router.DeployService("app", []string{target}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))
	require.NoError(t, router.PauseService("app", time.Second, 2*time.Second))
	router.Close()

	restoredRouter := NewRouter(statePath)
	defer restoredRouter.Close()
	require.NoError(t, restoredRouter.RestoreLastSavedState())

	sub, err := restoredRouter.Events().Subscribe(EventFilter{Services: []string{"app"}})
	require.NoError(t, err)
	defer restoredRouter.Events().Unsubscribe(sub)

	respCh := make(chan int, 1)
	go func() {
		code, _ := sendGETRequest(restoredRouter, "http://example.com/")
		respCh <- code
	}()

	assert.Equal(t, EventServiceActive, expectEvent(t, sub.Events()).Event)
	require.NoError(t, restoredRouter.ResumeService("app"))
	assert.Equal(t, EventServiceResumed, expectEvent(t, sub.Events()).Event)
	assert.Equal(t, http.StatusOK, <-respCh)
}

func TestRouter_RemovedServiceIdleCallbackDoesNotPublishForReplacement(t *testing.T) {
	router := testRouter(t)
	defer router.Close()

	sub, err := router.Events().Subscribe(EventFilter{Services: []string{"app"}})
	require.NoError(t, err)
	defer router.Events().Unsubscribe(sub)

	_, target1 := testBackend(t, "old", http.StatusOK)
	_, target2 := testBackend(t, "new", http.StatusOK)

	serviceOptions := defaultServiceOptions
	serviceOptions.TrafficIdleTimeout = time.Hour
	require.NoError(t, router.DeployService("app", []string{target1}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))
	assert.Equal(t, EventDeploySucceeded, expectEvent(t, sub.Events()).Event)

	oldService := router.serviceForName("app")
	require.NotNil(t, oldService)
	staleHandler := router.idleChangeHandler(oldService)

	require.NoError(t, router.RemoveService("app"))
	assert.Equal(t, EventServiceRemoved, expectEvent(t, sub.Events()).Event)

	require.NoError(t, router.DeployService("app", []string{target2}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))
	assert.Equal(t, EventDeploySucceeded, expectEvent(t, sub.Events()).Event)

	staleHandler(true)

	select {
	case unexpected := <-sub.Events():
		t.Fatalf("stale handler should not publish event for replacement service, got %s", unexpected.Event)
	case <-time.After(60 * time.Millisecond):
	}
}

func TestRouter_StoppedToPausedTransitionStillEmitsActiveOnRequest(t *testing.T) {
	router := testRouter(t)
	defer router.Close()

	sub, err := router.Events().Subscribe(EventFilter{Services: []string{"app"}})
	require.NoError(t, err)
	defer router.Events().Unsubscribe(sub)

	_, target := testBackend(t, "awake", http.StatusOK)

	serviceOptions := defaultServiceOptions
	serviceOptions.TrafficIdleTimeout = 40 * time.Millisecond
	require.NoError(t, router.DeployService("app", []string{target}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))
	assert.Equal(t, EventDeploySucceeded, expectEvent(t, sub.Events()).Event)
	assert.Equal(t, EventServiceIdle, expectEvent(t, sub.Events()).Event)

	require.NoError(t, router.StopService("app", time.Second, "down"))
	assert.Equal(t, EventServiceStopped, expectEvent(t, sub.Events()).Event)

	var wg sync.WaitGroup
	respCh := make(chan int, 1)

	require.NoError(t, router.PauseService("app", time.Second, 2*time.Second))
	assert.Equal(t, EventServicePaused, expectEvent(t, sub.Events()).Event)

	wg.Go(func() {
		code, _ := sendGETRequest(router, "http://example.com/")
		respCh <- code
	})

	assert.Equal(t, EventServiceActive, expectEvent(t, sub.Events()).Event)
	require.NoError(t, router.ResumeService("app"))
	assert.Equal(t, EventServiceResumed, expectEvent(t, sub.Events()).Event)
	assert.Equal(t, http.StatusOK, <-respCh)
	wg.Wait()
}
