package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/rpc"
	"net/url"
	"strings"
	"sync"
	"time"
)

const EventsEndpointPath = "/events"

type CommandHandler struct {
	rpcServer    *rpc.Server
	rpcListener  net.Listener
	httpListener *chanListener
	httpServer   *http.Server
	ctx          context.Context
	cancel       context.CancelFunc
	router       *Router
}

type DeployArgs struct {
	Service           string
	TargetURLs        []string
	ReaderURLs        []string
	DeploymentOptions DeploymentOptions
	ServiceOptions    ServiceOptions
	TargetOptions     TargetOptions
}

type PauseArgs struct {
	Service      string
	DrainTimeout time.Duration
	PauseTimeout time.Duration
}

type StopArgs struct {
	Service      string
	DrainTimeout time.Duration
	Message      string
}

type ResumeArgs struct {
	Service string
}

type RemoveArgs struct {
	Service string
}

type RolloutDeployArgs struct {
	Service           string
	TargetURLs        []string
	ReaderURLs        []string
	DeploymentOptions DeploymentOptions
}

type RolloutSetArgs struct {
	Service    string
	Percentage int
	Allowlist  []string
}

type RolloutEnableArgs struct {
	Service string
}

type RolloutDisableArgs struct {
	Service string
}

type RolloutRemoveArgs struct {
	Service      string
	DrainTimeout time.Duration
}

type ListResponse struct {
	Targets ServiceDescriptionMap `json:"services"`
}

func NewCommandHandler(router *Router) *CommandHandler {
	return &CommandHandler{
		router: router,
	}
}

func (h *CommandHandler) Start(socketPath string) error {
	h.rpcServer = rpc.NewServer()
	if err := h.rpcServer.RegisterName("kamal-proxy", h); err != nil {
		slog.Error("Failed to register RPC handler", "error", err)
		return err
	}

	var err error
	h.rpcListener, err = net.Listen("unix", socketPath)
	if err != nil {
		slog.Error("Failed to start RPC listener", "error", err)
		return err
	}

	h.ctx, h.cancel = context.WithCancel(context.Background())
	h.httpListener = newChanListener(h.rpcListener.Addr())

	mux := http.NewServeMux()
	mux.HandleFunc("GET "+EventsEndpointPath, h.handleEvents)
	h.httpServer = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: DefaultReadHeaderTimeout,
		BaseContext: func(net.Listener) context.Context {
			return h.ctx
		},
	}

	go func() {
		if err := h.httpServer.Serve(h.httpListener); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			slog.Error("Error serving event stream", "error", err)
		}
	}()

	go func() {
		for {
			conn, err := h.rpcListener.Accept()
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					slog.Debug("Closing RPC listener")
					return
				} else {
					slog.Error("Error accepting RPC connection", "error", err)
					continue
				}
			}

			go h.serveConn(conn)
		}
	}()

	return nil
}

func (h *CommandHandler) Close() error {
	if h.cancel != nil {
		h.cancel()
	}
	if h.httpListener != nil {
		_ = h.httpListener.Close()
	}
	if h.httpServer != nil {
		_ = h.httpServer.Close()
	}
	if h.rpcListener != nil {
		return h.rpcListener.Close()
	}
	return nil
}

func (h *CommandHandler) Deploy(args DeployArgs, reply *bool) error {
	return h.router.DeployService(args.Service, args.TargetURLs, args.ReaderURLs, args.ServiceOptions, args.TargetOptions, args.DeploymentOptions)
}

func (h *CommandHandler) Pause(args PauseArgs, reply *bool) error {
	return h.router.PauseService(args.Service, args.DrainTimeout, args.PauseTimeout)
}

func (h *CommandHandler) Stop(args StopArgs, reply *bool) error {
	return h.router.StopService(args.Service, args.DrainTimeout, args.Message)
}

func (h *CommandHandler) Resume(args ResumeArgs, reply *bool) error {
	return h.router.ResumeService(args.Service)
}

func (h *CommandHandler) Remove(args RemoveArgs, reply *bool) error {
	return h.router.RemoveService(args.Service)
}

func (h *CommandHandler) List(args bool, reply *ListResponse) error {
	reply.Targets = h.router.ListActiveServices()

	return nil
}

