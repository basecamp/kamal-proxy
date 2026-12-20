package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/gob"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/acme/autocert"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRouter_Empty(t *testing.T) {
	router := testRouter(t)

	statusCode, _ := sendGETRequest(router, "http://example.com/")

	assert.Equal(t, http.StatusNotFound, statusCode)
}

func TestRouter_DeployService(t *testing.T) {
	router := testRouter(t)
	_, target := testBackend(t, "first", http.StatusOK)

	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders, defaultServiceOptions, defaultTargetOptions, defaultDeploymentOptions))

	statusCode, body := sendGETRequest(router, "http://example.com/")

	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "first", body)
}

func TestRouter_DeployServiceMultipleTargets(t *testing.T) {
	router := testRouter(t)
	_, firstTarget := testBackend(t, "first", http.StatusOK)
	_, secondTarget := testBackend(t, "second", http.StatusOK)

	require.NoError(t, router.DeployService("service1", []string{firstTarget, secondTarget}, defaultEmptyReaders, defaultServiceOptions, defaultTargetOptions, defaultDeploymentOptions))

	bodies := []string{}
	for range 4 {
		statusCode, body := sendGETRequest(router, "http://example.com/")
		assert.Equal(t, http.StatusOK, statusCode)
		bodies = append(bodies, body)
	}

	assert.Contains(t, bodies, "first")
	assert.Contains(t, bodies, "second")
}

func TestRouter_Removing(t *testing.T) {
	router := testRouter(t)
	_, target := testBackend(t, "first", http.StatusOK)

	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders, defaultServiceOptions, defaultTargetOptions, defaultDeploymentOptions))

	statusCode, body := sendGETRequest(router, "http://example.com/")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "first", body)

	require.NoError(t, router.RemoveService("service1"))
	statusCode, _ = sendGETRequest(router, "http://example.com/")
	assert.Equal(t, http.StatusNotFound, statusCode)
}

func TestRouter_DeployServiceMultipleHosts(t *testing.T) {
	router := testRouter(t)
	_, target := testBackend(t, "first", http.StatusOK)

	serviceOptions := defaultServiceOptions
	serviceOptions.Hosts = []string{"1.example.com", "2.example.com"}

	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	statusCode, body := sendGETRequest(router, "http://1.example.com/")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "first", body)

	statusCode, body = sendGETRequest(router, "http://2.example.com/")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "first", body)

	statusCode, _ = sendGETRequest(router, "http://3.example.com/")
	assert.Equal(t, http.StatusNotFound, statusCode)
}

func TestRouter_UpdatingHostsOfActiveService(t *testing.T) {
	router := testRouter(t)
	_, target := testBackend(t, "first", http.StatusOK)

	serviceOptions := defaultServiceOptions
	serviceOptions.Hosts = []string{"1.example.com", "2.example.com"}
	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	serviceOptions.Hosts = []string{"3.example.com", "2.example.com"}
	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	statusCode, _ := sendGETRequest(router, "http://1.example.com/")
	assert.Equal(t, http.StatusNotFound, statusCode)

	statusCode, body := sendGETRequest(router, "http://2.example.com/")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "first", body)

	statusCode, body = sendGETRequest(router, "http://3.example.com/")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "first", body)
}

func TestRouter_DeployServiceUnknownHost(t *testing.T) {
	router := testRouter(t)
	_, target := testBackend(t, "first", http.StatusOK)

	serviceOptions := defaultServiceOptions
	serviceOptions.Hosts = []string{"dummy.example.com"}
	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	statusCode, _ := sendGETRequest(router, "http://other.example.com/")

	assert.Equal(t, http.StatusNotFound, statusCode)
}

func TestRouter_DeployServiceContainingPort(t *testing.T) {
	router := testRouter(t)
	_, target := testBackend(t, "first", http.StatusOK)

	serviceOptions := defaultServiceOptions
	serviceOptions.Hosts = []string{"dummy.example.com"}
	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	statusCode, body := sendGETRequest(router, "http://dummy.example.com:80/")

	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "first", body)
}

func TestRouter_DeployServiceWithoutHost(t *testing.T) {
	router := testRouter(t)
	_, target := testBackend(t, "first", http.StatusOK)

	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders, defaultServiceOptions, defaultTargetOptions, defaultDeploymentOptions))

	statusCode, body := sendGETRequest(router, "http://dummy.example.com/")

	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "first", body)
}

func TestRouter_ReplacingActiveService(t *testing.T) {
	router := testRouter(t)
	_, first := testBackend(t, "first", http.StatusOK)
	_, second := testBackend(t, "second", http.StatusOK)

	require.NoError(t, router.DeployService("service1", []string{first}, defaultEmptyReaders, defaultServiceOptions, defaultTargetOptions, defaultDeploymentOptions))

	statusCode, body := sendGETRequest(router, "http://dummy.example.com/")

	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "first", body)

	require.NoError(t, router.DeployService("service1", []string{second}, defaultEmptyReaders, defaultServiceOptions, defaultTargetOptions, defaultDeploymentOptions))

	statusCode, body = sendGETRequest(router, "http://dummy.example.com/")

	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "second", body)
}

func TestRouter_UpdatingOptions(t *testing.T) {
	router := testRouter(t)
	_, target := testBackend(t, "first", http.StatusOK)

	serviceOptions := defaultServiceOptions
	serviceOptions.Hosts = []string{"dummy.example.com"}

	targetOptions := defaultTargetOptions
	targetOptions.BufferRequests = true
	targetOptions.MaxRequestBodySize = 10

	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders, serviceOptions, targetOptions, defaultDeploymentOptions))

	statusCode, _ := sendRequest(router, httptest.NewRequest(http.MethodPost, "http://dummy.example.com/", strings.NewReader("Something longer than 10")))
	assert.Equal(t, http.StatusRequestEntityTooLarge, statusCode)

	targetOptions.BufferRequests = false
	targetOptions.MaxRequestBodySize = 0
	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders, serviceOptions, targetOptions, defaultDeploymentOptions))

	statusCode, body := sendRequest(router, httptest.NewRequest(http.MethodPost, "http://dummy.example.com/", strings.NewReader("Something longer than 10")))
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "first", body)

	serviceOptions.TLSEnabled = true
	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders, serviceOptions, targetOptions, defaultDeploymentOptions))

	statusCode, body = sendRequest(router, httptest.NewRequest(http.MethodPost, "http://dummy.example.com/", strings.NewReader("Something longer than 10")))
	assert.Equal(t, http.StatusMovedPermanently, statusCode)
	assert.Empty(t, body)

	serviceOptions.Hosts = []string{"other.example.com"}
	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders, serviceOptions, targetOptions, defaultDeploymentOptions))

	statusCode, body = sendRequest(router, httptest.NewRequest(http.MethodPost, "http://other.example.com/", strings.NewReader("Something longer than 10")))
	assert.Equal(t, http.StatusMovedPermanently, statusCode)
	assert.Empty(t, body)
}

