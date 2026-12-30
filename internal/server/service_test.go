package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestService_ServeRequest(t *testing.T) {
	service := testCreateService(t, defaultServiceOptions, defaultTargetOptions)

	req := httptest.NewRequest(http.MethodPost, "http://example.com/", strings.NewReader(""))
	w := httptest.NewRecorder()
	service.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Result().StatusCode)
}

func TestService_ClientIPHeaderRewritesXForwardedFor(t *testing.T) {
	var xForwardedFor, trueClientIP string

	serviceOptions := defaultServiceOptions
	serviceOptions.ClientIPHeader = "True-Client-IP"

	targetOptions := defaultTargetOptions
	targetOptions.ForwardHeaders = true

	service := testCreateServiceWithHandler(t, serviceOptions, targetOptions,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != defaultHealthCheckConfig.Path {
				xForwardedFor = r.Header.Get("X-Forwarded-For")
				trueClientIP = r.Header.Get("True-Client-IP")
			}
		}))

	req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	req.Header.Set("True-Client-IP", "203.0.113.9")
	req.Header.Set("X-Forwarded-For", "6.6.6.6")

	clientIP, _, err := net.SplitHostPort(req.RemoteAddr)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	service.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Result().StatusCode)
	require.Equal(t, "203.0.113.9, "+clientIP, xForwardedFor)
	require.Equal(t, "203.0.113.9", trueClientIP)

	// Without the trusted header, the client-supplied X-Forwarded-For is
	// forwarded unmodified, as usual.
	req = httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	req.Header.Set("X-Forwarded-For", "6.6.6.6")

	w = httptest.NewRecorder()
	service.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Result().StatusCode)
	require.Equal(t, "6.6.6.6, "+clientIP, xForwardedFor)
}

func TestService_ClientIPHeaderIsSentWithoutForwardingHeaders(t *testing.T) {
	const connectionIP = "192.0.2.1"

	tests := map[string]struct {
		clientIPs []string
		expected  string
	}{
		"IPv4":            {[]string{"203.0.113.9"}, "203.0.113.9, " + connectionIP},
		"IPv6":            {[]string{"2001:db8::9"}, "2001:db8::9, " + connectionIP},
		"missing":         {nil, connectionIP},
		"empty":           {[]string{""}, connectionIP},
		"several headers": {[]string{"203.0.113.9", "203.0.113.10"}, "203.0.113.9, " + connectionIP},
		"several values":  {[]string{"203.0.113.9, 203.0.113.10"}, "203.0.113.9, 203.0.113.10, " + connectionIP},
		"not an IP":       {[]string{"unknown"}, "unknown, " + connectionIP},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var received http.Header
			_, backend := testBackendWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != defaultHealthCheckConfig.Path {
					received = r.Header.Clone()
				}
			})

			serviceOptions := defaultServiceOptions
			serviceOptions.ClientIPHeader = "True-Client-IP"

			targetOptions := defaultTargetOptions
			targetOptions.ForwardHeaders = false

			router := testRouter(t)
			require.NoError(t, router.DeployService("service1", []string{backend}, defaultEmptyReaders, serviceOptions, targetOptions, defaultDeploymentOptions))

			req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
			for _, clientIP := range tc.clientIPs {
				req.Header.Add("True-Client-IP", clientIP)
			}
			req.Header.Set("Connection", "X-Forwarded-For, True-Client-IP")

			// These values are untrusted, and should be replaced
			req.Header.Set("X-Forwarded-For", "6.6.6.6")
			req.Header.Set("X-Forwarded-Proto", "https")
			req.Header.Set("X-Forwarded-Host", "untrusted.example.com")
			req.Header.Set("X-Request-ID", "untrusted-id")

			statusCode, _ := sendRequest(router, req)

			require.Equal(t, http.StatusOK, statusCode)
			require.Equal(t, []string{tc.expected}, received["X-Forwarded-For"])
			require.Equal(t, []string{"http"}, received["X-Forwarded-Proto"])
			require.Equal(t, []string{"example.com"}, received["X-Forwarded-Host"])
			require.NotEmpty(t, received.Get("X-Request-ID"))
			require.NotEqual(t, "untrusted-id", received.Get("X-Request-ID"))
		})
	}
}

