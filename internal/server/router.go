package server

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	ErrorServiceNotFound             = errors.New("service not found")
	ErrorTargetFailedToBecomeHealthy = errors.New("target failed to become healthy within configured timeout")
	ErrorHostInUse                   = errors.New("host settings conflict with another service")
	ErrorNoServerName                = errors.New("no server name provided")
	ErrorUnknownServerName           = errors.New("unknown server name")

	contextKeyRoutingContext = contextKey("routing-context")
)

type routingContext struct {
	MatchedPrefix string
}

func RoutingContext(r *http.Request) *routingContext {
	rc, ok := r.Context().Value(contextKeyRoutingContext).(*routingContext)
	if !ok {
		return nil
	}
	return rc
}

func RoutedTargetPath(r *http.Request) string {
	path := r.URL.Path
	if rc := RoutingContext(r); rc != nil {
		path = strings.TrimPrefix(CleanRequestPath(path), rc.MatchedPrefix)
		if path == "" {
			path = rootPath
		}
	}
	return path
}

type Router struct {
	statePath   string
	services    *ServiceMap
	serviceLock sync.RWMutex
	stateLock   sync.Mutex
	events      *EventHub
}

type ServiceDescription struct {
	Hosts        nonNullList        `json:"hosts"`
	PathPrefixes nonNullList        `json:"path_prefixes"`
	TLS          bool               `json:"tls"`
	Targets      nonNullList        `json:"targets"`
	ReadTargets  nonNullList        `json:"read_targets"`
	State        string             `json:"state"`
	Rollout      RolloutDescription `json:"rollout"`
}

func (sd ServiceDescription) DisplayHosts() string {
	return strings.Join(sd.Hosts, ",")
}

func (sd ServiceDescription) DisplayPaths() string {
	return strings.Join(sd.PathPrefixes, ",")
}

func (sd ServiceDescription) DisplayTargets() string {
	return strings.Join(slices.Concat(sd.Targets, sd.ReadTargets), ",")
}

type RolloutDescription struct {
	Enabled     bool        `json:"enabled"`
	Percentage  int         `json:"percentage"`
	Allowlist   nonNullList `json:"allowlist"`
	Targets     nonNullList `json:"targets"`
	ReadTargets nonNullList `json:"read_targets"`
}

type ServiceDescriptionMap map[string]ServiceDescription

type nonNullList []string

func (l nonNullList) MarshalJSON() ([]byte, error) {
	if l == nil {
		return []byte("[]"), nil
	}
	return json.Marshal([]string(l))
}

func NewRouter(statePath string) *Router {
	return &Router{
		statePath: statePath,
		services:  NewServiceMap(),
		events:    NewEventHub(),
	}
}

func (r *Router) Events() *EventHub {
	return r.events
}

func (r *Router) Close() {
	r.events.Close()
	r.withReadLock(func() error {
		for _, service := range r.services.All() {
			service.idleController.Dispose()
		}
		return nil
	})
}

func (r *Router) RestoreLastSavedState() error {
	f, err := os.Open(r.statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			slog.Info("No previous state to restore", "path", r.statePath)
			return nil
		}
		slog.Error("Failed to restore saved state", "path", r.statePath, "error", err)
		return err
	}
	defer f.Close()

	var savedServices []json.RawMessage
	err = json.NewDecoder(f).Decode(&savedServices)
	if err != nil {
		slog.Error("Failed to decode saved state", "path", r.statePath, "error", err)
		return err
	}

	// Restore each service on its own, so one that can't be restored (for
	// example, because its TLS certificate can't be read) doesn't take every
	// other service on the host down with it.
	services := make([]*Service, 0, len(savedServices))
	failedRootHosts := map[string]bool{}
	for _, data := range savedServices {
		var service *Service
		if err := json.Unmarshal(data, &service); err != nil {
			saved := decodeSavedService(data)
			slog.Error("Failed to restore service from saved state", "path", r.statePath, "service", saved.name, "error", err)
			if saved.servesRootPath {
				for _, host := range saved.hosts {
					failedRootHosts[host] = true
				}
			}
			continue
		}
		services = append(services, service)
	}

	// A service on a path takes its TLS settings from the root service on
	// its host. Without that root it would fall back to plain HTTP, so skip
	// it too rather than serve it without its HTTPS requirement.
	services = slices.DeleteFunc(services, func(service *Service) bool {
		if service.servesRootPath() || !failedRootHosts[service.options.Hosts[0]] {
			return false
		}
		slog.Error("Skipped restoring service whose root service could not be restored", "path", r.statePath, "service", service.name, "host", service.options.Hosts[0])
		return true
	})

	r.withWriteLock(func() error {
		r.services = NewServiceMap()
		for _, service := range services {
			service.SetIdleHandler(r.idleChangeHandler(service))
			r.services.Set(service)
		}

		return nil
	})

	slog.Info("Restored saved state", "path", r.statePath)
	return nil
}

