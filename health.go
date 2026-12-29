package portd

import (
	"fmt"
	"net/http"
	"time"

	"go.uber.org/zap"
)

const maxFailCount = 3

// HealthChecker periodically checks registered services and manages their routes.
type HealthChecker struct {
	registry *Registry
	interval time.Duration
	logger   *zap.Logger
	client   *http.Client
	stopCh   chan struct{}
}

func NewHealthChecker(registry *Registry, interval time.Duration, logger *zap.Logger) *HealthChecker {
	return &HealthChecker{
		registry: registry,
		interval: interval,
		logger:   logger,
		client:   &http.Client{Timeout: 5 * time.Second},
		stopCh:   make(chan struct{}),
	}
}

func (hc *HealthChecker) Start() {
	go hc.run()
}

// Stop signals the checker and returns without waiting for it. Caddy calls this
// during a config reload, and the reload may be one the checker itself asked for
// by changing a route: waiting here would leave each waiting on the other until
// the admin request timed out.
func (hc *HealthChecker) Stop() {
	close(hc.stopCh)
}

func (hc *HealthChecker) run() {
	ticker := time.NewTicker(hc.interval)
	defer ticker.Stop()

	for {
		select {
		case <-hc.stopCh:
			return
		case <-ticker.C:
			hc.checkAll()
		}
	}
}

func (hc *HealthChecker) checkAll() {
	for _, svc := range hc.registry.List() {
		select {
		case <-hc.stopCh:
			return
		default:
		}
		if svc.HealthURI == "" {
			continue
		}
		hc.checkService(svc)
	}
}

func (hc *HealthChecker) checkService(svc *ServiceEntry) {
	ok := hc.probe(svc)

	changeMu.Lock()
	defer changeMu.Unlock()

	// The probe ran without the lock, so the service may have been removed or
	// registered again since. The result says nothing about the new entry.
	current := hc.registry.Get(svc.Name)
	if current == nil || current.Port != svc.Port || current.Host != svc.Host ||
		!current.RegisteredAt.Equal(svc.RegisteredAt) {
		return
	}

	if ok {
		hc.handleSuccess(current)
	} else {
		hc.handleFailure(current)
	}
}

func (hc *HealthChecker) probe(svc *ServiceEntry) bool {
	resp, err := hc.client.Get(fmt.Sprintf("http://%s:%d%s", svc.Host, svc.Port, svc.HealthURI))
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 400
}

// handleSuccess requires changeMu. The service is marked healthy only once its
// route is back, so a failed attempt is repeated at the next check.
func (hc *HealthChecker) handleSuccess(svc *ServiceEntry) {
	if !svc.Healthy {
		hc.logger.Info("service recovered, restoring route",
			zap.String("name", svc.Name),
		)
		if err := EnsureRoute(svc); err != nil {
			hc.logger.Error("failed to restore route for recovered service",
				zap.String("name", svc.Name),
				zap.Error(err),
			)
			return
		}
	}
	hc.registry.SetHealthy(svc.Name, true)
}

// handleFailure requires changeMu. The service is marked unhealthy only once its
// route is gone, so a failed attempt is repeated at the next check.
func (hc *HealthChecker) handleFailure(svc *ServiceEntry) {
	count := hc.registry.IncrementFail(svc.Name)

	if count >= maxFailCount && svc.Healthy {
		hc.logger.Warn("service unhealthy, removing route",
			zap.String("name", svc.Name),
			zap.Int("consecutive_failures", count),
		)
		if err := RemoveRoute(svc.Name); err != nil {
			hc.logger.Error("failed to remove route for unhealthy service",
				zap.String("name", svc.Name),
				zap.Error(err),
			)
			return
		}
		hc.registry.SetHealthy(svc.Name, false)
	}
}
