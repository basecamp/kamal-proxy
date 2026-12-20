package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestServiceMap_ServiceForHost(t *testing.T) {
	sm := NewServiceMap()
	sm.Set(&Service{name: "1", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"example.com"}})})
	sm.Set(&Service{name: "2", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"app.example.com"}})})
	sm.Set(&Service{name: "3", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"api.example.com"}})})
	sm.Set(&Service{name: "4", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"*.example.com"}})})
	sm.Set(&Service{name: "5", options: normalizedServiceOptions(defaultServiceOptions)})

	assert.Equal(t, "1", sm.ServiceForHost("example.com").name)
	assert.Equal(t, "2", sm.ServiceForHost("app.example.com").name)
	assert.Equal(t, "3", sm.ServiceForHost("api.example.com").name)
	assert.Equal(t, "4", sm.ServiceForHost("anything.example.com").name)

	assert.Equal(t, "5", sm.ServiceForHost("extra.level.example.com").name)
	assert.Equal(t, "5", sm.ServiceForHost("other.com").name)

	sm = NewServiceMap()
	sm.Set(&Service{name: "1", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"example.com"}})})

	assert.Nil(t, sm.ServiceForHost("app.example.com"))
}

func TestServiceMap_ServiceForRequest(t *testing.T) {
	sm := NewServiceMap()
	sm.Set(&Service{name: "1", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"example.com"}})})
	sm.Set(&Service{name: "2", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"example.com"}, PathPrefixes: []string{"/api"}})})
	sm.Set(&Service{name: "3", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"example.com"}, PathPrefixes: []string{"/api/special"}})})
	sm.Set(&Service{name: "4", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"other.example.com"}, PathPrefixes: []string{"/api"}})})
	sm.Set(&Service{name: "5", options: normalizedServiceOptions(ServiceOptions{PathPrefixes: []string{"/api"}})})
	sm.Set(&Service{name: "6", options: normalizedServiceOptions(defaultServiceOptions)})

	checkService := func(expected string, url string) {
		servivce, _ := sm.ServiceForRequest(httptest.NewRequest(http.MethodGet, url, nil))
		assert.Equal(t, expected, servivce.name)
	}

	checkService("1", "http://example.com/")
	checkService("1", "http://example.com/random")
	checkService("1", "http://example.com/apiary")
	checkService("2", "http://example.com/api")
	checkService("3", "http://example.com/api/special")
	checkService("4", "http://other.example.com/api/test")
	checkService("5", "http://second.example.com/api/test")
	checkService("6", "http://second.example.com/non-api/test")

	checkService("2", "http://example.com//api/test")
	checkService("2", "http://example.com/./api/test")
	checkService("2", "http://example.com/other/../api/test")
	checkService("2", "http://example.com/other/%2e%2e/api/test")
	checkService("2", "http://example.com/api%2Ftest")
	checkService("3", "http://example.com/api//special")
	checkService("1", "http://example.com/api/../test")
	checkService("1", "http://example.com/api/%2E%2E")
	checkService("3", "http://example.com/api/special/../special/test")
	checkService("2", "http://example.com/api/special/..")
	checkService("4", "http://other.example.com//api/test")
	checkService("4", "http://other.example.com/x/../api/test")
	checkService("5", "http://second.example.com/x/../api/test")
	checkService("6", "http://second.example.com/api/../test")
}

