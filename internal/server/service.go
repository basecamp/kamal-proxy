package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"

	"github.com/basecamp/kamal-proxy/internal/metrics"
)

const (
	B  int64 = 1
	KB       = B << 10
	MB       = KB << 10
	GB       = MB << 10
)

const (
	DefaultDeployTimeout         = time.Second * 30
	DefaultDrainTimeout          = time.Second * 30
	DefaultPauseTimeout          = time.Second * 30
	DefaultWriterAffinityTimeout = time.Second

	DefaultHealthCheckPath     = "/up"
	DefaultHealthCheckPort     = 0
	DefaultHealthCheckInterval = time.Second
	DefaultHealthCheckTimeout  = time.Second * 5

	MaxIdleConnsPerHost = 100
	ProxyBufferSize     = 32 * KB

	DefaultReadHeaderTimeout  = time.Second * 10
	DefaultIdleTimeout        = time.Second * 60
	DefaultRequestBodyTimeout = time.Second * 60

	DefaultTargetTimeout       = time.Second * 30
	DefaultMaxMemoryBufferSize = 1 * MB
	DefaultMaxRequestBodySize  = 0
	DefaultMaxResponseBodySize = 0

	DefaultStopMessage = ""
)

var (
	ErrorRolloutTargetNotSet                 = errors.New("rollout target not set")
	ErrorUnableToLoadErrorPages              = errors.New("unable to load error pages")
	ErrorAutomaticTLSDoesNotSupportWildcards = errors.New("automatic TLS does not support wildcards")
	ErrServiceOptionsInvalid                 = errors.New("service options invalid")

	contextKeyInternalRequest = contextKey("internal-request")
)

// markInternalRequest marks the context as belonging to an internal request:
// one synthesized inside the proxy itself, such as a TLS on-demand check
// probe, rather than arriving over a client connection.
func markInternalRequest(ctx context.Context) context.Context {
	return context.WithValue(ctx, contextKeyInternalRequest, true)
}

func isInternalRequest(r *http.Request) bool {
	internal, _ := r.Context().Value(contextKeyInternalRequest).(bool)
	return internal
}

type TargetSlot int

const (
	TargetSlotActive TargetSlot = iota
	TargetSlotRollout
)

type HealthCheckConfig struct {
	Path     string        `json:"path"`
	Port     int           `json:"port"`
	Interval time.Duration `json:"interval"`
	Timeout  time.Duration `json:"timeout"`
	Host     string        `json:"host"`
}

type DeploymentOptions struct {
	DeployTimeout time.Duration
	DrainTimeout  time.Duration
	Force         bool
}

type ServiceOptions struct {
	Hosts                       []string      `json:"hosts"`
	PathPrefixes                []string      `json:"path_prefixes"`
	TLSEnabled                  bool          `json:"tls_enabled"`
	TLSCertificatePath          string        `json:"tls_certificate_path"`
	TLSPrivateKeyPath           string        `json:"tls_private_key_path"`
	TLSOnDemandURL              string        `json:"tls_on_demand_url"`
	TLSRedirect                 bool          `json:"tls_redirect"`
	TLSPolicy                   TLSPolicy     `json:"tls_policy"`
	CanonicalHost               string        `json:"canonical_host"`
	ACMEDirectory               string        `json:"acme_directory"`
	ACMECachePath               string        `json:"acme_cache_path"`
	ErrorPagePath               string        `json:"error_page_path"`
	StripPrefix                 bool          `json:"strip_prefix"`
	WriterAffinityTimeout       time.Duration `json:"writer_affinity_timeout"`
	ReadTargetsAcceptWebsockets bool          `json:"read_targets_accept_websockets"`
	ExcludeMetricsPaths         []string      `json:"exclude_metrics_paths"`
	ClientIPHeader              string        `json:"client_ip_header"`
	TrafficIdleTimeout          time.Duration `json:"traffic_idle_timeout"`
}

