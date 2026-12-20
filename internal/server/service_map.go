package server

import (
	"cmp"
	"iter"
	"net"
	"net/http"
	"path"
	"slices"
	"strings"
)

const (
	rootPath = "/"
)

type pathBinding struct {
	pathPrefix string
	service    *Service
}

type requestServiceMap map[string][]*pathBinding

// hostEntry holds everything needed to route a request for a host, so that it
// only has to be looked up once per request.
type hostEntry struct {
	rootService  *Service       // Serves the root path; nil if nothing does
	tlsPolicy    TLSPolicy      // Policy of the root service
	pathBindings []*pathBinding // All other paths, longest prefix first
}

type ServiceMap struct {
	services           map[string]*Service
	requestServiceMap  requestServiceMap
	exactHosts         map[string]*hostEntry
	wildcardHosts      map[string]*hostEntry // Keyed by parent domain, without the "*."
	defaultHost        *hostEntry            // Used when no other host matches; never nil
	defaultTLSHostname string
}

func NewServiceMap() *ServiceMap {
	return &ServiceMap{
		services:          map[string]*Service{},
		requestServiceMap: requestServiceMap{},
		exactHosts:        map[string]*hostEntry{},
		wildcardHosts:     map[string]*hostEntry{},
		defaultHost:       newHostEntry(nil),
	}
}

func (m *ServiceMap) Get(name string) *Service {
	return m.services[name]
}

func (m *ServiceMap) Set(service *Service) {
	m.services[service.name] = service
	m.updateRequestServiceMap()
	m.updateDefaultTLSHostname()
}

func (m *ServiceMap) Remove(name string) {
	delete(m.services, name)
	m.updateRequestServiceMap()
	m.updateDefaultTLSHostname()
}

func (m *ServiceMap) All() iter.Seq2[string, *Service] {
	return func(yield func(string, *Service) bool) {
		for name, service := range m.services {
			if !yield(name, service) {
				return
			}
		}
	}
}

func (m *ServiceMap) DefaultTLSHostname() string {
	return m.defaultTLSHostname
}

func (m *ServiceMap) CheckAvailability(name string, options ServiceOptions) *Service {
	for _, host := range options.Hosts {
		for _, pathPrefix := range options.PathPrefixes {
			bindings := m.requestServiceMap[host]
			for _, binding := range bindings {
				if pathPrefix == binding.pathPrefix && binding.service.name != name {
					return binding.service
				}
			}
		}
	}

	return nil
}

func (m *ServiceMap) ServiceForHost(host string) *Service {
	return m.entryForHost(host).rootService
}

func (m *ServiceMap) TLSPolicyForHost(host string) TLSPolicy {
	return m.entryForHost(host).tlsPolicy
}

func (m *ServiceMap) ServiceForRequest(req *http.Request) (*Service, string) {
	service, prefix, _ := m.RouteForRequest(req)
	return service, prefix
}

// RouteForRequest returns the service that should handle the request, the path
// prefix that it matched, and the TLS policy for the request's host.
func (m *ServiceMap) RouteForRequest(req *http.Request) (*Service, string, TLSPolicy) {
	entry := m.entryForHost(requestHost(req))
	service, prefix := entry.serviceForPath(req.URL.Path)
	return service, prefix, entry.tlsPolicy
}

func requestHost(req *http.Request) string {
	host := req.Host

	if strings.Index(host, ":") > 0 {
		splitHost, _, err := net.SplitHostPort(host)
		if err == nil {
			host = splitHost
		}
	}

	return host
}

func CleanRequestPath(requestPath string) string {
	if !strings.HasPrefix(requestPath, "/") || isCleanPath(requestPath) {
		return requestPath
	}

	cleaned := path.Clean(requestPath)
	if strings.HasSuffix(requestPath, "/") && cleaned != rootPath {
		cleaned += "/"
	}
	return cleaned
}

// Private

func newHostEntry(bindings []*pathBinding) *hostEntry {
	entry := &hostEntry{pathBindings: bindings, tlsPolicy: DefaultTLSPolicy}

	root := slices.IndexFunc(bindings, func(b *pathBinding) bool { return b.pathPrefix == rootPath })
	if root >= 0 {
		// The root path is the shortest prefix, so nothing else comes after it.
		entry.pathBindings = bindings[:root]
		entry.rootService = bindings[root].service
		entry.tlsPolicy = cmp.Or(entry.rootService.options.TLSPolicy, DefaultTLSPolicy)
	}

	return entry
}