func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	service, prefix, tlsPolicy := r.serviceForRequest(req)
	setRequestID(req, service != nil && service.targetOptions.ForwardHeaders)

	if service == nil {
		SetErrorResponse(w, req, http.StatusNotFound, nil)
		return
	}

	if service.options.StripPrefix && prefix != rootPath {
		ctx := context.WithValue(req.Context(), contextKeyRoutingContext, &routingContext{MatchedPrefix: prefix})
		req = req.WithContext(ctx)
	}

	if req.TLS != nil && !tlsPolicy.Permits(req.TLS) {
		SetErrorResponse(w, req, http.StatusMisdirectedRequest, nil)
		return
	}

	service.ServeHTTP(w, req)
}

func (r *Router) DeployService(name string, targetURLs, readerURLs []string, options ServiceOptions, targetOptions TargetOptions, deploymentOptions DeploymentOptions) error {
	if err := options.Validate(); err != nil {
		r.publishDeployFailed(name, targetURLs, readerURLs, err)
		return err
	}

	options.Normalize()
	slog.Info("Deploying", "service", name, "targets", targetURLs, "hosts", options.Hosts, "paths", options.PathPrefixes, "tls", options.TLSEnabled)

	lb, err := r.createLoadBalancer(targetURLs, readerURLs, options, targetOptions, deploymentOptions)
	if err != nil {
		r.publishDeployFailed(name, targetURLs, readerURLs, err)
		return err
	}

	replaced, err := r.installLoadBalancer(name, TargetSlotActive, lb, options, func() (*Service, error) {
		return r.createOrUpdateService(name, options, targetOptions)
	})
	if err != nil {
		r.publishDeployFailed(name, targetURLs, readerURLs, err)
		return err
	}

	if replaced != nil {
		replaced.Dispose()
		replaced.DrainAll(deploymentOptions.DrainTimeout)
	}

	slog.Info("Deployed", "service", name, "targets", targetURLs, "hosts", options.Hosts, "paths", options.PathPrefixes, "tls", options.TLSEnabled)
	r.events.Publish(Event{
		Event:   EventDeploySucceeded,
		Service: name,
		Data: DeploySucceededData{
			Targets:      slices.Clone(targetURLs),
			ReadTargets:  slices.Clone(readerURLs),
			Hosts:        displayHosts(options.Hosts),
			PathPrefixes: slices.Clone(options.PathPrefixes),
		},
	})
	return nil
}

func (r *Router) SetRolloutTargets(name string, targetURLs, readerURLs []string, deploymentOptions DeploymentOptions) error {
	service := r.serviceForName(name)
	if service == nil {
		r.publishRolloutFailed(name, targetURLs, readerURLs, ErrorServiceNotFound)
		return ErrorServiceNotFound
	}

	slog.Info("Deploying for rollout", "service", name, "targets", targetURLs)

	lb, err := r.createLoadBalancer(targetURLs, readerURLs, service.options, service.targetOptions, deploymentOptions)
	if err != nil {
		r.publishRolloutFailed(name, targetURLs, readerURLs, err)
		return err
	}

	replaced, err := r.installLoadBalancer(name, TargetSlotRollout, lb, service.options, func() (*Service, error) {
		return service, nil
	})
	if err != nil {
		r.publishRolloutFailed(name, targetURLs, readerURLs, err)
		return err
	}

	if replaced != nil {
		replaced.Dispose()
		replaced.DrainAll(deploymentOptions.DrainTimeout)
	}

	slog.Info("Deployed for rollout", "service", name, "targets", targetURLs)
	r.events.Publish(Event{
		Event:   EventRolloutDeployed,
		Service: name,
		Data: RolloutDeployedData{
			Targets:     slices.Clone(targetURLs),
			ReadTargets: slices.Clone(readerURLs),
		},
	})
	return nil
}