func (so *ServiceOptions) ShouldExcludeMetrics(r *http.Request) bool {
	return slices.Contains(so.ExcludeMetricsPaths, RoutedTargetPath(r))
}

// UsesForwardedForAsClientIP reports whether X-Forwarded-For is itself the
// client IP header, in which case its incoming value is trusted.
func (so *ServiceOptions) UsesForwardedForAsClientIP() bool {
	return http.CanonicalHeaderKey(so.ClientIPHeader) == "X-Forwarded-For"
}

func (so *ServiceOptions) Normalize() {
	so.Hosts = NormalizeHosts(so.Hosts)
	so.PathPrefixes = NormalizePathPrefixes(so.PathPrefixes)
	so.TLSPolicy = cmp.Or(so.TLSPolicy, DefaultTLSPolicy)
}

func (so ServiceOptions) Validate() error {
	so.Normalize()

	if _, err := ParseTLSPolicy(string(so.TLSPolicy)); err != nil {
		return fmt.Errorf("%w: %w", ErrServiceOptionsInvalid, err)
	}

	if so.TLSOnDemandURL != "" && !so.TLSEnabled {
		return fmt.Errorf("%w: TLS must be enabled to use a TLS on-demand URL", ErrServiceOptionsInvalid)
	}

	if so.TLSEnabled {
		if so.TLSOnDemandURL != "" {
			if so.HasConfiguredHosts() {
				return fmt.Errorf("%w: cannot set hosts when using a TLS on-demand URL", ErrServiceOptionsInvalid)
			}

			if so.TLSCertificatePath != "" || so.TLSPrivateKeyPath != "" {
				return fmt.Errorf("%w: cannot use a custom TLS certificate with a TLS on-demand URL", ErrServiceOptionsInvalid)
			}

			if so.CanonicalHost != "" {
				return fmt.Errorf("%w: cannot set a canonical host when using a TLS on-demand URL", ErrServiceOptionsInvalid)
			}

			if err := validateTLSOnDemandURL(so.TLSOnDemandURL); err != nil {
				return fmt.Errorf("%w: %w", ErrServiceOptionsInvalid, err)
			}
		} else if !so.HasConfiguredHosts() {
			return fmt.Errorf("%w: host must be set when using TLS", ErrServiceOptionsInvalid)
		}

		if !slices.Contains(so.PathPrefixes, rootPath) {
			return fmt.Errorf("%w: TLS settings must be specified on the root path service", ErrServiceOptionsInvalid)
		}
	}

	if so.CanonicalHost != "" && len(so.Hosts) > 0 && so.Hosts[0] != "" {
		if !slices.Contains(so.Hosts, so.CanonicalHost) {
			return fmt.Errorf("%w: canonical-host '%s' must be present in the hosts list: %v", ErrServiceOptionsInvalid, so.CanonicalHost, so.Hosts)
		}
	}

	if so.TrafficIdleTimeout < 0 {
		return fmt.Errorf("%w: traffic idle timeout cannot be negative", ErrServiceOptionsInvalid)
	}

	return nil
}

func (so *ServiceOptions) WithHosts(hosts []string) ServiceOptions {
	options := *so
	options.Hosts = hosts
	return options
}

func (so ServiceOptions) HasConfiguredHosts() bool {
	return len(so.Hosts) > 0 && !slices.Contains(so.Hosts, "")
}

func (so *ServiceOptions) WithPathPrefixes(pathPrefixes []string) ServiceOptions {
	options := *so
	options.PathPrefixes = pathPrefixes
	return options
}

func (so ServiceOptions) ScopedCachePath() string {
	// We need to scope our certificate cache according to whatever ACME settings
	// we want to use, such as the directory.  This is so we can reuse
	// certificates between deployments when the settings are the same, but
	// provision new certificates when they change.

	hasher := sha256.New()
	hasher.Write([]byte(so.ACMEDirectory))
	hash := hex.EncodeToString(hasher.Sum(nil))

	return path.Join(so.ACMECachePath, hash)
}