func TestService_RedirectToHTTPSWhenTLSRequired(t *testing.T) {
	service := testCreateService(t, ServiceOptions{Hosts: []string{"example.com"}, TLSEnabled: true, TLSRedirect: true}, defaultTargetOptions)

	require.True(t, service.options.TLSEnabled)

	req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	w := httptest.NewRecorder()
	service.ServeHTTP(w, req)

	require.Equal(t, http.StatusMovedPermanently, w.Result().StatusCode)
	require.Equal(t, "https://example.com/", w.Result().Header.Get("Location"))

	req = httptest.NewRequest(http.MethodGet, "https://example.com", nil)
	w = httptest.NewRecorder()
	service.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Result().StatusCode)
}

func TestServiceOptions_HasConfiguredHosts(t *testing.T) {
	require.False(t, ServiceOptions{}.HasConfiguredHosts())
	require.False(t, ServiceOptions{Hosts: []string{""}}.HasConfiguredHosts())
	require.False(t, ServiceOptions{Hosts: []string{"*.example.com", ""}}.HasConfiguredHosts())
	require.True(t, ServiceOptions{Hosts: []string{"example.com"}}.HasConfiguredHosts())
	require.True(t, ServiceOptions{Hosts: []string{"*.example.com"}}.HasConfiguredHosts())
}

func TestServiceOptions_Validate(t *testing.T) {
	assertValid := func(options ServiceOptions) {
		t.Helper()
		require.NoError(t, options.Validate())
	}

	assertNotValid := func(options ServiceOptions, expected string) {
		t.Helper()
		err := options.Validate()
		require.ErrorContains(t, err, expected)
		require.ErrorIs(t, err, ErrServiceOptionsInvalid)
	}

	assertNotValid(ServiceOptions{TLSEnabled: true}, "host must be set when using TLS")
	assertNotValid(ServiceOptions{Hosts: []string{""}, TLSEnabled: true}, "host must be set when using TLS")
	assertNotValid(ServiceOptions{Hosts: []string{"*.example.com", ""}, TLSEnabled: true}, "host must be set when using TLS")

	assertValid(ServiceOptions{Hosts: []string{"example.com"}, TLSEnabled: true})
	assertValid(ServiceOptions{Hosts: []string{"example.com", "*.example.com"}, TLSEnabled: true})

	assertNotValid(ServiceOptions{Hosts: []string{"example.com"}, PathPrefixes: []string{"/api"}, TLSEnabled: true}, "TLS settings must be specified on the root path service")
	assertValid(ServiceOptions{Hosts: []string{"example.com"}, PathPrefixes: []string{"/"}, TLSEnabled: true})

	assertNotValid(ServiceOptions{Hosts: []string{"example.com", "www.example.com"}, CanonicalHost: "api.example.com"}, "canonical-host 'api.example.com' must be present in the hosts list: [example.com www.example.com]")
	assertValid(ServiceOptions{Hosts: []string{"example.com", "www.example.com"}, CanonicalHost: "www.example.com"})

	assertValid(ServiceOptions{Hosts: []string{"example.com"}, TLSEnabled: true, TLSPolicy: TLSPolicyTLS12})
	assertValid(ServiceOptions{Hosts: []string{"example.com"}, TLSEnabled: true, TLSPolicy: TLSPolicyTLS13})
	assertNotValid(ServiceOptions{Hosts: []string{"example.com"}, TLSEnabled: true, TLSPolicy: "tls11"}, "unknown TLS policy 'tls11'")

	assertValid(ServiceOptions{TLSEnabled: true, TLSOnDemandURL: "/allow-host"})
	assertValid(ServiceOptions{TLSEnabled: true, TLSOnDemandURL: "https://example.com/allow-host"})
	assertNotValid(ServiceOptions{Hosts: []string{"example.com"}, TLSEnabled: true, TLSOnDemandURL: "/allow-host"}, "cannot set hosts when using a TLS on-demand URL")
	assertNotValid(ServiceOptions{TLSEnabled: true, TLSOnDemandURL: "ftp://example.com/allow-host"}, "unsupported scheme")
	assertNotValid(ServiceOptions{TLSEnabled: true, TLSOnDemandURL: "://invalid-url"}, "unable to parse tls-on-demand-url")
	assertNotValid(ServiceOptions{TLSEnabled: true, TLSOnDemandURL: "//example.com/allow-host"}, "must be a path or an absolute http(s) URL")
	assertNotValid(ServiceOptions{PathPrefixes: []string{"/api"}, TLSEnabled: true, TLSOnDemandURL: "/allow-host"}, "TLS settings must be specified on the root path service")
	assertNotValid(ServiceOptions{TLSOnDemandURL: "/allow-host"}, "TLS must be enabled to use a TLS on-demand URL")
	assertNotValid(ServiceOptions{TLSEnabled: true, TLSOnDemandURL: "/allow-host", TLSCertificatePath: "cert.pem", TLSPrivateKeyPath: "key.pem"}, "cannot use a custom TLS certificate with a TLS on-demand URL")
	assertNotValid(ServiceOptions{TLSEnabled: true, TLSOnDemandURL: "/allow-host", CanonicalHost: "example.com"}, "cannot set a canonical host when using a TLS on-demand URL")
}