func TestRouter_CanonicalHostRedirect(t *testing.T) {
	router := testRouter(t)
	_, target := testBackend(t, "first", http.StatusOK)

	serviceOptions := defaultServiceOptions
	serviceOptions.Hosts = []string{"example.com", "www.example.com"}
	serviceOptions.CanonicalHost = "example.com"

	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	statusCode, _ := sendGETRequest(router, "http://www.example.com/")
	assert.Equal(t, http.StatusMovedPermanently, statusCode)

	statusCode, body := sendGETRequest(router, "http://example.com/")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "first", body)
}

func TestRouter_CanonicalHostRedirectWithTLS(t *testing.T) {
	router := testRouter(t)
	_, target := testBackend(t, "first", http.StatusOK)

	serviceOptions := defaultServiceOptions
	serviceOptions.Hosts = []string{"example.com", "www.example.com"}
	serviceOptions.CanonicalHost = "example.com"
	serviceOptions.TLSEnabled = true
	serviceOptions.TLSRedirect = true

	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	// Should go directly to https://example.com in a single redirect
	statusCode, _ := sendGETRequest(router, "http://www.example.com/")
	assert.Equal(t, http.StatusMovedPermanently, statusCode)

	// HTTPS request to non-canonical host should redirect to canonical host but remain HTTPS
	req := httptest.NewRequest(http.MethodGet, "https://www.example.com/", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusMovedPermanently, w.Result().StatusCode)
}

func TestRouter_LookupsWaitForDeploymentToComplete(t *testing.T) {
	router := testRouter(t)
	_, target := testBackend(t, "first", http.StatusOK)

	oldOptions := normalizedServiceOptions(ServiceOptions{Hosts: []string{"first.example.com"}, PathPrefixes: []string{"/api"}, StripPrefix: true})
	newOptions := normalizedServiceOptions(ServiceOptions{Hosts: []string{"second.example.com"}, PathPrefixes: []string{"/shop"}, StripPrefix: false})
	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders, oldOptions, defaultTargetOptions, defaultDeploymentOptions))

	lb, err := router.createLoadBalancer([]string{target}, defaultEmptyReaders, newOptions, defaultTargetOptions, defaultDeploymentOptions)
	require.NoError(t, err)

	type lookup struct {
		service *Service
		prefix  string
	}
	oldRoute := make(chan lookup, 1)

	replaced, err := router.installLoadBalancer("service1", TargetSlotActive, lb, newOptions, func() (*Service, error) {
		service, err := router.createOrUpdateService("service1", newOptions, defaultTargetOptions)

		// The service has its new options, but its new routes are not in place
		// yet. A lookup must not be able to see one without the other.
		go func() {
			service, prefix, _ := router.serviceForRequest(httptest.NewRequest(http.MethodGet, "http://first.example.com/api", nil))
			oldRoute <- lookup{service, prefix}
		}()

		select {
		case <-oldRoute:
			t.Error("lookup completed part way through a deployment")
		case <-time.After(50 * time.Millisecond):
		}

		return service, err
	})
	require.NoError(t, err)
	replaced.Dispose()

	select {
	case result := <-oldRoute:
		assert.Nil(t, result.service)
		assert.Empty(t, result.prefix)
	case <-time.After(5 * time.Second):
		t.Fatal("lookup did not complete")
	}

	service, prefix, _ := router.serviceForRequest(httptest.NewRequest(http.MethodGet, "http://second.example.com/shop", nil))
	require.NotNil(t, service)
	assert.Equal(t, "/shop", prefix)
	assert.False(t, service.options.StripPrefix)
}

func TestRouter_ConcurrentLookupsDuringDeployAndRemove(t *testing.T) {
	router := testRouter(t)
	_, target := testBackend(t, "ok", http.StatusOK)
	certPath, keyPath := prepareTestCertificateFiles(t)

	options := defaultServiceOptions
	options.Hosts = []string{"*.example.com"}
	options.TLSEnabled = true
	options.TLSRedirect = false
	options.TLSPolicy = TLSPolicyTLS13
	options.TLSCertificatePath = certPath
	options.TLSPrivateKeyPath = keyPath

	done := make(chan struct{})
	var wg sync.WaitGroup
	t.Cleanup(func() {
		close(done)
		wg.Wait()
	})

	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}

				req := httptest.NewRequest(http.MethodGet, "http://customer-with-a-long-account-name.example.com/", nil)
				service, prefix, policy := router.serviceForRequest(req)
				if service != nil {
					assert.Equal(t, "service1", service.name)
					assert.Equal(t, rootPath, prefix)
					assert.Equal(t, TLSPolicyTLS13, policy)
				} else {
					assert.Empty(t, prefix)
					assert.Equal(t, DefaultTLSPolicy, policy)
				}

				cert, err := router.GetCertificate(&tls.ClientHelloInfo{ServerName: "customer-with-a-long-account-name.example.com"})
				if err != nil {
					assert.ErrorIs(t, err, ErrorUnknownServerName)
				} else {
					assert.NotNil(t, cert)
				}
			}
		})
	}

	for range 20 {
		require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders, options, defaultTargetOptions, defaultDeploymentOptions))
		require.NoError(t, router.RemoveService("service1"))
	}
}

func TestRouter_CanonicalHostRedirectKeepsPort(t *testing.T) {
	router := testRouter(t)
	_, target := testBackend(t, "first", http.StatusOK)

	options := defaultServiceOptions
	options.CanonicalHost = "shop.example.com:8443"
	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders, options, defaultTargetOptions, defaultDeploymentOptions))

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://alias.example.com/products", nil))

	assert.Equal(t, http.StatusMovedPermanently, w.Code)
	assert.Equal(t, "http://shop.example.com:8443/products", w.Header().Get("Location"))
}