func (h *CommandHandler) RolloutDeploy(args RolloutDeployArgs, reply *bool) error {
	return h.router.SetRolloutTargets(args.Service, args.TargetURLs, args.ReaderURLs, args.DeploymentOptions)
}

func (h *CommandHandler) RolloutSet(args RolloutSetArgs, reply *bool) error {
	return h.router.SetRolloutSplit(args.Service, args.Percentage, args.Allowlist)
}

func (h *CommandHandler) RolloutEnable(args RolloutEnableArgs, reply *bool) error {
	return h.router.EnableRollout(args.Service)
}

func (h *CommandHandler) RolloutDisable(args RolloutDisableArgs, reply *bool) error {
	return h.router.DisableRollout(args.Service)
}

func (h *CommandHandler) RolloutRemove(args RolloutRemoveArgs, reply *bool) error {
	return h.router.RemoveRolloutTargets(args.Service, args.DrainTimeout)
}

func OpenEventStream(ctx context.Context, socketPath string, filter EventFilter) (io.ReadCloser, error) {
	query := url.Values{}
	for _, service := range filter.Services {
		query.Add("service", service)
	}
	for _, event := range filter.Events {
		query.Add("event", string(event))
	}

	endpoint := "http://kamal-proxy" + EventsEndpointPath
	if encoded := query.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", socketPath)
		},
		DisableCompression: true,
	}

	client := &http.Client{Transport: transport}
	resp, err := client.Do(req)
	if err != nil {
		transport.CloseIdleConnections()
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		transport.CloseIdleConnections()
		message := strings.TrimSpace(string(body))
		if message == "" {
			message = resp.Status
		}
		return nil, fmt.Errorf("failed to watch events: %s", message)
	}

	return &eventStreamReader{
		ReadCloser: resp.Body,
		transport:  transport,
	}, nil
}

type eventStreamReader struct {
	io.ReadCloser
	transport *http.Transport
}

func (r *eventStreamReader) Close() error {
	err := r.ReadCloser.Close()
	r.transport.CloseIdleConnections()
	return err
}

func (h *CommandHandler) serveConn(conn net.Conn) {
	br := bufio.NewReader(conn)
	prefix, err := br.Peek(4)
	if err != nil {
		_ = conn.Close()
		return
	}

	buffered := &bufferedConn{Conn: conn, reader: br}
	if isHTTPRequestPrefix(prefix) {
		if !h.httpListener.enqueue(buffered) {
			_ = buffered.Close()
		}
		return
	}

	h.rpcServer.ServeConn(buffered)
}

func isHTTPRequestPrefix(prefix []byte) bool {
	switch string(prefix) {
	case "GET ", "HEAD", "POST", "PUT ", "DELE", "OPTI":
		return true
	default:
		return false
	}
}

func (h *CommandHandler) handleEvents(w http.ResponseWriter, r *http.Request) {
	filter, err := parseEventFilter(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	sub, err := h.router.Events().Subscribe(filter)
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	defer h.router.Events().Unsubscribe(sub)

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	encoder := json.NewEncoder(w)
	for {
		select {
		case <-r.Context().Done():
			return
		case event, ok := <-sub.Events():
			if !ok {
				return
			}
			if err := encoder.Encode(event); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func parseEventFilter(r *http.Request) (EventFilter, error) {
	query := r.URL.Query()
	var filter EventFilter

	filter.Services = append(filter.Services, splitCSVParams(query["service"])...)

	for _, raw := range splitCSVParams(query["event"]) {
		eventType, err := ParseEventType(raw)
		if err != nil {
			return EventFilter{}, err
		}
		filter.Events = append(filter.Events, eventType)
	}

	return filter, nil
}

func splitCSVParams(values []string) []string {
	var result []string
	for _, value := range values {
		for item := range strings.SplitSeq(value, ",") {
			if item != "" {
				result = append(result, item)
			}
		}
	}
	return result
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.reader.Read(p)
}

type chanListener struct {
	addr   net.Addr
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newChanListener(addr net.Addr) *chanListener {
	return &chanListener{
		addr:   addr,
		conns:  make(chan net.Conn),
		closed: make(chan struct{}),
	}
}

func (l *chanListener) enqueue(conn net.Conn) bool {
	select {
	case l.conns <- conn:
		return true
	case <-l.closed:
		return false
	}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() {
		close(l.closed)
	})
	return nil
}

func (l *chanListener) Addr() net.Addr {
	return l.addr
}