func TestService_DontRedirectToHTTPSWhenTLSAndPlainHTTPAllowed(t *testing.T) {
	var forwardedProto string

	service := testCreateServiceWithHandler(
		t, ServiceOptions{Hosts: []string{"example.com"}, TLSEnabled: true, TLSRedirect: false}, defaultTargetOptions,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			forwardedProto = r.Header.Get("X-Forwarded-Proto")
		}),
	)

	require.True(t, service.options.TLSEnabled)

	req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	w := httptest.NewRecorder()
	service.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Result().StatusCode)
	assert.Equal(t, "http", forwardedProto)

	req = httptest.NewRequest(http.MethodGet, "https://example.com", nil)
	w = httptest.NewRecorder()
	service.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Result().StatusCode)
	assert.Equal(t, "https", forwardedProto)
}

func TestService_UseStaticTLSCertificateWhenConfigured(t *testing.T) {
	certPath, keyPath := prepareTestCertificateFiles(t)

	service := testCreateService(
		t,
		ServiceOptions{
			Hosts:              []string{"example.com"},
			TLSEnabled:         true,
			TLSCertificatePath: certPath,
			TLSPrivateKeyPath:  keyPath,
		},
		defaultTargetOptions,
	)

	require.IsType(t, &StaticCertManager{}, service.certManager)
}

func TestService_RejectTLSRequestsWhenNotConfigured(t *testing.T) {
	service := testCreateService(t, defaultServiceOptions, defaultTargetOptions)

	require.False(t, service.options.TLSEnabled)

	req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	w := httptest.NewRecorder()
	service.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Result().StatusCode)

	req = httptest.NewRequest(http.MethodGet, "https://example.com", nil)
	w = httptest.NewRecorder()
	service.ServeHTTP(w, req)

	require.Equal(t, http.StatusServiceUnavailable, w.Result().StatusCode)
}

func TestService_ReturnSuccessfulHealthCheckWhilePausedOrStopped(t *testing.T) {
	service := testCreateService(t, defaultServiceOptions, defaultTargetOptions)

	checkRequest := func(path string) int {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		w := httptest.NewRecorder()
		service.ServeHTTP(w, req)
		return w.Result().StatusCode
	}

	assert.Equal(t, http.StatusOK, checkRequest("/up"))
	assert.Equal(t, http.StatusOK, checkRequest("/other"))

	service.Pause(time.Second, time.Millisecond)
	assert.Equal(t, http.StatusOK, checkRequest("/up"))
	assert.Equal(t, http.StatusGatewayTimeout, checkRequest("/other"))

	service.Stop(time.Second, DefaultStopMessage)
	assert.Equal(t, http.StatusOK, checkRequest("/up"))
	assert.Equal(t, http.StatusServiceUnavailable, checkRequest("/other"))

	service.Resume()
	assert.Equal(t, http.StatusOK, checkRequest("/up"))
	assert.Equal(t, http.StatusOK, checkRequest("/other"))
}