func TestServiceMap_ServiceForRequest_Subdomains(t *testing.T) {
	const longTenant = "customer-with-a-long-account-name"
	const longDomain = ".customers.production.example-company.com"

	sm := NewServiceMap()
	sm.Set(&Service{name: "wildcard", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"*.example.com"}})})
	sm.Set(&Service{name: "wildcard-api", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"*.example.com"}, PathPrefixes: []string{"/api"}})})
	sm.Set(&Service{name: "wildcard-api-v1", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"*.example.com"}, PathPrefixes: []string{"/api/v1"}})})
	sm.Set(&Service{name: "long-wildcard", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"*" + longDomain}})})
	sm.Set(&Service{name: "long-wildcard-api", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"*" + longDomain}, PathPrefixes: []string{"/api"}})})
	sm.Set(&Service{name: "long-exact", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"exact" + longDomain}})})
	sm.Set(&Service{name: "exact", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"exact.example.com"}})})
	sm.Set(&Service{name: "exact-path-only", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"path-only.example.com"}, PathPrefixes: []string{"/app"}})})
	sm.Set(&Service{name: "default", options: normalizedServiceOptions(defaultServiceOptions)})

	tests := []struct {
		host    string
		path    string
		service string
		prefix  string
	}{
		{"short.example.com", "/", "wildcard", "/"},
		{"short.example.com:8080", "/api", "wildcard-api", "/api"},
		{longTenant + ".example.com", "/", "wildcard", "/"},
		{longTenant + ".example.com", "/other/", "wildcard", "/"},
		{longTenant + ".example.com", "/api", "wildcard-api", "/api"},
		{longTenant + ".example.com", "/api/", "wildcard-api", "/api"},
		{longTenant + ".example.com", "/api/v1", "wildcard-api-v1", "/api/v1"},
		{longTenant + ".example.com", "/api/v1/", "wildcard-api-v1", "/api/v1"},
		{longTenant + ".example.com", "/api/v1/projects/", "wildcard-api-v1", "/api/v1"},
		{longTenant + ".example.com", "/api/v10", "wildcard-api", "/api"},
		{longTenant + ".example.com", "/apiary", "wildcard", "/"},
		{longTenant + ".example.com", "//api/./v1/", "wildcard-api-v1", "/api/v1"},
		{longTenant + ".example.com:8443", "/api/v1", "wildcard-api-v1", "/api/v1"},
		{longTenant + longDomain, "/", "long-wildcard", "/"},
		{longTenant + longDomain, "/api/", "long-wildcard-api", "/api"},
		{longTenant + longDomain + ":8443", "/api/projects/", "long-wildcard-api", "/api"},

		// Exact hosts take precedence over wildcards, even when none of their
		// paths match.
		{"exact.example.com", "/", "exact", "/"},
		{"exact.example.com", "/api/v1", "exact", "/"},
		{"exact" + longDomain, "/api", "long-exact", "/"},
		{"path-only.example.com", "/app/", "exact-path-only", "/app"},
		{"path-only.example.com", "/", "", ""},
		{"path-only.example.com", "/api/v1", "", ""},

		// Wildcards match exactly one label.
		{"example.com", "/api", "default", "/"},
		{"extra.level.example.com", "/api", "default", "/"},
		{".example.com", "/api", "default", "/"},
		{"other.com", "/api", "default", "/"},
		{"", "/api", "default", "/"},
	}

	for _, tc := range tests {
		t.Run(tc.host+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Host = tc.host
			req.URL.Path = tc.path

			service, prefix := sm.ServiceForRequest(req)

			if tc.service == "" {
				assert.Nil(t, service)
			} else if assert.NotNil(t, service) {
				assert.Equal(t, tc.service, service.name)
			}
			assert.Equal(t, tc.prefix, prefix)
		})
	}
}

func TestServiceMap_ServiceForRequest_PathsWithoutLeadingSlash(t *testing.T) {
	sm := NewServiceMap()
	sm.Set(&Service{name: "root", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"root.example.com", "both.example.com"}})})
	sm.Set(&Service{name: "api", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"both.example.com"}, PathPrefixes: []string{"/api"}})})

	for _, host := range []string{"root.example.com", "both.example.com"} {
		req := httptest.NewRequest(http.MethodGet, "http://"+host, nil)

		req.URL.Path = ""
		service, prefix := sm.ServiceForRequest(req)
		if assert.NotNil(t, service, host) {
			assert.Equal(t, "root", service.name)
		}
		assert.Equal(t, rootPath, prefix)

		req.URL.Path = "*" // As in "OPTIONS *"
		service, prefix = sm.ServiceForRequest(req)
		assert.Nil(t, service, host)
		assert.Empty(t, prefix)
	}
}

func TestServiceMap_HostsAreMatchedAsConfigured(t *testing.T) {
	sm := NewServiceMap()
	sm.Set(&Service{name: "literal", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"*"}})})
	sm.Set(&Service{name: "wildcard", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"*.example.com"}})})

	assert.Equal(t, "wildcard", sm.ServiceForHost("*.example.com").name)
	assert.Equal(t, "literal", sm.ServiceForHost("*").name)
	assert.Nil(t, sm.ServiceForHost("example.com"))
	assert.Nil(t, sm.ServiceForHost(""))

	// A wildcard and its parent domain are separate hosts.
	assert.Nil(t, sm.CheckAvailability("other", normalizedServiceOptions(ServiceOptions{Hosts: []string{"example.com"}})))
	assert.Equal(t, "wildcard", sm.CheckAvailability("other", normalizedServiceOptions(ServiceOptions{Hosts: []string{"*.example.com"}})).name)
}