func TestRouter_DeploymentsWithErrorsDoNotUpdateService(t *testing.T) {
	router := testRouter(t)
	_, target := testBackend(t, "first", http.StatusOK)

	ensureServiceIsHealthy := func() {
		statusCode, body := sendRequest(router, httptest.NewRequest(http.MethodPost, "http://example.com/", strings.NewReader("Hello")))
		assert.Equal(t, http.StatusOK, statusCode)
		assert.Equal(t, "first", body)
	}

	serviceOptions := defaultServiceOptions
	serviceOptions.Hosts = []string{"example.com"}

	targetOptions := defaultTargetOptions

	assert.NoFileExists(t, router.statePath)
	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders, serviceOptions, targetOptions, defaultDeploymentOptions))
	ensureServiceIsHealthy()
	require.FileExists(t, router.statePath)

	ensureStateWasNotSaved := func() {
		f, err := os.OpenFile(router.statePath, os.O_RDONLY, 0600)
		require.NoError(t, err)

		var services []*Service
		require.NoError(t, json.NewDecoder(f).Decode(&services), "if this test failed it means an invalid config prevents the system from booting")

		sm := NewServiceMap()
		for _, service := range services {
			sm.Set(service)
		}
		persistedOptions := sm.Get("service1").options
		persistedTargetOptions := sm.Get("service1").targetOptions

		assert.Equal(t, serviceOptions.TLSPrivateKeyPath, persistedOptions.TLSPrivateKeyPath)
		assert.Equal(t, serviceOptions.TLSCertificatePath, persistedOptions.TLSCertificatePath)
		assert.Equal(t, serviceOptions.TLSEnabled, persistedOptions.TLSEnabled)
		assert.Equal(t, serviceOptions.ErrorPagePath, persistedOptions.ErrorPagePath)
		assert.Equal(t, targetOptions.BufferRequests, persistedTargetOptions.BufferRequests)
	}

	t.Run("custom TLS that is not valid", func(t *testing.T) {
		newServiceOptions := ServiceOptions{TLSEnabled: true, TLSCertificatePath: "not valid", TLSPrivateKeyPath: "not valid"}
		newTargetOptions := TargetOptions{BufferRequests: true, HealthCheckConfig: defaultHealthCheckConfig}

		require.Error(t, router.DeployService("service1", []string{target}, defaultEmptyReaders, newServiceOptions, newTargetOptions, defaultDeploymentOptions))

		ensureServiceIsHealthy()
		ensureStateWasNotSaved()
	})

	t.Run("custom error pages that are not valid", func(t *testing.T) {
		newServiceOptions := ServiceOptions{ErrorPagePath: "not valid"}
		newTargetOptions := TargetOptions{BufferRequests: true, HealthCheckConfig: defaultHealthCheckConfig}

		require.Error(t, router.DeployService("service1", []string{target}, defaultEmptyReaders, newServiceOptions, newTargetOptions, defaultDeploymentOptions))

		ensureServiceIsHealthy()
		ensureStateWasNotSaved()
	})
}

func TestRouter_UpdatingPauseStateIndependentlyOfDeployments(t *testing.T) {
	router := testRouter(t)
	_, target := testBackend(t, "first", http.StatusOK)

	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders, defaultServiceOptions, defaultTargetOptions, defaultDeploymentOptions))
	router.PauseService("service1", time.Second, time.Millisecond*10)

	statusCode, _ := sendRequest(router, httptest.NewRequest(http.MethodPost, "http://example.com/", strings.NewReader("Something longer than 10")))
	assert.Equal(t, http.StatusGatewayTimeout, statusCode)

	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders, defaultServiceOptions, defaultTargetOptions, defaultDeploymentOptions))

	statusCode, _ = sendRequest(router, httptest.NewRequest(http.MethodPost, "http://example.com/", strings.NewReader("Something longer than 10")))
	assert.Equal(t, http.StatusGatewayTimeout, statusCode)

	router.ResumeService("service1")

	statusCode, _ = sendRequest(router, httptest.NewRequest(http.MethodPost, "http://example.com/", strings.NewReader("Something longer than 10")))
	assert.Equal(t, http.StatusOK, statusCode)
}

func TestRouter_ChangingHostForService(t *testing.T) {
	router := testRouter(t)
	_, first := testBackend(t, "first", http.StatusOK)
	_, second := testBackend(t, "second", http.StatusOK)

	serviceOptions := defaultServiceOptions
	serviceOptions.Hosts = []string{"dummy.example.com"}
	require.NoError(t, router.DeployService("service1", []string{first}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	statusCode, body := sendGETRequest(router, "http://dummy.example.com/")

	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "first", body)

	serviceOptions.Hosts = []string{"dummy2.example.com"}
	require.NoError(t, router.DeployService("service1", []string{second}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	statusCode, body = sendGETRequest(router, "http://dummy2.example.com/")

	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "second", body)

	statusCode, _ = sendGETRequest(router, "http://dummy.example.com/")
	assert.Equal(t, http.StatusNotFound, statusCode)
}

func TestRouter_ReusingHost(t *testing.T) {
	router := testRouter(t)
	_, first := testBackend(t, "first", http.StatusOK)
	_, second := testBackend(t, "second", http.StatusOK)

	serviceOptions := defaultServiceOptions
	serviceOptions.Hosts = []string{"example.com"}

	require.NoError(t, router.DeployService("service1", []string{first}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	err := router.DeployService("service2", []string{second}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions)
	require.Equal(t, ErrorHostInUse, err)

	statusCode, body := sendGETRequest(router, "http://example.com/")

	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "first", body)
}

func TestRouter_ReusingEmptyHost(t *testing.T) {
	router := testRouter(t)
	_, first := testBackend(t, "first", http.StatusOK)
	_, second := testBackend(t, "second", http.StatusOK)

	require.NoError(t, router.DeployService("service1", []string{first}, defaultEmptyReaders, defaultServiceOptions, defaultTargetOptions, defaultDeploymentOptions))
	err := router.DeployService("service12", []string{second}, defaultEmptyReaders, defaultServiceOptions, defaultTargetOptions, defaultDeploymentOptions)

	require.Equal(t, ErrorHostInUse, err)

	statusCode, body := sendGETRequest(router, "http://anything.example.com/")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "first", body)
}

func TestRouter_RoutingMultipleHosts(t *testing.T) {
	router := testRouter(t)
	_, first := testBackend(t, "first", http.StatusOK)
	_, second := testBackend(t, "second", http.StatusOK)

	serviceOptions := defaultServiceOptions
	serviceOptions.Hosts = []string{"s1.example.com"}
	require.NoError(t, router.DeployService("service1", []string{first}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))
	serviceOptions.Hosts = []string{"s2.example.com"}
	require.NoError(t, router.DeployService("service2", []string{second}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	statusCode, body := sendGETRequest(router, "http://s1.example.com/")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "first", body)

	statusCode, body = sendGETRequest(router, "http://s2.example.com/")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "second", body)
}

func TestRouter_PathBasedRoutingCookiePrefixPrefix(t *testing.T) {
	checkRequest := func(scopeCookiePaths bool, path string, expectedCookiePath string) {
		router := testRouter(t)
		_, backend1 := testBackendWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
			http.SetCookie(w, &http.Cookie{
				Name:     "session",
				Value:    "secret",
				Path:     "/something",
				HttpOnly: true,
			})
			w.WriteHeader(http.StatusOK)
		})
		_, backend2 := testBackendWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
			http.SetCookie(w, &http.Cookie{
				Name:     "session",
				Value:    "secret",
				Path:     "/",
				HttpOnly: true,
			})
			w.WriteHeader(http.StatusOK)
		})

		serviceOptions := defaultServiceOptions
		serviceOptions.StripPrefix = true
		targetOptions := defaultTargetOptions
		targetOptions.ScopeCookiePaths = scopeCookiePaths

		serviceOptions.PathPrefixes = []string{"/api", "/app"}
		require.NoError(t, router.DeployService("service1", []string{backend1}, defaultEmptyReaders, serviceOptions, targetOptions, defaultDeploymentOptions))
		serviceOptions.PathPrefixes = []string{"/chat"}
		require.NoError(t, router.DeployService("service2", []string{backend2}, defaultEmptyReaders, serviceOptions, targetOptions, defaultDeploymentOptions))

		req := httptest.NewRequest(http.MethodGet, path, nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Result().StatusCode)
		require.Len(t, w.Result().Cookies(), 1)

		cookie := w.Result().Cookies()[0]
		assert.Equal(t, expectedCookiePath, cookie.Path)
	}

	checkRequest(true, "/app", "/app/something")
	checkRequest(true, "/api", "/api/something")
	checkRequest(false, "/app", "/something")
	checkRequest(false, "/api", "/something")

	checkRequest(true, "/chat", "/chat")
	checkRequest(false, "/chat", "/")
}