func TestServiceOptions_ShouldExcludeMetrics(t *testing.T) {
	options := ServiceOptions{ExcludeMetricsPaths: []string{"/up", "/healthz"}}

	assert.True(t, options.ShouldExcludeMetrics(httptest.NewRequest(http.MethodGet, "/up", nil)))
	assert.True(t, options.ShouldExcludeMetrics(httptest.NewRequest(http.MethodPost, "/healthz", nil)))
	assert.False(t, options.ShouldExcludeMetrics(httptest.NewRequest(http.MethodGet, "/api/users", nil)))
	assert.False(t, options.ShouldExcludeMetrics(httptest.NewRequest(http.MethodGet, "/up/nested", nil)))

	// When a path prefix is due to be stripped, match against the target's view of the path
	assert.True(t, options.ShouldExcludeMetrics(testRequestWithMatchedPrefix(httptest.NewRequest(http.MethodGet, "/api/up", nil), "/api")))
	assert.False(t, options.ShouldExcludeMetrics(testRequestWithMatchedPrefix(httptest.NewRequest(http.MethodGet, "/api/users", nil), "/api")))
	assert.False(t, options.ShouldExcludeMetrics(httptest.NewRequest(http.MethodGet, "/api/up", nil)))

	empty := ServiceOptions{}
	assert.False(t, empty.ShouldExcludeMetrics(httptest.NewRequest(http.MethodGet, "/up", nil)))
}

func TestService_ExcludeMetricsPathsMarksRequestContext(t *testing.T) {
	options := defaultServiceOptions
	options.ExcludeMetricsPaths = []string{"/up", "/metrics"}

	service := testCreateService(t, options, defaultTargetOptions)

	checkExcluded := func(path string) bool {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		ctx := &loggingRequestContext{}
		req = req.WithContext(context.WithValue(req.Context(), contextKeyRequestContext, ctx))

		w := httptest.NewRecorder()
		service.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Result().StatusCode)
		return ctx.ExcludeMetrics
	}

	assert.True(t, checkExcluded("/up"))
	assert.True(t, checkExcluded("/metrics"))
	assert.False(t, checkExcluded("/other"))
}

func TestService_MarshallingState(t *testing.T) {
	targetOptions := TargetOptions{
		HealthCheckConfig:   HealthCheckConfig{Path: "/health", Interval: time.Second, Timeout: 2 * time.Second},
		BufferRequests:      true,
		MaxMemoryBufferSize: 123,
	}

	service := testCreateService(t, defaultServiceOptions, targetOptions)
	t.Cleanup(service.Dispose)
	require.NoError(t, service.Stop(time.Second, DefaultStopMessage))
	service.UpdateLoadBalancer(NewLoadBalancer(service.active.Targets(), DefaultWriterAffinityTimeout, false), TargetSlotRollout)

	require.NoError(t, service.SetRolloutSplit(20, []string{"first"}))
	require.NoError(t, service.EnableRollout())

	var buf bytes.Buffer
	err := json.NewEncoder(&buf).Encode(service)
	require.NoError(t, err)

	var service2 Service
	err = json.NewDecoder(&buf).Decode(&service2)
	require.NoError(t, err)
	t.Cleanup(service2.Dispose)

	assert.Equal(t, service.name, service2.name)
	assert.Equal(t, service.active.Targets().Names(), service2.active.Targets().Names())
	assert.Equal(t, service.targetOptions, service2.targetOptions)

	assert.Equal(t, PauseStateStopped, service2.pauseController.GetState())
	assert.Equal(t, DefaultStopMessage, service2.pauseController.GetStopMessage())

	assert.Equal(t, 20, service2.rolloutController.Percentage)
	assert.Equal(t, []string{"first"}, service2.rolloutController.Allowlist)
	assert.True(t, service2.rolloutController.Enabled)
}