func TestServiceMap_TLSPolicyForHost(t *testing.T) {
	sm := NewServiceMap()
	assert.Equal(t, DefaultTLSPolicy, sm.TLSPolicyForHost("example.com"))

	sm.Set(&Service{name: "strict", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"*.example.com"}, TLSPolicy: TLSPolicyTLS13})})
	sm.Set(&Service{name: "path", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"*.example.com"}, PathPrefixes: []string{"/api"}})})
	sm.Set(&Service{name: "exact", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"exact.example.com"}, TLSPolicy: TLSPolicyTLS12})})
	sm.Set(&Service{name: "path-only", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"path-only.example.com"}, PathPrefixes: []string{"/app"}, TLSPolicy: TLSPolicyTLS13})})

	assert.Equal(t, TLSPolicyTLS13, sm.TLSPolicyForHost("customer-with-a-long-account-name.example.com"))
	assert.Equal(t, TLSPolicyTLS12, sm.TLSPolicyForHost("exact.example.com"))
	assert.Equal(t, DefaultTLSPolicy, sm.TLSPolicyForHost("path-only.example.com"), "policy comes from the root path service")
	assert.Equal(t, DefaultTLSPolicy, sm.TLSPolicyForHost("other.com"))

	sm.Set(&Service{name: "default", options: normalizedServiceOptions(ServiceOptions{TLSPolicy: TLSPolicyTLS13})})
	assert.Equal(t, TLSPolicyTLS13, sm.TLSPolicyForHost("other.com"))
	assert.Equal(t, DefaultTLSPolicy, sm.TLSPolicyForHost("path-only.example.com"))

	sm.Remove("strict")
	assert.Equal(t, DefaultTLSPolicy, sm.TLSPolicyForHost("customer-with-a-long-account-name.example.com"))
}

func TestCleanRequestPath(t *testing.T) {
	tests := map[string]string{
		"/":           "/",
		"/a/b":        "/a/b",
		"/a/b/":       "/a/b/",
		"//a":         "/a",
		"/a//b":       "/a/b",
		"/a/b//":      "/a/b/",
		"/./a":        "/a",
		"/a/./b":      "/a/b",
		"/a/../b":     "/b",
		"/a/b/../":    "/a/",
		"/a/..":       "/",
		"/../a":       "/a",
		"/../../a/..": "/",
		"/a/...":      "/a/...",
		"/a/.b":       "/a/.b",
		"*":           "*",
		"":            "",
	}

	for path, expected := range tests {
		assert.Equal(t, expected, CleanRequestPath(path), path)
	}
}

func TestCleanRequestPath_MatchesPathClean(t *testing.T) {
	reference := func(requestPath string) string {
		cleaned := path.Clean(requestPath)
		if strings.HasSuffix(requestPath, "/") && cleaned != "/" {
			cleaned += "/"
		}
		return cleaned
	}

	for _, requestPath := range generatedPaths(7) {
		if cleaned := CleanRequestPath(requestPath); cleaned != reference(requestPath) {
			t.Fatalf("CleanRequestPath(%q) = %q, expected %q", requestPath, cleaned, reference(requestPath))
		}
	}
}

func TestMatchPathPrefix(t *testing.T) {
	ensureTrailingSlash := func(s string) string { return strings.TrimSuffix(s, "/") + "/" }

	requestPaths := append([]string{"", "*", "a", "a/b"}, generatedPaths(5)...)
	prefixes := NormalizePathPrefixes([]string{"", "a", "b", "ab", "a/b", "a/b/a", "a.b"})

	for _, requestPath := range requestPaths {
		requestPath = CleanRequestPath(requestPath)
		for _, prefix := range prefixes {
			expected := strings.HasPrefix(ensureTrailingSlash(requestPath), ensureTrailingSlash(prefix))
			if matchPathPrefix(requestPath, prefix) != expected {
				t.Fatalf("matchPathPrefix(%q, %q) = %t, expected %t", requestPath, prefix, !expected, expected)
			}
		}
	}
}

