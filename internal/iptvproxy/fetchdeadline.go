package iptvproxy

import (
	"context"
	"errors"
	"io"
	"time"
)

// maxFetchDuration bounds a playlist, guide or API fetch however steadily it
// arrives, so an upstream that trickles forever can't hold its callers.
const maxFetchDuration = 5 * time.Minute

// minPlaylistTimeout is the least a feed's top-level playlist is waited for,
// whatever its timeout: a provider generates the whole list before sending a
// byte of it, which for a large one takes far longer than a channel should be
// given to answer.
const minPlaylistTimeout = time.Minute

var (
	errUpstreamStalled = errors.New("upstream stalled")
	errUpstreamTooSlow = errors.New("upstream fetch took too long")
)

// fetchDeadline cancels an upstream fetch that stalls for the feed's timeout.
// A flat deadline over the whole fetch would instead fail every large playlist
// from a slow upstream while it is still arriving.
type fetchDeadline struct {
	timeout    time.Duration
	idle, hard *time.Timer
}

// newFetchDeadline's context is canceled if no response body byte read through
// reader arrives within timeout, counting from now. Timers rather than
// context.WithTimeout, so a caller can stop them before relaying a body.
func newFetchDeadline(parent context.Context, timeout time.Duration) (context.Context, *fetchDeadline, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(parent)
	d := &fetchDeadline{
		timeout: timeout,
		idle:    time.AfterFunc(timeout, func() { cancel(errUpstreamStalled) }),
		hard:    time.AfterFunc(maxFetchDuration, func() { cancel(errUpstreamTooSlow) }),
	}
	return ctx, d, func() {
		d.stop()
		cancel(nil)
	}
}

func (d *fetchDeadline) stop() {
	d.idle.Stop()
	d.hard.Stop()
}

// reader restarts the stall timer on every read from r that makes progress. It
// must not be read after stop, which it would undo.
func (d *fetchDeadline) reader(r io.Reader) io.Reader {
	return progressReader{r: r, d: d}
}

type progressReader struct {
	r io.Reader
	d *fetchDeadline
}

func (p progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.d.idle.Reset(p.d.timeout)
	}
	return n, err
}