type Service struct {
	name          string
	options       ServiceOptions
	targetOptions TargetOptions

	active        *LoadBalancer
	rollout       *LoadBalancer
	serviceLock   sync.RWMutex
	lifecycleLock sync.RWMutex

	pauseController   *PauseController
	rolloutController *RolloutController
	idleController    *IdleController

	certManager CertManager
	middleware  http.Handler
}

func NewService(name string, options ServiceOptions, targetOptions TargetOptions) (*Service, error) {
	return newService(name, options, targetOptions, nil)
}

func newService(name string, options ServiceOptions, targetOptions TargetOptions, idleHandler func(*Service) func(bool)) (*Service, error) {
	service := &Service{
		name:            name,
		pauseController: NewPauseController(),
	}

	var onIdleChange func(bool)
	if idleHandler != nil {
		onIdleChange = idleHandler(service)
	}
	service.idleController = NewIdleController(0, onIdleChange)

	if err := service.initialize(options, targetOptions); err != nil {
		return nil, err
	}
	service.idleController.UpdateTimeout(options.TrafficIdleTimeout, false)
	return service, nil
}

func (s *Service) UpdateOptions(options ServiceOptions, targetOptions TargetOptions) error {
	if err := s.initialize(options, targetOptions); err != nil {
		return err
	}
	s.lifecycleLock.Lock()
	preserveIdle := s.pauseController.GetState() == PauseStatePaused
	s.idleController.UpdateTimeout(options.TrafficIdleTimeout, preserveIdle)
	s.lifecycleLock.Unlock()
	return nil
}

func (s *Service) SetIdleHandler(onIdleChange func(bool)) {
	s.lifecycleLock.Lock()
	defer s.lifecycleLock.Unlock()

	state := s.pauseController.GetState()
	s.idleController.Configure(s.options.TrafficIdleTimeout, state == PauseStateStopped, state == PauseStatePaused, onIdleChange)
}

func (s *Service) Dispose() {
	s.idleController.Dispose()

	active, rollout := s.loadBalancers()
	if active != nil {
		active.Dispose()
	}
	if rollout != nil {
		rollout.Dispose()
	}
}

func (s *Service) UpdateLoadBalancer(lb *LoadBalancer, slot TargetSlot) *LoadBalancer {
	s.serviceLock.Lock()
	defer s.serviceLock.Unlock()

	var replaced *LoadBalancer

	if slot == TargetSlotRollout {
		replaced = s.rollout
		s.rollout = lb
	} else {
		replaced = s.active
		s.active = lb
	}

	return replaced
}

func (s *Service) SetRolloutSplit(percentage int, allowlist []string) error {
	s.serviceLock.Lock()
	defer s.serviceLock.Unlock()

	if s.rollout == nil {
		return ErrorRolloutTargetNotSet
	}

	s.rolloutController = s.currentRolloutController().WithSplit(percentage, allowlist)
	slog.Info("Set rollout split", "service", s.name, "percentage", percentage, "allowlist", allowlist)
	return nil
}

func (s *Service) EnableRollout() error {
	return s.setRolloutEnabled(true)
}

func (s *Service) DisableRollout() error {
	return s.setRolloutEnabled(false)
}

func (s *Service) setRolloutEnabled(enabled bool) error {
	s.serviceLock.Lock()
	defer s.serviceLock.Unlock()

	if s.rollout == nil {
		return ErrorRolloutTargetNotSet
	}

	s.rolloutController = s.currentRolloutController().WithEnabled(enabled)
	slog.Info("Set rollout state", "service", s.name, "enabled", enabled)
	return nil
}

func (s *Service) currentRolloutController() *RolloutController {
	if s.rolloutController == nil {
		return NewRolloutController(0, []string{})
	}
	return s.rolloutController
}

