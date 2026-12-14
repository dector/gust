package coordinator

import (
	"context"
	"fmt"
	"net"
	"time"
)

// SetAppSwitcher connects the proxy's atomic cutover to the coordinator.
// Configure it before Run when green-blue is enabled.
func (c *Coordinator) SetAppSwitcher(switchApp func(port, version int) (<-chan struct{}, func())) {
	c.switchApp = switchApp
}

func (c *Coordinator) stageReplacement(ctx context.Context, runID, activePort int) restartCompleteEvent {
	ev := restartCompleteEvent{runID: runID, replacement: true}
	port, err := replacementPort(activePort)
	if err != nil {
		ev.err = fmt.Errorf("select replacement port: %w", err)
		return ev
	}
	ev = c.restart(ctx, runID, nil, port)
	ev.replacement = true
	if ev.err != nil {
		return ev
	}
	c.log.Printf("started replacement pid=%d on port %d", ev.proc.PID(), port)
	if err := c.waitForHealth(ctx, ev.proc, port, c.cfg.HealthPath); err != nil {
		_, _ = ev.proc.Stop(context.Background())
		ev.err = err
	}
	return ev
}

func replacementPort(activePort int) (int, error) {
	// Keep the socket open until after choosing an alternative to the active
	// port, which may not be bound if the active process just exited.
	for {
		ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return 0, err
		}
		defer ln.Close()
		if port := ln.Addr().(*net.TCPAddr).Port; port != activePort {
			return port, nil
		}
	}
}

func (c *Coordinator) drainApp(ctx context.Context, proc childProcess, drained <-chan struct{}, cancelRequests func()) {
	timer := time.NewTimer(c.cfg.DrainTimeout)
	defer timer.Stop()
	select {
	case <-drained:
	case <-proc.Done():
	case <-ctx.Done():
	case <-timer.C:
		c.log.Warnf("green-blue drain timed out after %s; stopping pid=%d", c.cfg.DrainTimeout, proc.PID())
	}
	cancelRequests()
	if _, err := proc.Stop(context.Background()); err != nil {
		c.log.Warnf("stop old green-blue instance pid=%d: %v", proc.PID(), err)
	}
}