func (r *Router) SetRolloutSplit(name string, percent int, allowList []string) error {
	defer r.saveStateSnapshot()

	service := r.serviceForName(name)
	if service == nil {
		return ErrorServiceNotFound
	}

	if err := service.SetRolloutSplit(percent, allowList); err != nil {
		return err
	}

	r.events.Publish(Event{
		Event:   EventRolloutUpdated,
		Service: name,
		Data: RolloutUpdatedData{
			RolloutTargetsData: service.rolloutTargetsData(),
			Percentage:         percent,
			Allowlist:          slices.Clone(allowList),
		},
	})
	return nil
}

func (r *Router) EnableRollout(name string) error {
	defer r.saveStateSnapshot()

	service := r.serviceForName(name)
	if service == nil {
		return ErrorServiceNotFound
	}

	if err := service.EnableRollout(); err != nil {
		return err
	}

	r.events.Publish(Event{Event: EventRolloutEnabled, Service: name, Data: service.rolloutTargetsData()})
	return nil
}

func (r *Router) DisableRollout(name string) error {
	defer r.saveStateSnapshot()

	service := r.serviceForName(name)
	if service == nil {
		return ErrorServiceNotFound
	}

	if err := service.DisableRollout(); err != nil {
		return err
	}

	r.events.Publish(Event{Event: EventRolloutDisabled, Service: name, Data: service.rolloutTargetsData()})
	return nil
}

func (r *Router) RemoveRolloutTargets(name string, drainTimeout time.Duration) error {
	service := r.serviceForName(name)
	if service == nil {
		return ErrorServiceNotFound
	}

	removed, err := service.RemoveRollout()
	if err != nil {
		return err
	}

	_ = r.saveStateSnapshot()

	targets, readers := targetNames(removed)
	removed.Dispose()
	removed.DrainAll(drainTimeout)

	r.events.Publish(Event{
		Event:   EventRolloutRemoved,
		Service: name,
		Data: RolloutTargetsData{
			Targets:     targets,
			ReadTargets: readers,
		},
	})
	return nil
}

func (r *Router) RemoveService(name string) error {
	defer r.saveStateSnapshot()

	var data ServiceTargetsData
	err := r.withWriteLock(func() error {
		service := r.services.Get(name)
		if service == nil {
			return ErrorServiceNotFound
		}

		data = service.targetsData()
		service.Dispose()
		r.services.Remove(service.name)

		return nil
	})
	if err != nil {
		return err
	}

	r.events.Publish(Event{Event: EventServiceRemoved, Service: name, Data: data})
	return nil
}

func (r *Router) PauseService(name string, drainTimeout time.Duration, pauseTimeout time.Duration) error {
	defer r.saveStateSnapshot()

	service := r.serviceForName(name)
	if service == nil {
		return ErrorServiceNotFound
	}

	if err := service.Pause(drainTimeout, pauseTimeout); err != nil {
		return err
	}

	r.events.Publish(Event{Event: EventServicePaused, Service: name, Data: service.targetsData()})
	return nil
}

func (r *Router) StopService(name string, drainTimeout time.Duration, message string) error {
	defer r.saveStateSnapshot()

	service := r.serviceForName(name)
	if service == nil {
		return ErrorServiceNotFound
	}

	if err := service.Stop(drainTimeout, message); err != nil {
		return err
	}

	r.events.Publish(Event{
		Event:   EventServiceStopped,
		Service: name,
		Data: ServiceStoppedData{
			ServiceTargetsData: service.targetsData(),
			Message:            message,
		},
	})
	return nil
}

func (r *Router) ResumeService(name string) error {
	defer r.saveStateSnapshot()

	service := r.serviceForName(name)
	if service == nil {
		return ErrorServiceNotFound
	}

	if err := service.Resume(); err != nil {
		return err
	}

	r.events.Publish(Event{Event: EventServiceResumed, Service: name, Data: service.targetsData()})
	return nil
}

