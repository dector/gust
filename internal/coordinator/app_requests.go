package coordinator

import (
	"context"
	"errors"
)

type beginAppRequest struct{ reply chan error }
type endAppRequest struct{ reply chan error }

// AcquireApp keeps the app awake until the returned release function is called.
// A request arriving during idle shutdown waits for the next start to be ready.
func (c *Coordinator) AcquireApp(ctx context.Context) (release func(), err error) {
	if c.cfg.SleepAfter <= 0 {
		return func() {}, nil
	}

	reply := make(chan error, 1)
	stopped := errors.New("Gust is shutting down")
	// Queue begin before end even if the request times out before a reply.
	select {
	case c.events <- beginAppRequest{reply}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.done:
		return nil, stopped
	}
	release = func() { c.send(endAppRequest{reply}) }
	select {
	case err = <-reply:
		if err == nil {
			return release, nil
		}
	case <-ctx.Done():
		err = ctx.Err()
	case <-c.done:
		err = stopped
	}
	release()
	return nil, err
}