func TestRouter_PathBasedRoutingCookiePrefixThirdPartyDomain(t *testing.T) {
	router := testRouter(t)
	_, backend := testBackendWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{
			Name:   "first_party",
			Value:  "value1",
			Path:   "/original",
			Domain: "example.com",
		})
		http.SetCookie(w, &http.Cookie{
			Name:   "third_party",
			Value:  "value2",
			Path:   "/original",
			Domain: "other.com",
		})
		http.SetCookie(w, &http.Cookie{
			Name:  "no_domain",
			Value: "value3",
			Path:  "/original",
		})
		w.WriteHeader(http.StatusOK)
	})

	serviceOptions := defaultServiceOptions
	serviceOptions.StripPrefix = true
	serviceOptions.PathPrefixes = []string{"/api"}
	targetOptions := defaultTargetOptions
	targetOptions.ScopeCookiePaths = true

	require.NoError(t, router.DeployService("service", []string{backend}, defaultEmptyReaders, serviceOptions, targetOptions, defaultDeploymentOptions))

	req := httptest.NewRequest(http.MethodGet, "http://example.com/api/test", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Result().StatusCode)
	require.Len(t, w.Result().Cookies(), 3)

	cookies := w.Result().Cookies()

	// First-party cookie (domain matches request host) should be scoped
	assert.Equal(t, "first_party", cookies[0].Name)
	assert.Equal(t, "/api/original", cookies[0].Path)

	// Third-party cookie (domain doesn't match) should NOT be scoped
	assert.Equal(t, "third_party", cookies[1].Name)
	assert.Equal(t, "/original", cookies[1].Path)

	// Cookie without domain should be scoped
	assert.Equal(t, "no_domain", cookies[2].Name)
	assert.Equal(t, "/api/original", cookies[2].Path)
}

func TestRouter_PathBasedRoutingStripPrefix(t *testing.T) {
	router := testRouter(t)
	_, backend := testBackendWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(r.URL.String()))
	})

	serviceOptions := defaultServiceOptions
	serviceOptions.StripPrefix = true
	serviceOptions.Hosts = []string{"example.com"}

	require.NoError(t, router.DeployService("service1", []string{backend}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))
	serviceOptions.PathPrefixes = []string{"/app"}
	require.NoError(t, router.DeployService("service2", []string{backend}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))
	serviceOptions.PathPrefixes = []string{"/api/internal"}
	require.NoError(t, router.DeployService("service3", []string{backend}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	statusCode, body := sendGETRequest(router, "http://example.com/app/show")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "/show", body)

	statusCode, body = sendGETRequest(router, "http://example.com/app")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "/", body)

	statusCode, body = sendGETRequest(router, "http://example.com/api/internal/something?a=b")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "/something?a=b", body)

	statusCode, body = sendGETRequest(router, "http://example.com/api/external/something")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "/api/external/something", body)

	statusCode, body = sendGETRequest(router, "http://example.com/appointment")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "/appointment", body)

	serviceOptions.StripPrefix = false
	serviceOptions.PathPrefixes = []string{"/app"}
	require.NoError(t, router.DeployService("service2", []string{backend}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	statusCode, body = sendGETRequest(router, "http://example.com/app")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "/app", body)
}