func (r *Router) ListActiveServices() ServiceDescriptionMap {
	result := ServiceDescriptionMap{}

	r.withReadLock(func() error {
		for name, service := range r.services.All() {
			if service.active != nil {
				result[name] = service.Describe()
			}
		}
		return nil
	})

	return result
}

func (r *Router) TLSPolicyForClient(hello *tls.ClientHelloInfo) TLSPolicy {
	return r.tlsPolicyForHost(cmp.Or(hello.ServerName, r.defaultTLSHostname()))
}

func (r *Router) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if hello.ServerName == "" {
		hello.ServerName = r.defaultTLSHostname()

		if hello.ServerName == "" {
			slog.Debug("ACME: Unable to get certificate (no server name)")
			return nil, ErrorNoServerName
		} else {
			slog.Warn("No server name; using default TLS hostname", "host", hello.ServerName)
		}
	}

	service := r.serviceForHost(hello.ServerName)
	if service == nil {
		slog.Debug("ACME: Unable to get certificate (unknown server name)")
		return nil, ErrorUnknownServerName
	}

	if service.certManager == nil {
		slog.Debug("ACME: Unable to get certificate (service does not support TLS)")
		return nil, ErrorUnknownServerName
	}

	return service.certManager.GetCertificate(hello)
}

// Private

func (r *Router) createOrUpdateService(name string, options ServiceOptions, targetOptions TargetOptions) (*Service, error) {
	service := r.services.Get(name)
	if service == nil {
		return newService(name, options, targetOptions, r.idleChangeHandler)
	}

	err := service.UpdateOptions(options, targetOptions)
	return service, err
}

func (r *Router) idleChangeHandler(service *Service) func(bool) {
	return func(idle bool) {
		if !r.isCurrentService(service) {
			return
		}

		_ = r.saveStateSnapshot()

		r.serviceLock.RLock()
		defer r.serviceLock.RUnlock()

		if r.services.Get(service.name) != service {
			return
		}

		eventType := EventServiceActive
		if idle {
			eventType = EventServiceIdle
		}
		r.events.Publish(Event{
			Event:   eventType,
			Service: service.name,
			Data:    service.targetsData(),
		})
	}
}

func (r *Router) isCurrentService(service *Service) bool {
	r.serviceLock.RLock()
	defer r.serviceLock.RUnlock()

	return r.services.Get(service.name) == service
}

func (r *Router) publishDeployFailed(name string, targetURLs, readerURLs []string, err error) {
	r.events.Publish(Event{
		Event:   EventDeployFailed,
		Service: name,
		Data: DeployFailedData{
			Targets:     slices.Clone(targetURLs),
			ReadTargets: slices.Clone(readerURLs),
			Error:       err.Error(),
		},
	})
}

func (r *Router) publishRolloutFailed(name string, targetURLs, readerURLs []string, err error) {
	r.events.Publish(Event{
		Event:   EventRolloutFailed,
		Service: name,
		Data: RolloutFailedData{
			Targets:     slices.Clone(targetURLs),
			ReadTargets: slices.Clone(readerURLs),
			Error:       err.Error(),
		},
	})
}

func displayHosts(hosts []string) []string {
	result := make([]string, 0, len(hosts))
	for _, host := range hosts {
		if host == "" {
			host = "*"
		}
		result = append(result, host)
	}
	return result
}

func (r *Router) createLoadBalancer(targetURLs, readerURLs []string, options ServiceOptions, targetOptions TargetOptions, deploymentOptions DeploymentOptions) (*LoadBalancer, error) {
	tl, err := NewTargetList(targetURLs, readerURLs, targetOptions)
	if err != nil {
		return nil, err
	}

	lb := NewLoadBalancer(tl, options.WriterAffinityTimeout, options.ReadTargetsAcceptWebsockets)

	if !deploymentOptions.Force {
		err = lb.WaitUntilHealthy(deploymentOptions.DeployTimeout)
		if err != nil {
			lb.Dispose()
			return nil, err
		}
	}

	return lb, nil
}

