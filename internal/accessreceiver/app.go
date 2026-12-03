package accessreceiver

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"butterfly.orx.me/core/app"
	"butterfly.orx.me/core/observe/otel"
	"connectrpc.com/connect"
	"github.com/gin-gonic/gin"

	"github.com/icebase/mu/proto/access/v1/accessv1connect"
)

const (
	// ServiceName is the Butterfly service name (and config key).
	ServiceName = "mu-access-receiver"
	// DefaultNamespace is the Butterfly namespace (Consul key prefix).
	DefaultNamespace = "mu"
	healthCheckName  = "clickhouse"
	healthTimeout    = 3 * time.Second
	maxQueryBody     = 1 << 20
)

// Service wires configuration, storage and handlers into a Butterfly app.
type Service struct {
	cfg *Config

	mu       sync.RWMutex
	store    Store
	handlers *Handlers
}

// NewService returns a Service whose configuration Butterfly fills in.
func NewService() *Service { return &Service{cfg: &Config{}} }

// AppConfig returns the Butterfly application config. Run it with
// core.New(svc.AppConfig()).Run().
func (s *Service) AppConfig() *app.Config {
	return &app.Config{
		Namespace:    DefaultNamespace,
		Service:      ServiceName,
		Config:       s.cfg,
		Router:       s.Route,
		InitFunc:     []func() error{s.Init},
		TeardownFunc: []func() error{s.Close},
		HealthChecks: []app.HealthCheck{{Name: healthCheckName, Check: s.ping}},
	}
}

// Init opens ClickHouse and builds the handlers. Butterfly runs it after the
// configuration has been loaded and validated.
func (s *Service) Init() error {
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.Access.ClickHouse.DialTimeout+s.cfg.Access.ClickHouse.WriteTimeout)
	defer cancel()
	store, err := OpenClickHouse(ctx, s.cfg.Access.ClickHouse)
	if err != nil {
		return err
	}
	h := NewHandlers(s.cfg, store, NewMetrics(otel.PrometheusRegistry()))
	s.mu.Lock()
	s.store, s.handlers = store, h
	s.mu.Unlock()
	slog.Info("mu-access-receiver ready", "clickhouse_addrs", len(s.cfg.Access.ClickHouse.Addr))
	return nil
}

// Route mounts the Connect services and the Loki webhook. Butterfly calls it
// after Init.
func (s *Service) Route(r *gin.Engine) {
	s.mu.RLock()
	h := s.handlers
	s.mu.RUnlock()
	if h == nil {
		// Init failed or did not run: serve nothing rather than panic.
		slog.Error("access handlers are not initialised; no routes mounted")
		return
	}
	h.Mount(r)
}

// Close releases the ClickHouse connection.
func (s *Service) Close() error {
	s.mu.Lock()
	store := s.store
	s.store = nil
	s.mu.Unlock()
	if store == nil {
		return nil
	}
	return store.Close()
}

func (s *Service) ping(ctx context.Context) error {
	s.mu.RLock()
	store := s.store
	s.mu.RUnlock()
	if store == nil {
		return errors.New("storage not initialised")
	}
	ctx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()
	return store.Ping(ctx)
}

// Handlers bundles the HTTP surface of the service.
type Handlers struct {
	Ingestor *Ingestor
	ingest   *IngestHandler
	query    *QueryHandler
	webhook  *WebhookHandler
	cfg      *Config
}

// NewHandlers builds all handlers over a store. cfg must be validated.
func NewHandlers(cfg *Config, store Store, metrics *Metrics) *Handlers {
	in := NewIngestor(store, cfg.Access, cfg.LogLocation(), metrics)
	return &Handlers{
		Ingestor: in,
		ingest:   NewIngestHandler(in),
		query:    NewQueryHandler(store, cfg.Access.ClickHouse.QueryTimeout, metrics),
		webhook:  NewWebhookHandler(in, cfg.IngestToken(), cfg.Access.MaxBodyBytes),
		cfg:      cfg,
	}
}

// Mount registers every route on the engine.
func (h *Handlers) Mount(r *gin.Engine) {
	maxBody := connect.WithReadMaxBytes(int(h.cfg.Access.MaxBodyBytes))
	ingestPath, ingestHandler := accessv1connect.NewV2FlyAccessIngestServiceHandler(h.ingest,
		connect.WithInterceptors(bearerInterceptor(h.cfg.IngestToken())), maxBody)
	queryPath, queryHandler := accessv1connect.NewV2FlyAccessQueryServiceHandler(h.query, connect.WithReadMaxBytes(maxQueryBody),
		connect.WithInterceptors(bearerInterceptor(h.cfg.QueryToken())))
	r.Any(ingestPath+"*rpc", gin.WrapH(ingestHandler))
	r.Any(queryPath+"*rpc", gin.WrapH(queryHandler))
	r.POST(WebhookPath, h.webhook.Handle)
}