func TestRouter_PathBasedRoutingMatchesCleanedPath(t *testing.T) {
	router := testRouter(t)
	_, root := testBackendWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("root " + r.RequestURI))
	})
	_, admin := testBackendWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("admin " + r.RequestURI))
	})

	serviceOptions := defaultServiceOptions
	serviceOptions.Hosts = []string{"example.com"}
	require.NoError(t, router.DeployService("root", []string{root}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))
	serviceOptions.PathPrefixes = []string{"/admin"}
	require.NoError(t, router.DeployService("admin", []string{admin}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	tests := map[string]string{
		"/admin/x":               "admin /admin/x",
		"/admin/x/":              "admin /admin/x/",
		"/admin/x?a=/../b":       "admin /admin/x?a=/../b",
		"//admin/x":              "admin //admin/x",
		"/admin//x":              "admin /admin//x",
		"/./admin/x":             "admin /./admin/x",
		"/%2e/admin/x":           "admin /%2e/admin/x",
		"/other/../admin/x":      "admin /other/../admin/x",
		"/other/%2e%2e/admin/x":  "admin /other/%2e%2e/admin/x",
		"/other/%2E%2e/admin/x":  "admin /other/%2E%2e/admin/x",
		"/other/.%2E/admin/x":    "admin /other/.%2E/admin/x",
		"/../admin/x":            "admin /../admin/x",
		"/admin/../x":            "root /admin/../x",
		"/admin/%2e%2e/x":        "root /admin/%2e%2e/x",
		"/admin/..":              "root /admin/..",
		"/admin%2Fx":             "admin /admin%2Fx",
		"/%61dmin/x":             "admin /%61dmin/x",
		"/administrator/../x/./": "root /administrator/../x/./",
		"/admin\\..\\x":          "root /admin%5C..%5Cx",
		"/x/..\\admin/y":         "root /x/..%5Cadmin/y",
	}

	for path, expected := range tests {
		statusCode, body := sendGETRequest(router, "http://example.com"+path)
		assert.Equal(t, http.StatusOK, statusCode, path)
		assert.Equal(t, expected, body, path)
	}
}

func TestRouter_PathBasedRoutingStripPrefixForwardsCleanedPath(t *testing.T) {
	router := testRouter(t)
	_, backend := testBackendWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(r.RequestURI))
	})

	serviceOptions := defaultServiceOptions
	serviceOptions.StripPrefix = true
	serviceOptions.PathPrefixes = []string{"/admin"}
	require.NoError(t, router.DeployService("admin", []string{backend}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	tests := map[string]string{
		"/admin/x":       "/x",
		"/admin":         "/",
		"/admin/":        "/",
		"//admin/x":      "/x",
		"/./admin/x/":    "/x/",
		"/admin/./x//y/": "/x/y/",
		"/admin/a%2Fb/c": "/a/b/c",
		"/admin/a%20b":   "/a%20b",
		"/%61dmin/x":     "/x",
	}

	for path, expected := range tests {
		statusCode, body := sendGETRequest(router, "http://example.com"+path)
		assert.Equal(t, http.StatusOK, statusCode, path)
		assert.Equal(t, expected, body, path)
	}

	statusCode, _ := sendGETRequest(router, "http://example.com/admin/..%2f..%2fsecret")
	assert.Equal(t, http.StatusNotFound, statusCode)
}

func TestRouter_HostRoutingForwardsPathUntouched(t *testing.T) {
	router := testRouter(t)
	_, backend := testBackendWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(r.RequestURI))
	})

	require.NoError(t, router.DeployService("service1", []string{backend}, defaultEmptyReaders, defaultServiceOptions, defaultTargetOptions, defaultDeploymentOptions))

	for _, path := range []string{"//x", "/a/./b", "/a/../b", "/a/%2e%2e/b", "/a%2Fb"} {
		statusCode, body := sendGETRequest(router, "http://example.com"+path)
		assert.Equal(t, http.StatusOK, statusCode, path)
		assert.Equal(t, path, body, path)
	}
}

func TestRouter_HealthCheckWhilePausedWithPathPrefix(t *testing.T) {
	router := testRouter(t)
	_, backend := testBackend(t, "ok", http.StatusOK)

	serviceOptions := defaultServiceOptions
	serviceOptions.PathPrefixes = []string{"/api"}
	serviceOptions.StripPrefix = true
	require.NoError(t, router.DeployService("service1", []string{backend}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	serviceOptions = defaultServiceOptions
	serviceOptions.PathPrefixes = []string{"/admin"}
	serviceOptions.StripPrefix = false
	targetOptions := defaultTargetOptions
	targetOptions.HealthCheckConfig.Path = "/admin/up"
	require.NoError(t, router.DeployService("service2", []string{backend}, defaultEmptyReaders, serviceOptions, targetOptions, defaultDeploymentOptions))

	require.NoError(t, router.PauseService("service1", time.Second, time.Millisecond*10))
	require.NoError(t, router.PauseService("service2", time.Second, time.Millisecond*10))

	// Health checks succeed while paused, with the health check path matched
	// against the target's view of the path
	statusCode, _ := sendGETRequest(router, "http://example.com/api/up")
	assert.Equal(t, http.StatusOK, statusCode)

	statusCode, _ = sendGETRequest(router, "http://example.com/admin/up")
	assert.Equal(t, http.StatusOK, statusCode)

	// Other requests are still paused
	statusCode, _ = sendGETRequest(router, "http://example.com/api/other")
	assert.Equal(t, http.StatusGatewayTimeout, statusCode)
}

func TestRouter_PathBasedRoutingWithHosts(t *testing.T) {
	router := testRouter(t)
	_, first := testBackend(t, "first", http.StatusOK)
	_, second := testBackend(t, "second", http.StatusOK)

	serviceOptions := defaultServiceOptions
	serviceOptions.Hosts = []string{"example.com"}

	serviceOptions.PathPrefixes = []string{"/first"}
	require.NoError(t, router.DeployService("service1", []string{first}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))
	serviceOptions.PathPrefixes = []string{"/second"}
	require.NoError(t, router.DeployService("service2", []string{second}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	statusCode, body := sendGETRequest(router, "http://example.com/first")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "first", body)

	statusCode, body = sendGETRequest(router, "http://example.com/second")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "second", body)

	statusCode, _ = sendGETRequest(router, "http://example.com/third")
	assert.Equal(t, http.StatusNotFound, statusCode)

	statusCode, _ = sendGETRequest(router, "http://example.com/")
	assert.Equal(t, http.StatusNotFound, statusCode)
}

func TestRouter_PathBasedRoutingWithDefaultHost(t *testing.T) {
	router := testRouter(t)
	_, first := testBackend(t, "first", http.StatusOK)
	_, second := testBackend(t, "second", http.StatusOK)
	_, third := testBackend(t, "third", http.StatusOK)

	serviceOptions := defaultServiceOptions
	serviceOptions.PathPrefixes = []string{"/first"}
	require.NoError(t, router.DeployService("service1", []string{first}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))
	serviceOptions.PathPrefixes = []string{"/second"}
	require.NoError(t, router.DeployService("service2", []string{second}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))
	serviceOptions.Hosts = []string{"third.example.com"}
	serviceOptions.PathPrefixes = []string{"/second"}
	require.NoError(t, router.DeployService("service3", []string{third}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	statusCode, body := sendGETRequest(router, "http://example.com/first")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "first", body)

	statusCode, body = sendGETRequest(router, "http://example.com/second")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "second", body)

	statusCode, body = sendGETRequest(router, "http://third.example.com/second/path")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "third", body)

	statusCode, _ = sendGETRequest(router, "http://example.com/")
	assert.Equal(t, http.StatusNotFound, statusCode)
}

func TestRouter_TargetWithoutHostActsAsWildcard(t *testing.T) {
	router := testRouter(t)
	_, first := testBackend(t, "first", http.StatusOK)
	_, second := testBackend(t, "second", http.StatusOK)

	serviceOptions := defaultServiceOptions
	serviceOptions.Hosts = []string{"s1.example.com"}
	require.NoError(t, router.DeployService("service1", []string{first}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))
	require.NoError(t, router.DeployService("default", []string{second}, defaultEmptyReaders, defaultServiceOptions, defaultTargetOptions, defaultDeploymentOptions))

	statusCode, body := sendGETRequest(router, "http://s1.example.com/")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "first", body)

	statusCode, body = sendGETRequest(router, "http://s2.example.com/")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "second", body)

	statusCode, body = sendGETRequest(router, "http://s3.example.com/")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "second", body)
}