func (e *hostEntry) serviceForPath(requestPath string) (*Service, string) {
	// Cleaning a path can't change whether it matches the root, so it's only
	// necessary when there are other prefixes to match.
	if len(e.pathBindings) > 0 {
		requestPath = CleanRequestPath(requestPath)

		for _, binding := range e.pathBindings {
			if matchPathPrefix(requestPath, binding.pathPrefix) {
				return binding.service, binding.pathPrefix
			}
		}
	}

	if e.rootService != nil && matchPathPrefix(requestPath, rootPath) {
		return e.rootService, rootPath
	}

	return nil, ""
}

func (m *ServiceMap) entryForHost(host string) *hostEntry {
	if entry, ok := m.exactHosts[host]; ok {
		return entry
	}

	if sep := strings.IndexByte(host, '.'); sep > 0 {
		if entry, ok := m.wildcardHosts[host[sep+1:]]; ok {
			return entry
		}
	}

	return m.defaultHost
}

func (m *ServiceMap) updateRequestServiceMap() {
	requestServiceMap := requestServiceMap{}

	for _, service := range m.services {
		for _, host := range service.options.Hosts {
			for _, pathPrefix := range service.options.PathPrefixes {
				bindings := requestServiceMap[host]
				if bindings == nil {
					bindings = []*pathBinding{}
				}
				bindings = append(bindings, &pathBinding{pathPrefix: pathPrefix, service: service})
				requestServiceMap[host] = bindings
			}
		}
	}

	for _, bindings := range requestServiceMap {
		slices.SortFunc(bindings, func(a, b *pathBinding) int { return len(b.pathPrefix) - len(a.pathPrefix) })
	}

	m.requestServiceMap = requestServiceMap
	m.updateHostEntries()
	m.syncTLSOptionsFromRootDomain()
}

func (m *ServiceMap) updateHostEntries() {
	m.exactHosts = make(map[string]*hostEntry, len(m.requestServiceMap))
	m.wildcardHosts = map[string]*hostEntry{}
	m.defaultHost = newHostEntry(m.requestServiceMap[""])

	for host, bindings := range m.requestServiceMap {
		if parent, ok := strings.CutPrefix(host, "*."); ok {
			m.wildcardHosts[parent] = newHostEntry(bindings)
		} else if host != "" {
			m.exactHosts[host] = newHostEntry(bindings)
		}
	}
}

func (m *ServiceMap) updateDefaultTLSHostname() {
	for _, service := range m.services {
		if service.options.TLSEnabled && len(service.options.Hosts) > 0 && service.options.Hosts[0] != "" {
			m.defaultTLSHostname = service.options.Hosts[0]
			return
		}
	}
}

func (m *ServiceMap) syncTLSOptionsFromRootDomain() {
	for _, service := range m.services {
		if !service.servesRootPath() {
			host := ""
			if len(service.options.Hosts) > 0 {
				host = service.options.Hosts[0]
			}

			rootService := m.ServiceForHost(host)
			if rootService != nil {
				service.options.TLSEnabled = rootService.options.TLSEnabled
				service.options.TLSRedirect = rootService.options.TLSRedirect
			} else {
				service.options.TLSEnabled = defaultServiceOptions.TLSEnabled
				service.options.TLSRedirect = defaultServiceOptions.TLSRedirect
			}
		}
	}
}

func NormalizeHosts(hosts []string) []string {
	if len(hosts) == 0 {
		return []string{""}
	}
	return hosts
}

func NormalizePathPrefixes(pathPrefixes []string) []string {
	if len(pathPrefixes) == 0 {
		return []string{rootPath}
	}

	result := []string{}
	for _, pathPrefix := range pathPrefixes {
		result = append(result, "/"+strings.Trim(pathPrefix, "/"))
	}
	return result
}

// isCleanPath reports whether a path that starts with a slash is already clean.
// It may return false for a clean path that has a segment starting with a dot.
func isCleanPath(path string) bool {
	for i := 1; i < len(path); i++ {
		if path[i-1] == '/' && (path[i] == '/' || path[i] == '.') {
			return false
		}
	}
	return true
}

// matchPathPrefix reports whether path is equal to, or nested below, a
// normalized path prefix.
func matchPathPrefix(path, prefix string) bool {
	prefix = strings.TrimSuffix(prefix, "/")
	return strings.HasPrefix(path, prefix) && (len(path) == len(prefix) || path[len(prefix)] == '/')
}