func (s *Service) RemoveRollout() (*LoadBalancer, error) {
	s.serviceLock.Lock()
	defer s.serviceLock.Unlock()

	if s.rollout == nil {
		return nil, ErrorRolloutTargetNotSet
	}

	removed := s.rollout
	s.rollout = nil
	s.rolloutController = nil
	slog.Info("Removed rollout targets", "service", s.name)
	return removed, nil
}

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.options.ShouldExcludeMetrics(r) {
		LoggingRequestContext(r).ExcludeMetrics = true
	} else {
		metrics.Tracker.AddInflightRequest(s.name)
		defer metrics.Tracker.SubtractInflightRequest(s.name)
	}

	s.middleware.ServeHTTP(w, r)
}

type marshalledService struct {
	Name              string             `json:"name"`
	Options           ServiceOptions     `json:"options"`
	TargetOptions     TargetOptions      `json:"target_options"`
	ActiveTargets     []string           `json:"active_targets"`
	ActiveReaders     []string           `json:"active_readers"`
	RolloutTargets    []string           `json:"rollout_targets"`
	RolloutReaders    []string           `json:"rollout_readers"`
	PauseController   *PauseController   `json:"pause_controller"`
	RolloutController *RolloutController `json:"rollout_controller"`
	IdleController    *IdleController    `json:"idle_controller,omitempty"`

	LegacyActiveTarget  string   `json:"active_target,omitempty"`
	LegacyRolloutTarget string   `json:"rollout_target,omitempty"`
	LegacyHosts         []string `json:"hosts,omitempty"`
	LegacyPathPrefixes  []string `json:"path_prefixes,omitempty"`
}

func (s *Service) Describe() ServiceDescription {
	s.serviceLock.RLock()
	active, rollout, controller := s.active, s.rollout, s.currentRolloutController()
	s.serviceLock.RUnlock()

	hosts := make([]string, 0, len(s.options.Hosts))
	for _, host := range s.options.Hosts {
		if host == "" {
			host = "*"
		}
		hosts = append(hosts, host)
	}

	targets, readers := targetNames(active)
	rolloutTargets, rolloutReaders := targetNames(rollout)

	return ServiceDescription{
		Hosts:        hosts,
		PathPrefixes: s.options.PathPrefixes,
		Targets:      targets,
		ReadTargets:  readers,
		TLS:          s.options.TLSEnabled,
		State:        s.pauseController.GetState().String(),
		Rollout: RolloutDescription{
			Enabled:     controller.Enabled,
			Percentage:  controller.Percentage,
			Allowlist:   controller.Allowlist,
			Targets:     rolloutTargets,
			ReadTargets: rolloutReaders,
		},
	}
}

func targetNames(lb *LoadBalancer) (targets, readers []string) {
	if lb == nil {
		return nil, nil
	}
	return lb.WriteTargets().Names(), lb.ReadTargets().Names()
}

func (s *Service) MarshalJSON() ([]byte, error) {
	s.serviceLock.RLock()
	active, rollout, rolloutController := s.active, s.rollout, s.rolloutController
	s.serviceLock.RUnlock()

	activeTargets, activeReaders := targetNames(active)
	rolloutTargets, rolloutReaders := targetNames(rollout)

	return json.Marshal(marshalledService{
		Name:              s.name,
		ActiveTargets:     activeTargets,
		ActiveReaders:     activeReaders,
		RolloutTargets:    rolloutTargets,
		RolloutReaders:    rolloutReaders,
		Options:           s.options,
		TargetOptions:     s.targetOptions,
		PauseController:   s.pauseController,
		RolloutController: rolloutController,
		IdleController:    s.idleController,
	})
}