func TestRouter_TargetsAllowWildcardSubdomains(t *testing.T) {
	router := testRouter(t)
	_, first := testBackend(t, "first", http.StatusOK)
	_, second := testBackend(t, "second", http.StatusOK)
	_, fallback := testBackend(t, "fallback", http.StatusOK)

	serviceOptions := defaultServiceOptions
	serviceOptions.Hosts = []string{"*.first.example.com"}
	require.NoError(t, router.DeployService("first", []string{first}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))
	serviceOptions.Hosts = []string{"*.second.example.com"}
	require.NoError(t, router.DeployService("second", []string{second}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))
	require.NoError(t, router.DeployService("fallback", []string{fallback}, defaultEmptyReaders, defaultServiceOptions, defaultTargetOptions, defaultDeploymentOptions))

	statusCode, body := sendGETRequest(router, "http://app.first.example.com/")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "first", body)

	statusCode, body = sendGETRequest(router, "http://api.second.example.com/")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "second", body)

	statusCode, body = sendGETRequest(router, "http://something-else.example.com/")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "fallback", body)
}

func TestRouter_WildcardDomainsCannotBeUsedWithAutomaticTLS(t *testing.T) {
	router := testRouter(t)
	_, first := testBackend(t, "first", http.StatusOK)

	serviceOptions := defaultServiceOptions
	serviceOptions.Hosts = []string{"first.example.com", "*.first.example.com"}
	serviceOptions.TLSEnabled = true

	err := router.DeployService("first", []string{first}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions)
	require.Equal(t, ErrorAutomaticTLSDoesNotSupportWildcards, err)
}

func TestRouter_ServiceFailingToBecomeHealthy(t *testing.T) {
	router := testRouter(t)
	_, target := testBackend(t, "", http.StatusInternalServerError)

	deploymentOptions := defaultDeploymentOptions
	deploymentOptions.DeployTimeout = time.Millisecond * 20
	err := router.DeployService("example", []string{target}, defaultEmptyReaders, defaultServiceOptions, defaultTargetOptions, deploymentOptions)
	assert.ErrorIs(t, err, ErrorTargetFailedToBecomeHealthy)

	statusCode, _ := sendGETRequest(router, "http://example.com/")

	assert.Equal(t, http.StatusNotFound, statusCode)
}

func TestRouter_EnablingRollout(t *testing.T) {
	router := testRouter(t)
	_, first := testBackend(t, "first", http.StatusOK)
	_, second := testBackend(t, "second", http.StatusOK)

	require.NoError(t, router.DeployService("service1", []string{first}, defaultEmptyReaders, defaultServiceOptions, defaultTargetOptions, defaultDeploymentOptions))

	assert.Equal(t, ErrorRolloutTargetNotSet, router.SetRolloutSplit("service1", 0, []string{"1"}))
	assert.Equal(t, ErrorRolloutTargetNotSet, router.EnableRollout("service1"))
	assert.Equal(t, ErrorRolloutTargetNotSet, router.DisableRollout("service1"))
	assert.Equal(t, ErrorServiceNotFound, router.EnableRollout("service2"))
	assert.Equal(t, ErrorServiceNotFound, router.DisableRollout("service2"))

	require.NoError(t, router.SetRolloutTargets("service1", []string{second}, defaultEmptyReaders, defaultDeploymentOptions))

	checkResponse := func(expected string) {
		req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
		req.AddCookie(&http.Cookie{Name: "kamal-rollout", Value: "1"})
		statusCode, body := sendRequest(router, req)
		assert.Equal(t, http.StatusOK, statusCode)
		assert.Equal(t, expected, body)
	}

	checkResponse("first")

	require.NoError(t, router.SetRolloutSplit("service1", 0, []string{"1"}))
	checkResponse("first")

	require.NoError(t, router.EnableRollout("service1"))
	checkResponse("second")

	require.NoError(t, router.DisableRollout("service1"))
	checkResponse("first")

	require.NoError(t, router.EnableRollout("service1"))
	checkResponse("second")

	require.NoError(t, router.SetRolloutSplit("service1", 0, []string{"2"}))
	checkResponse("first")

	require.NoError(t, router.SetRolloutSplit("service1", 0, []string{"1"}))
	checkResponse("second")
}

func TestRouter_EnablingRolloutBeforeSettingSplit(t *testing.T) {
	router := testRouter(t)
	_, first := testBackend(t, "first", http.StatusOK)
	_, second := testBackend(t, "second", http.StatusOK)

	require.NoError(t, router.DeployService("service1", []string{first}, defaultEmptyReaders, defaultServiceOptions, defaultTargetOptions, defaultDeploymentOptions))
	require.NoError(t, router.SetRolloutTargets("service1", []string{second}, defaultEmptyReaders, defaultDeploymentOptions))

	checkResponse := func(expected string) {
		req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
		req.AddCookie(&http.Cookie{Name: "kamal-rollout", Value: "1"})
		statusCode, body := sendRequest(router, req)
		assert.Equal(t, http.StatusOK, statusCode)
		assert.Equal(t, expected, body)
	}

	require.NoError(t, router.EnableRollout("service1"))
	checkResponse("first")

	require.NoError(t, router.SetRolloutSplit("service1", 0, []string{"1"}))
	checkResponse("second")
}

func TestRouter_RemovingRollout(t *testing.T) {
	router := testRouter(t)
	_, first := testBackend(t, "first", http.StatusOK)
	_, second := testBackend(t, "second", http.StatusOK)

	require.NoError(t, router.DeployService("service1", []string{first}, defaultEmptyReaders, defaultServiceOptions, defaultTargetOptions, defaultDeploymentOptions))
	assert.Equal(t, ErrorRolloutTargetNotSet, router.RemoveRolloutTargets("service1", DefaultDrainTimeout))
	assert.Equal(t, ErrorServiceNotFound, router.RemoveRolloutTargets("service2", DefaultDrainTimeout))

	require.NoError(t, router.SetRolloutTargets("service1", []string{second}, defaultEmptyReaders, defaultDeploymentOptions))
	require.NoError(t, router.SetRolloutSplit("service1", 0, []string{"1"}))
	require.NoError(t, router.EnableRollout("service1"))

	checkResponse := func(expected string) {
		req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
		req.AddCookie(&http.Cookie{Name: "kamal-rollout", Value: "1"})
		statusCode, body := sendRequest(router, req)
		assert.Equal(t, http.StatusOK, statusCode)
		assert.Equal(t, expected, body)
	}

	checkResponse("second")

	require.NoError(t, router.RemoveRolloutTargets("service1", DefaultDrainTimeout))
	checkResponse("first")

	assert.Equal(t, ErrorRolloutTargetNotSet, router.SetRolloutSplit("service1", 0, []string{"1"}))
}

