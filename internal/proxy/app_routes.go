package proxy

import (
	"context"
	"net/http"
	"sync"
)

// appRoutes makes choosing a backend and counting its in-flight requests
// atomic with respect to a cutover.
type appRoutes struct {
	mu      sync.Mutex
	current *appRoute
}

type appRoute struct {
	port, version int
	inFlight      int
	retired       bool
	drained       chan struct{}
	ctx           context.Context
	cancel        context.CancelFunc
}

func newAppRoute(port, version int) *appRoute {
	ctx, cancel := context.WithCancel(context.Background())
	return &appRoute{port: port, version: version, drained: make(chan struct{}), ctx: ctx, cancel: cancel}
}

type appRouteKey struct{}

type appRouteBinding struct {
	port, version int
	route         *appRoute
}

func (routes *appRoutes) bind(req *http.Request) (*http.Request, func()) {
	routes.mu.Lock()
	route := routes.current
	route.inFlight++
	binding := appRouteBinding{port: route.port, version: route.version, route: route}
	routes.mu.Unlock()

	ctx, cancel := context.WithCancel(context.WithValue(req.Context(), appRouteKey{}, binding))
	stop := context.AfterFunc(route.ctx, cancel)
	return req.WithContext(ctx), func() {
		stop()
		cancel()
		routes.mu.Lock()
		route.inFlight--
		if route.retired && route.inFlight == 0 {
			close(route.drained)
		}
		routes.mu.Unlock()
	}
}

// SwitchApp routes new requests to port. On cutover it returns a signal for
// when the previous route drains and a function to cancel its remaining requests.
// Publishing readiness on the same port preserves its in-flight request count.
func (s *Server) SwitchApp(port, version int) (<-chan struct{}, func()) {
	routes := s.appRoutes
	routes.mu.Lock()
	defer routes.mu.Unlock()
	old := routes.current
	if old.port == port {
		old.version = version
		return nil, nil
	}
	routes.current = newAppRoute(port, version)
	old.retired = true
	if old.inFlight == 0 {
		close(old.drained)
	}
	return old.drained, old.cancel
}

func (routes *appRoutes) isCurrent(req *http.Request) bool {
	binding, ok := req.Context().Value(appRouteKey{}).(appRouteBinding)
	if !ok {
		return true
	}
	routes.mu.Lock()
	defer routes.mu.Unlock()
	return routes.current == binding.route
}