func (s *Service) UnmarshalJSON(data []byte) error {
	var ms marshalledService
	err := json.Unmarshal(data, &ms)
	if err != nil {
		return err
	}

	// Support previous version of service state
	if len(ms.ActiveTargets) == 0 && ms.LegacyActiveTarget != "" {
		ms.ActiveTargets = []string{ms.LegacyActiveTarget}
	}
	if len(ms.RolloutTargets) == 0 && ms.LegacyRolloutTarget != "" {
		ms.RolloutTargets = []string{ms.LegacyRolloutTarget}
	}
	if len(ms.Options.Hosts) == 0 && len(ms.LegacyHosts) > 0 {
		ms.Options.Hosts = ms.LegacyHosts
	}
	if len(ms.Options.PathPrefixes) == 0 && len(ms.LegacyPathPrefixes) > 0 {
		ms.Options.PathPrefixes = ms.LegacyPathPrefixes
	}
	ms.Options.Normalize()

	s.name = ms.Name
	s.pauseController = ms.PauseController
	s.rolloutController = ms.RolloutController
	if ms.IdleController != nil {
		s.idleController = ms.IdleController
	} else {
		s.idleController = NewIdleController(0, nil)
	}

	activeTargets, err := NewTargetList(ms.ActiveTargets, ms.ActiveReaders, ms.TargetOptions)
	if err != nil {
		return err
	}
	s.active = NewLoadBalancer(activeTargets, ms.Options.WriterAffinityTimeout, ms.Options.ReadTargetsAcceptWebsockets)
	s.active.MarkAllHealthy()

	rolloutTargets, err := NewTargetList(ms.RolloutTargets, ms.RolloutReaders, ms.TargetOptions)
	if err != nil {
		return err
	}
	if len(rolloutTargets) > 0 {
		s.rollout = NewLoadBalancer(rolloutTargets, ms.Options.WriterAffinityTimeout, ms.Options.ReadTargetsAcceptWebsockets)
		s.rollout.MarkAllHealthy()
	}

	return s.initialize(ms.Options, ms.TargetOptions)
}

func (s *Service) Stop(drainTimeout time.Duration, message string) error {
	s.lifecycleLock.Lock()
	err := s.pauseController.Stop(message)
	if err == nil {
		s.idleController.Suspend()
	}
	s.lifecycleLock.Unlock()
	if err != nil {
		return err
	}

	slog.Info("Service stopped", "service", s.name)

	s.Drain(drainTimeout)
	slog.Info("Service drained", "service", s.name)
	return nil
}

func (s *Service) Pause(drainTimeout time.Duration, pauseTimeout time.Duration) error {
	s.lifecycleLock.Lock()
	err := s.pauseController.Pause(pauseTimeout)
	if err == nil {
		s.idleController.Unsuspend()
	}
	s.lifecycleLock.Unlock()
	if err != nil {
		return err
	}

	slog.Info("Service paused", "service", s.name)

	s.Drain(drainTimeout)
	slog.Info("Service drained", "service", s.name)
	return nil
}

func (s *Service) Resume() error {
	s.lifecycleLock.Lock()
	err := s.pauseController.Resume()
	if err == nil {
		s.idleController.Resume()
	}
	s.lifecycleLock.Unlock()
	if err != nil {
		return err
	}

	slog.Info("Service resumed", "service", s.name)
	return nil
}

// Private

func (s *Service) initialize(options ServiceOptions, targetOptions TargetOptions) error {
	certManager, err := s.createCertManager(options)
	if err != nil {
		return err
	}

	middleware, err := s.createMiddleware(options, certManager)
	if err != nil {
		return err
	}

	s.options = options
	s.targetOptions = targetOptions
	s.certManager = certManager
	s.middleware = middleware

	return nil
}

func (s *Service) Drain(timeout time.Duration) {
	active, rollout := s.loadBalancers()

	PerformConcurrently(
		func() {
			active.DrainAll(timeout)
		},
		func() {
			if rollout != nil {
				rollout.DrainAll(timeout)
			}
		},
	)
}

func (s *Service) targetsData() ServiceTargetsData {
	active, rollout := s.loadBalancers()
	targets, readers := targetNames(active)
	rolloutTargets, rolloutReaders := targetNames(rollout)
	return ServiceTargetsData{
		Targets:            targets,
		ReadTargets:        readers,
		RolloutTargets:     rolloutTargets,
		RolloutReadTargets: rolloutReaders,
	}
}

func (s *Service) rolloutTargetsData() RolloutTargetsData {
	_, rollout := s.loadBalancers()
	targets, readers := targetNames(rollout)
	return RolloutTargetsData{
		Targets:     targets,
		ReadTargets: readers,
	}
}