func TestRouter_ListActiveServices(t *testing.T) {
	router := testRouter(t)
	_, first := testBackend(t, "first", http.StatusOK)
	_, second := testBackend(t, "second", http.StatusOK)
	_, third := testBackend(t, "third", http.StatusOK)
	_, fourth := testBackend(t, "fourth", http.StatusOK)

	_, reader := testBackend(t, "reader", http.StatusOK)

	tlsServiceOptions := defaultServiceOptions
	tlsServiceOptions.Hosts = []string{"example.com"}
	tlsServiceOptions.TLSEnabled = true
	require.NoError(t, router.DeployService("service1", []string{first}, []string{reader}, tlsServiceOptions, defaultTargetOptions, defaultDeploymentOptions))

	pathServiceOptions := defaultServiceOptions
	pathServiceOptions.PathPrefixes = []string{"/app"}
	require.NoError(t, router.DeployService("service2", []string{second}, defaultEmptyReaders, pathServiceOptions, defaultTargetOptions, defaultDeploymentOptions))

	mixedHostServiceOptions := defaultServiceOptions
	mixedHostServiceOptions.Hosts = []string{"example.org", ""}
	require.NoError(t, router.DeployService("service3", []string{fourth}, defaultEmptyReaders, mixedHostServiceOptions, defaultTargetOptions, defaultDeploymentOptions))

	services := router.ListActiveServices()
	assert.Len(t, services, 3)

	service1 := services["service1"]
	assert.Equal(t, nonNullList{"example.com"}, service1.Hosts)
	assert.Equal(t, nonNullList{"/"}, service1.PathPrefixes)
	assert.Equal(t, nonNullList{first}, service1.Targets)
	assert.Equal(t, nonNullList{reader}, service1.ReadTargets)
	assert.True(t, service1.TLS)
	assert.Equal(t, "running", service1.State)
	assert.Equal(t, RolloutDescription{Allowlist: nonNullList{}}, service1.Rollout)

	service2 := services["service2"]
	assert.Equal(t, nonNullList{"*"}, service2.Hosts)
	assert.Equal(t, nonNullList{"/app"}, service2.PathPrefixes)
	assert.Equal(t, nonNullList{second}, service2.Targets)
	assert.Empty(t, service2.ReadTargets)
	assert.False(t, service2.TLS)
	assert.Equal(t, "running", service2.State)
	assert.False(t, service2.Rollout.Enabled)

	assert.Equal(t, nonNullList{"example.org", "*"}, services["service3"].Hosts)

	require.NoError(t, router.PauseService("service1", time.Second, time.Second))

	services = router.ListActiveServices()
	assert.Equal(t, "paused", services["service1"].State)
	assert.Equal(t, "running", services["service2"].State)

	require.NoError(t, router.ResumeService("service1"))
	require.NoError(t, router.SetRolloutTargets("service2", []string{third}, defaultEmptyReaders, defaultDeploymentOptions))

	services = router.ListActiveServices()
	assert.Equal(t, nonNullList{third}, services["service2"].Rollout.Targets)
	assert.False(t, services["service2"].Rollout.Enabled)

	require.NoError(t, router.SetRolloutSplit("service2", 50, []string{"key1"}))
	require.NoError(t, router.EnableRollout("service2"))

	services = router.ListActiveServices()
	assert.Equal(t, "running", services["service1"].State)
	assert.False(t, services["service1"].Rollout.Enabled)
	assert.Equal(t, RolloutDescription{
		Enabled:     true,
		Percentage:  50,
		Allowlist:   nonNullList{"key1"},
		Targets:     nonNullList{third},
		ReadTargets: nonNullList{},
	}, services["service2"].Rollout)

	require.NoError(t, router.DisableRollout("service2"))

	services = router.ListActiveServices()
	rollout := services["service2"].Rollout
	assert.False(t, rollout.Enabled)
	assert.Equal(t, 50, rollout.Percentage)
	assert.Equal(t, nonNullList{"key1"}, rollout.Allowlist)
}

func TestRouter_ListActiveServices_EmptyListsSurviveGobAsJSON(t *testing.T) {
	router := testRouter(t)
	_, target := testBackend(t, "first", http.StatusOK)
	require.NoError(t, router.DeployService("service1", []string{target}, defaultEmptyReaders, defaultServiceOptions, defaultTargetOptions, defaultDeploymentOptions))

	var buffer bytes.Buffer
	require.NoError(t, gob.NewEncoder(&buffer).Encode(router.ListActiveServices()))

	var services ServiceDescriptionMap
	require.NoError(t, gob.NewDecoder(&buffer).Decode(&services))

	output, err := json.Marshal(services)
	require.NoError(t, err)
	assert.NotContains(t, string(output), "null")
	assert.Contains(t, string(output), `"read_targets":[]`)
	assert.Contains(t, string(output), `"allowlist":[]`)
}

func TestRouter_RestoreLastSavedState(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")

	_, first := testBackend(t, "first", http.StatusOK)
	_, second := testBackend(t, "second", http.StatusOK)
	_, third := testBackend(t, "third", http.StatusOK)

	router := NewRouter(statePath)
	require.NoError(t, router.DeployService("default", []string{first}, defaultEmptyReaders, defaultServiceOptions, defaultTargetOptions, defaultDeploymentOptions))

	serviceOptions := defaultServiceOptions
	serviceOptions.Hosts = []string{"other.example.com"}
	serviceOptions.TLSEnabled = true
	serviceOptions.TLSRedirect = true
	require.NoError(t, router.DeployService("other1", []string{second}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))
	serviceOptions.PathPrefixes = []string{"/api"}
	serviceOptions.TLSEnabled = false
	serviceOptions.TLSRedirect = false
	require.NoError(t, router.DeployService("other2", []string{third}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	statusCode, body := sendGETRequest(router, "http://something.example.com/")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "first", body)

	statusCode, _ = sendGETRequest(router, "http://other.example.com/")
	assert.Equal(t, http.StatusMovedPermanently, statusCode)

	statusCode, body = sendGETRequest(router, "https://other.example.com/api")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "third", body)

	router = NewRouter(statePath)
	router.RestoreLastSavedState()

	statusCode, body = sendGETRequest(router, "http://something.example.com/")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "first", body)

	statusCode, _ = sendGETRequest(router, "http://other.example.com/")
	assert.Equal(t, http.StatusMovedPermanently, statusCode)

	statusCode, body = sendGETRequest(router, "https://other.example.com/api")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "third", body)
}