func TestServiceMap_CheckAvailability(t *testing.T) {
	sm := NewServiceMap()
	sm.Set(&Service{name: "1", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"example.com"}})})
	sm.Set(&Service{name: "2", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"app.example.com"}})})
	sm.Set(&Service{name: "3", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"app.example.com"}, PathPrefixes: []string{"/api"}})})

	assert.Nil(t, sm.CheckAvailability("2", normalizedServiceOptions(ServiceOptions{Hosts: []string{"app.example.com"}})))

	assert.Nil(t, sm.CheckAvailability("4", normalizedServiceOptions(ServiceOptions{Hosts: []string{"api.example.com"}})))
	assert.Nil(t, sm.CheckAvailability("4", normalizedServiceOptions(ServiceOptions{Hosts: []string{""}})))
	assert.Nil(t, sm.CheckAvailability("4", normalizedServiceOptions(ServiceOptions{Hosts: []string{"app.example.com"}, PathPrefixes: []string{"/app"}})))
	assert.Nil(t, sm.CheckAvailability("3", normalizedServiceOptions(ServiceOptions{Hosts: []string{"app.example.com"}, PathPrefixes: []string{"/api"}})))

	assert.Equal(t, "2", sm.CheckAvailability("4", normalizedServiceOptions(ServiceOptions{Hosts: []string{"app.example.com"}})).name)
	assert.Equal(t, "3", sm.CheckAvailability("4", normalizedServiceOptions(ServiceOptions{Hosts: []string{"app.example.com"}, PathPrefixes: []string{"/api"}})).name)
}

func TestServiceMap_DefaultTLSHostname(t *testing.T) {
	sm := NewServiceMap()
	sm.Set(&Service{name: "1", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"example.com"}})})
	sm.Set(&Service{name: "2", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"app.example.com"}})})
	assert.Empty(t, sm.DefaultTLSHostname())

	sm.Set(&Service{name: "1", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"example.com"}, TLSEnabled: true})})
	assert.Equal(t, "example.com", sm.DefaultTLSHostname())
}

func TestServiceMap_DefaultTLSHostnameIgnoresOnDemandTLSServices(t *testing.T) {
	sm := NewServiceMap()
	sm.Set(&Service{name: "1", options: normalizedServiceOptions(ServiceOptions{TLSEnabled: true, TLSOnDemandURL: "/allow-host"})})
	assert.Empty(t, sm.DefaultTLSHostname())

	sm.Set(&Service{name: "2", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"example.com"}, TLSEnabled: true})})
	assert.Equal(t, "example.com", sm.DefaultTLSHostname())

	// Re-setting the on-demand service must not displace the default hostname.
	sm.Set(&Service{name: "1", options: normalizedServiceOptions(ServiceOptions{TLSEnabled: true, TLSOnDemandURL: "/allow-host"})})
	assert.Equal(t, "example.com", sm.DefaultTLSHostname())
}

func TestServiceMap_SyncingTLSSettingsFromRootPath(t *testing.T) {
	sm := NewServiceMap()
	sm.Set(&Service{name: "1", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"1.example.com"}, TLSEnabled: true, TLSRedirect: false})})
	sm.Set(&Service{name: "2", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"1.example.com"}, PathPrefixes: []string{"/api"}})})
	sm.Set(&Service{name: "3", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"2.example.com"}, TLSEnabled: false, TLSRedirect: true})})
	sm.Set(&Service{name: "4", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"2.example.com"}, PathPrefixes: []string{"/api"}})})

	assert.True(t, sm.Get("1").options.TLSEnabled)
	assert.False(t, sm.Get("1").options.TLSRedirect)
	assert.True(t, sm.Get("2").options.TLSEnabled)
	assert.False(t, sm.Get("2").options.TLSRedirect)

	assert.False(t, sm.Get("3").options.TLSEnabled)
	assert.True(t, sm.Get("3").options.TLSRedirect)
	assert.False(t, sm.Get("4").options.TLSEnabled)
	assert.True(t, sm.Get("4").options.TLSRedirect)

	sm.Remove("1")

	assert.False(t, sm.Get("2").options.TLSEnabled)
	assert.True(t, sm.Get("2").options.TLSRedirect)
}