func (s *Service) loadBalancers() (active, rollout *LoadBalancer) {
	s.serviceLock.RLock()
	defer s.serviceLock.RUnlock()

	return s.active, s.rollout
}

func (s *Service) loadBalancerForRequest(req *http.Request) *LoadBalancer {
	lb := s.active
	if s.rollout != nil && s.rolloutController != nil && s.rolloutController.RequestUsesRolloutGroup(req) {
		slog.Debug("Using rollout for request", "service", s.name, "path", req.URL.Path)
		LoggingRequestContext(req).Rollout = true
		lb = s.rollout
	}

	return lb
}

func (s *Service) servesRootPath() bool {
	return slices.Contains(s.options.PathPrefixes, rootPath)
}

func (s *Service) createCertManager(options ServiceOptions) (CertManager, error) {
	if !options.TLSEnabled {
		return nil, nil
	}

	if options.TLSCertificatePath != "" && options.TLSPrivateKeyPath != "" {
		return NewStaticCertManager(options.TLSCertificatePath, options.TLSPrivateKeyPath)
	}

	// Ensure we're not trying to use Let's Encrypt to fetch a wildcard domain,
	// as that is not supported with the challenge types that we use.
	for _, host := range options.Hosts {
		if strings.Contains(host, "*") {
			return nil, ErrorAutomaticTLSDoesNotSupportWildcards
		}
	}

	certCache := autocert.DirCache(options.ScopedCachePath())

	hostPolicy, err := s.createHostPolicy(options, certCache)
	if err != nil {
		return nil, err
	}

	return &autocert.Manager{
		Prompt:     autocert.AcceptTOS,
		Cache:      certCache,
		HostPolicy: hostPolicy,
		Client:     &acme.Client{DirectoryURL: options.ACMEDirectory},
	}, nil
}

func (s *Service) createHostPolicy(options ServiceOptions, certCache autocert.Cache) (autocert.HostPolicy, error) {
	if options.TLSOnDemandURL != "" {
		checker, err := newTLSOnDemandChecker(s, options.TLSOnDemandURL, certCache)
		if err != nil {
			return nil, err
		}
		return checker.hostPolicy(), nil
	}

	return autocert.HostWhitelist(options.Hosts...), nil
}

func (s *Service) createMiddleware(options ServiceOptions, certManager CertManager) (http.Handler, error) {
	var err error
	var handler http.Handler = http.HandlerFunc(s.serviceRequestWithTarget)

	if options.ErrorPagePath != "" {
		slog.Debug("Using custom error pages", "service", s.name, "path", options.ErrorPagePath)
		errorPageFS := os.DirFS(options.ErrorPagePath)
		handler, err = WithErrorPageMiddleware(errorPageFS, false, handler)
		if err != nil {
			slog.Error("Unable to parse custom error pages", "service", s.name, "path", options.ErrorPagePath, "error", err)
			return nil, ErrorUnableToLoadErrorPages
		}
	}

	if certManager != nil {
		slog.Debug("Using ACME handler", "service", s.name)
		handler = certManager.HTTPHandler(handler)
	}

	if options.ClientIPHeader != "" {
		handler = WithClientIPMiddleware(options.ClientIPHeader, handler)
	}

	return handler, nil
}