func (r *Router) installLoadBalancer(name string, slot TargetSlot, lb *LoadBalancer, options ServiceOptions, getService func() (*Service, error)) (*LoadBalancer, error) {
	defer r.saveStateSnapshot()

	var replaced *LoadBalancer

	err := r.withWriteLock(func() error {
		conflict := r.services.CheckAvailability(name, options)
		if conflict != nil {
			slog.Error("Host settings conflict with another service", "service", conflict.name)
			return ErrorHostInUse
		}

		service, err := getService()
		if err != nil {
			return err
		}

		replaced = service.UpdateLoadBalancer(lb, slot)
		r.services.Set(service)
		return nil
	})

	return replaced, err
}

func (r *Router) saveStateSnapshot() error {
	r.stateLock.Lock()
	defer r.stateLock.Unlock()

	var data []byte
	err := r.withReadLock(func() error {
		services := []*Service{}
		for _, service := range r.services.All() {
			services = append(services, service)
		}

		var marshalErr error
		data, marshalErr = json.Marshal(services)
		return marshalErr
	})
	if err != nil {
		slog.Error("Unable to encode state", "error", err, "path", r.statePath)
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(r.statePath), ".kamal-proxy.state-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()

	_, err = tmp.Write(data)
	closeErr := tmp.Close()
	if err != nil {
		_ = os.Remove(tmpPath)
		slog.Error("Unable to save state", "error", err, "path", r.statePath)
		return err
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		slog.Error("Unable to close temporary state file", "error", closeErr, "path", r.statePath)
		return closeErr
	}

	if err := os.Rename(tmpPath, r.statePath); err != nil {
		_ = os.Remove(tmpPath)
		slog.Error("Unable to replace state file", "error", err, "path", r.statePath)
		return err
	}

	slog.Debug("Saved state", "path", r.statePath)
	return nil
}

func (r *Router) serviceForRequest(req *http.Request) (*Service, string, TLSPolicy) {
	r.serviceLock.RLock()
	defer r.serviceLock.RUnlock()

	service, prefix := r.services.ServiceForRequest(req)
	return service, prefix, r.services.TLSPolicyForHost(requestHost(req))
}

func (r *Router) serviceForHost(host string) *Service {
	r.serviceLock.RLock()
	defer r.serviceLock.RUnlock()

	return r.services.ServiceForHost(host)
}

func (r *Router) tlsPolicyForHost(host string) TLSPolicy {
	r.serviceLock.RLock()
	defer r.serviceLock.RUnlock()

	return r.services.TLSPolicyForHost(host)
}

func (r *Router) serviceForName(name string) *Service {
	r.serviceLock.RLock()
	defer r.serviceLock.RUnlock()

	return r.services.Get(name)
}

func (r *Router) defaultTLSHostname() string {
	r.serviceLock.RLock()
	defer r.serviceLock.RUnlock()

	return r.services.DefaultTLSHostname()
}

func (r *Router) withReadLock(fn func() error) error {
	r.serviceLock.RLock()
	defer r.serviceLock.RUnlock()

	return fn()
}

func (r *Router) withWriteLock(fn func() error) error {
	r.serviceLock.Lock()
	defer r.serviceLock.Unlock()

	return fn()
}

type savedService struct {
	name           string
	hosts          []string
	servesRootPath bool
}

// decodeSavedService reads just enough of a saved service to report it and
// to tell which hosts it served, without setting it up.
func decodeSavedService(data json.RawMessage) savedService {
	var saved struct {
		Name    string `json:"name"`
		Options struct {
			Hosts        []string `json:"hosts"`
			PathPrefixes []string `json:"path_prefixes"`
		} `json:"options"`
		LegacyHosts        []string `json:"hosts"`
		LegacyPathPrefixes []string `json:"path_prefixes"`
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		return savedService{}
	}

	hosts, pathPrefixes := saved.Options.Hosts, saved.Options.PathPrefixes
	if len(hosts) == 0 {
		hosts = saved.LegacyHosts
	}
	if len(pathPrefixes) == 0 {
		pathPrefixes = saved.LegacyPathPrefixes
	}
	return savedService{
		name:           saved.Name,
		hosts:          NormalizeHosts(hosts),
		servesRootPath: slices.Contains(NormalizePathPrefixes(pathPrefixes), rootPath),
	}
}