func TestService_MarshallingStateAfterRemovingRollout(t *testing.T) {
	service := testCreateService(t, defaultServiceOptions, defaultTargetOptions)
	t.Cleanup(service.Dispose)
	service.UpdateLoadBalancer(NewLoadBalancer(service.active.Targets(), DefaultWriterAffinityTimeout, false), TargetSlotRollout)
	require.NoError(t, service.SetRolloutSplit(20, []string{"first"}))

	removed, err := service.RemoveRollout()
	require.NoError(t, err)
	removed.Dispose()

	var buf bytes.Buffer
	require.NoError(t, json.NewEncoder(&buf).Encode(service))

	var service2 Service
	require.NoError(t, json.NewDecoder(&buf).Decode(&service2))
	t.Cleanup(service2.Dispose)

	assert.Nil(t, service2.rollout)
	assert.Nil(t, service2.rolloutController)
}

func TestService_RemovingRolloutWhileDrainingAndMarshalling(t *testing.T) {
	service := testCreateService(t, defaultServiceOptions, defaultTargetOptions)
	t.Cleanup(service.Dispose)

	for range 50 {
		targets, err := NewTargetList(nil, nil, defaultTargetOptions)
		require.NoError(t, err)
		service.UpdateLoadBalancer(NewLoadBalancer(targets, DefaultWriterAffinityTimeout, false), TargetSlotRollout)

		PerformConcurrently(
			func() { service.Drain(time.Second) },
			func() { service.Dispose() },
			func() { _, _ = json.Marshal(service) },
			func() {
				removed, err := service.RemoveRollout()
				require.NoError(t, err)
				removed.Dispose()
			},
		)
	}

	assert.Nil(t, service.rollout)
}

func TestService_UnmarshallingStateFromLegacyFormat(t *testing.T) {
	state := `
	  {
		"name": "my-app",
		"hosts": ["app.example.com"],
		"active_target": "localhost:3000",
		"rollout_target": "",
		"options": {
		  "tls_enabled": false,
		  "tls_certificate_path": "",
		  "tls_private_key_path": "",
		  "acme_directory": "",
		  "acme_cache_path": "",
		  "error_page_path": ""
		},
		"target_options": {
		  "health_check_config": {
			"path": "/up",
			"interval": 1000000000,
			"timeout": 5000000000
		  },
		  "response_timeout": 3000000000,
		  "buffer_requests": false,
		  "buffer_responses": false,
		  "max_memory_buffer_size": 1048576,
		  "max_request_body_size": 0,
		  "max_response_body_size": 0,
		  "log_request_headers": null,
		  "log_response_headers": null,
		  "forward_headers": true
		},
		"pause_controller": {
		  "state": 0,
		  "stop_message": "",
		  "fail_after": 0
		},
		"rollout_controller": null
	  }
	`

	var service Service
	err := json.NewDecoder(strings.NewReader(state)).Decode(&service)
	require.NoError(t, err)
	t.Cleanup(service.Dispose)

	assert.Equal(t, "my-app", service.name)
	assert.Equal(t, []string{"localhost:3000"}, service.active.Targets().Names())
	assert.Equal(t, []string{"app.example.com"}, service.options.Hosts)
	assert.Equal(t, []string{"/"}, service.options.PathPrefixes)
	assert.Equal(t, 3*time.Second, service.targetOptions.ResponseTimeout)
}

func testCreateService(t *testing.T, options ServiceOptions, targetOptions TargetOptions) *Service {
	return testCreateServiceWithHandler(
		t, options, targetOptions,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
}

func testCreateServiceWithHandler(t *testing.T, options ServiceOptions, targetOptions TargetOptions, handler http.Handler) *Service {
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)

	target, err := NewTarget(serverURL.Host, targetOptions)
	require.NoError(t, err)

	service, err := NewService("test", options, targetOptions)
	require.NoError(t, err)

	service.UpdateLoadBalancer(NewLoadBalancer(TargetList{target}, DefaultWriterAffinityTimeout, false), TargetSlotActive)
	service.active.WaitUntilHealthy(time.Second)

	return service
}