func (s *Service) serviceRequestWithTarget(w http.ResponseWriter, r *http.Request) {
	LoggingRequestContext(r).Service = s.name

	if !s.options.TLSEnabled && r.TLS != nil {
		SetErrorResponse(w, r, http.StatusServiceUnavailable, nil)
		return
	}

	if s.handleRedirectsIfNeeded(w, r) {
		return
	}

	if s.idleController.Enabled() {
		healthCheck, stopped, stopMessage, tracked, notify := s.admitRequest(r)
		if s.respondIfHealthCheckOrStopped(w, r, healthCheck, stopped, stopMessage) {
			return
		}
		if tracked {
			defer s.idleController.EndRequest()
		}
		if notify {
			s.idleController.FlushNotifications()
		}
	} else {
		state := s.pauseController.GetState()
		healthCheck := state != PauseStateRunning && s.targetOptions.IsHealthCheckRequest(r)
		stopped := state == PauseStateStopped
		var stopMessage string
		if stopped {
			stopMessage = s.pauseController.GetStopMessage()
		}
		if s.respondIfHealthCheckOrStopped(w, r, healthCheck, stopped, stopMessage) {
			return
		}
	}

	if s.waitForPauseIfNeeded(w, r) {
		return
	}

	sendRequest := s.startLoadBalancerRequest(w, r)
	if sendRequest != nil {
		sendRequest()
	}
}

func (s *Service) respondIfHealthCheckOrStopped(w http.ResponseWriter, r *http.Request, healthCheck, stopped bool, stopMessage string) bool {
	if healthCheck {
		// When paused or stopped, return success for any health check
		// requests from downstream services. Otherwise, they might consider
		// us as unhealthy while in that state, and remove us from their
		// pool.
		w.WriteHeader(http.StatusOK)
		return true
	}

	if stopped {
		templateArguments := struct{ Message string }{stopMessage}
		SetErrorResponse(w, r, http.StatusServiceUnavailable, templateArguments)
		return true
	}

	return false
}

func (s *Service) admitRequest(r *http.Request) (healthCheck bool, stopped bool, stopMessage string, tracked bool, notify bool) {
	s.lifecycleLock.RLock()
	defer s.lifecycleLock.RUnlock()

	state := s.pauseController.GetState()
	if state != PauseStateRunning && s.targetOptions.IsHealthCheckRequest(r) {
		return true, false, "", false, false
	}

	if state == PauseStateStopped {
		return false, true, s.pauseController.GetStopMessage(), false, false
	}

	tracked, notify = s.idleController.StartRequestDeferred()
	return false, false, "", tracked, notify
}

func (s *Service) startLoadBalancerRequest(w http.ResponseWriter, r *http.Request) func() {
	s.serviceLock.RLock()
	defer s.serviceLock.RUnlock()

	lb := s.loadBalancerForRequest(r)
	return lb.StartRequest(w, r)
}

func (s *Service) waitForPauseIfNeeded(w http.ResponseWriter, r *http.Request) bool {
	action, message := s.pauseController.Wait()
	switch action {
	case PauseWaitActionStopped:
		templateArguments := struct{ Message string }{message}
		SetErrorResponse(w, r, http.StatusServiceUnavailable, templateArguments)
		return true

	case PauseWaitActionTimedOut:
		slog.Warn("Rejecting request due to expired pause", "service", s.name, "path", r.URL.Path)
		SetErrorResponse(w, r, http.StatusGatewayTimeout, nil)
		return true
	}

	return false
}

func (s *Service) handleRedirectsIfNeeded(w http.ResponseWriter, r *http.Request) bool {
	if url := s.redirectURLIfNeeded(r); url != "" {
		w.Header().Set("Connection", "close")
		http.Redirect(w, r, url, http.StatusMovedPermanently)
		return true
	}
	return false
}

// redirectURLIfNeeded returns a full absolute URL to redirect to when either
// TLS redirection or canonical host redirection should occur. If no redirect is
// needed, it returns an empty string.
func (s *Service) redirectURLIfNeeded(r *http.Request) string {
	if !isInternalRequest(r) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}

		currentScheme := "http"
		if r.TLS != nil {
			currentScheme = "https"
		}

		desiredScheme := currentScheme
		if s.options.TLSEnabled && s.options.TLSRedirect && currentScheme == "http" {
			desiredScheme = "https"
		}

		desiredHost := host
		if s.options.CanonicalHost != "" && host != s.options.CanonicalHost {
			desiredHost = s.options.CanonicalHost
		}

		if desiredScheme != currentScheme || desiredHost != host {
			return desiredScheme + "://" + desiredHost + r.URL.RequestURI()
		}
	}

	return ""
}