func TestServiceMap_CheckHostAvailability_EmptyHostsFirst(t *testing.T) {
	sm := NewServiceMap()
	sm.Set(&Service{name: "1", options: normalizedServiceOptions(defaultServiceOptions)})

	assert.Nil(t, sm.CheckAvailability("2", normalizedServiceOptions(ServiceOptions{Hosts: []string{"app.example.com"}})))
}

func BenchmarkServiceMap_SingleServiceRouting(b *testing.B) {
	sm := NewServiceMap()
	sm.Set(&Service{name: "1", options: normalizedServiceOptions(defaultServiceOptions)})

	b.Run("exact match", func(b *testing.B) {
		req := httptest.NewRequest(http.MethodGet, "https://one.example.com/", nil)

		for b.Loop() {
			_, _ = sm.ServiceForRequest(req)
		}
	})
}

func BenchmarkServiceMap_WilcardRouting(b *testing.B) {
	sm := NewServiceMap()
	sm.Set(&Service{name: "1", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"one.example.com"}})})
	sm.Set(&Service{name: "2", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"*.two.example.com"}})})
	sm.Set(&Service{name: "3", options: normalizedServiceOptions(defaultServiceOptions)})

	b.Run("exact match", func(b *testing.B) {
		req := httptest.NewRequest(http.MethodGet, "https://one.example.com/", nil)

		for b.Loop() {
			_, _ = sm.ServiceForRequest(req)
		}
	})

	b.Run("wildcard match", func(b *testing.B) {
		req := httptest.NewRequest(http.MethodGet, "https://anything.two.example.com/", nil)

		for b.Loop() {
			_, _ = sm.ServiceForRequest(req)
		}
	})

	b.Run("default match", func(b *testing.B) {
		req := httptest.NewRequest(http.MethodGet, "https://missing.example.com/", nil)

		for b.Loop() {
			_, _ = sm.ServiceForRequest(req)
		}
	})
}

func BenchmarkServiceMap_HostAndPathBasedRouting(b *testing.B) {
	sm := NewServiceMap()
	sm.Set(&Service{name: "1", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"one.example.com"}, PathPrefixes: []string{"/api"}})})
	sm.Set(&Service{name: "2", options: normalizedServiceOptions(ServiceOptions{Hosts: []string{"one.example.com"}})})
	sm.Set(&Service{name: "3", options: normalizedServiceOptions(ServiceOptions{PathPrefixes: []string{"/app"}})})
	sm.Set(&Service{name: "4", options: normalizedServiceOptions(defaultServiceOptions)})

	b.Run("host and path match", func(b *testing.B) {
		req := httptest.NewRequest(http.MethodGet, "https://one.example.com/api", nil)

		for b.Loop() {
			_, _ = sm.ServiceForRequest(req)
		}
	})

	b.Run("host and default path", func(b *testing.B) {
		req := httptest.NewRequest(http.MethodGet, "https://one.example.com/", nil)

		for b.Loop() {
			_, _ = sm.ServiceForRequest(req)
		}
	})

	b.Run("path match", func(b *testing.B) {
		req := httptest.NewRequest(http.MethodGet, "https://example.com/app", nil)

		for b.Loop() {
			_, _ = sm.ServiceForRequest(req)
		}
	})

	b.Run("default", func(b *testing.B) {
		req := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)

		for b.Loop() {
			_, _ = sm.ServiceForRequest(req)
		}
	})
}

func BenchmarkServiceMap_Update(b *testing.B) {
	hosts := make([]string, 1000)
	for i := range hosts {
		hosts[i] = fmt.Sprintf("customer-%d.example.com", i)
	}

	sm := NewServiceMap()
	sm.Set(&Service{name: "1", options: normalizedServiceOptions(ServiceOptions{Hosts: hosts})})
	service := &Service{name: "2", options: normalizedServiceOptions(defaultServiceOptions)}

	for b.Loop() {
		sm.Set(service)
	}
}

// Helpers

func normalizedServiceOptions(so ServiceOptions) ServiceOptions {
	so.Normalize()
	return so
}

// generatedPaths returns every path of up to maxLength characters, starting
// with a slash, that can be made from a small set of interesting characters.
func generatedPaths(maxLength int) []string {
	paths := []string{"/"}
	for start := 0; len(paths[start]) < maxLength; start++ {
		for _, c := range []string{"/", ".", "a", "b"} {
			paths = append(paths, paths[start]+c)
		}
	}
	return paths
}