func TestRouter_RestoreLastSavedState_TLSOnDemandURL(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")

	allowServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("host") == "allowed.example.com" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer allowServer.Close()

	_, target := testBackend(t, "first", http.StatusOK)

	serviceOptions := defaultServiceOptions
	serviceOptions.TLSEnabled = true
	serviceOptions.TLSOnDemandURL = allowServer.URL

	router := NewRouter(statePath)
	require.NoError(t, router.DeployService("ondemand", []string{target}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	router = NewRouter(statePath)
	require.NoError(t, router.RestoreLastSavedState())

	service := router.services.Get("ondemand")
	require.NotNil(t, service)

	manager, ok := service.certManager.(*autocert.Manager)
	require.True(t, ok)
	require.NotNil(t, manager.HostPolicy)

	assert.NoError(t, manager.HostPolicy(context.Background(), "allowed.example.com"))
	assert.Error(t, manager.HostPolicy(context.Background(), "denied.example.com"))
}

func TestRouter_ServiceForRequestDoesNotAllocate(t *testing.T) {
	router := testRoutingTable()

	for _, tc := range routingTestCases {
		t.Run(tc.name, func(t *testing.T) {
			req := tc.request(t, router)

			assert.Zero(t, testing.AllocsPerRun(1000, func() {
				router.serviceForRequest(req)
			}))
		})
	}
}

func BenchmarkRouter_ServiceForRequest(b *testing.B) {
	router := testRoutingTable()

	for _, tc := range routingTestCases {
		b.Run(tc.name, func(b *testing.B) {
			req := tc.request(b, router)

			b.ReportAllocs()
			for b.Loop() {
				router.serviceForRequest(req)
			}
		})
	}
}

func BenchmarkRouter_ServiceForRequestParallel(b *testing.B) {
	router := testRoutingTable()
	req := routingTestCases[len(routingTestCases)-1].request(b, router)

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			router.serviceForRequest(req)
		}
	})
}

// Helpers

type routingTestCase struct {
	name    string
	host    string
	path    string
	service string
	prefix  string
	policy  TLSPolicy
}

var routingTestCases = []routingTestCase{
	{"exact host", "customer-500.example.net", "/projects", "custom-domains", "/", TLSPolicyTLS12},
	{"exact host with port", "customer-500.example.net:8443", "/projects", "custom-domains", "/", TLSPolicyTLS12},
	{"default host", "unknown.example.org", "/projects", "default", "/", TLSPolicyTLS12},
	{"short wildcard", "acme.example.com", "/projects", "short-wildcard", "/", TLSPolicyTLS13},
	{"long wildcard", "acme.customers.production.example-company.com", "/projects", "long-wildcard", "/", TLSPolicyTLS13},
	{"long wildcard, nested path", "acme.customers.production.example-company.com", "/api/v1/organizations/acme/projects", "long-wildcard-api-v1", "/api/v1", TLSPolicyTLS13},
	{"long wildcard, trailing slash", "acme.customers.production.example-company.com", "/api/v1/organizations/acme/projects/", "long-wildcard-api-v1", "/api/v1", TLSPolicyTLS13},
	{"long wildcard, root fallback", "acme.customers.production.example-company.com", "/organizations/acme/projects/roadmap", "long-wildcard", "/", TLSPolicyTLS13},
}

// request returns a request for the test case, having first checked that the
// router resolves it as expected.
func (tc routingTestCase) request(tb testing.TB, router *Router) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "http://"+tc.host+tc.path, nil)

	service, prefix, policy := router.serviceForRequest(req)
	require.NotNil(tb, service)
	require.Equal(tb, tc.service, service.name)
	require.Equal(tb, tc.prefix, prefix)
	require.Equal(tb, tc.policy, policy)

	return req
}

// testRoutingTable returns a router with the services that routingTestCases
// refer to. The services have no targets, so are only suitable for lookups.
func testRoutingTable() *Router {
	customDomains := make([]string, 1000)
	for i := range customDomains {
		customDomains[i] = fmt.Sprintf("customer-%d.example.net", i)
	}
	longWildcard := []string{"*.customers.production.example-company.com"}

	router := NewRouter("")
	for name, options := range map[string]ServiceOptions{
		"default":              {},
		"custom-domains":       {Hosts: customDomains},
		"short-wildcard":       {Hosts: []string{"*.example.com"}, TLSPolicy: TLSPolicyTLS13},
		"long-wildcard":        {Hosts: longWildcard, TLSPolicy: TLSPolicyTLS13},
		"long-wildcard-api":    {Hosts: longWildcard, PathPrefixes: []string{"/api"}},
		"long-wildcard-api-v1": {Hosts: longWildcard, PathPrefixes: []string{"/api/v1"}},
	} {
		router.services.Set(&Service{name: name, options: normalizedServiceOptions(options)})
	}
	return router
}

func testRouter(t *testing.T) *Router {
	statePath := filepath.Join(t.TempDir(), "state.json")
	return NewRouter(statePath)
}

func sendGETRequest(router *Router, url string) (int, string) {
	req := httptest.NewRequest(http.MethodGet, url, nil)
	return sendRequest(router, req)
}

func sendRequest(router *Router, req *http.Request) (int, string) {
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w.Result().StatusCode, string(w.Body.String())
}

func TestRouter_RestoreLastSavedState_TLSPolicy(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	_, target := testBackend(t, "first", http.StatusOK)

	router := NewRouter(statePath)

	serviceOptions := defaultServiceOptions
	serviceOptions.Hosts = []string{"default.example.com"}
	serviceOptions.TLSEnabled = true
	require.NoError(t, router.DeployService("default", []string{target}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	serviceOptions.Hosts = []string{"strict.example.com"}
	serviceOptions.TLSPolicy = TLSPolicyTLS13
	require.NoError(t, router.DeployService("strict", []string{target}, defaultEmptyReaders, serviceOptions, defaultTargetOptions, defaultDeploymentOptions))

	router = NewRouter(statePath)
	require.NoError(t, router.RestoreLastSavedState())

	assert.Equal(t, TLSPolicyTLS12, router.TLSPolicyForClient(&tls.ClientHelloInfo{ServerName: "default.example.com"}))
	assert.Equal(t, TLSPolicyTLS13, router.TLSPolicyForClient(&tls.ClientHelloInfo{ServerName: "strict.example.com"}))
	assert.Equal(t, DefaultTLSPolicy, router.TLSPolicyForClient(&tls.ClientHelloInfo{ServerName: "unknown.example.com"}))
}
