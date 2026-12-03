package iptvproxy

import (
	"bytes"
	"context"
	"io"
	"math"
	"net/http"
	"net/url"
	"sync"
	"time"
)

const (
	// maxSupportedBitrateBytesPerSec is the highest sustained upstream
	// bitrate the delay buffer is sized to hold for a full delay window
	// without the producer stalling — well above even a high-bitrate 4K feed,
	// with headroom.
	maxSupportedBitrateBytesPerSec = 100_000_000 / 8 // 100 Mbps

	// minDelayBufferBytes floors the capacity for very short delays, where
	// bitrate*delay alone would undersize it relative to bufferedCopy's own
	// chunk-at-a-time pacing.
	minDelayBufferBytes = 256 * bufferSize

	// coalesceWindow is how close together reads must be to share a chunk, and
	// so the most any byte's release time can move.
	coalesceWindow = 10 * time.Millisecond
)

// delayBufferLimit is how many bytes a delayedReader holds before it stops
// reading upstream. Counted in bytes, not reads: an upstream arriving in small
// pieces would otherwise fill the buffer long before `delay` had passed, and
// stall the very connection the buffer exists to smooth over.
func delayBufferLimit(delay time.Duration) int {
	return max(int(math.Ceil(delay.Seconds()*maxSupportedBitrateBytesPerSec)), minDelayBufferBytes)
}

// delayChunk is one read from the upstream side of a delayedReader, tagged
// with when it was read so Read can hold it until bufferDuration has
// elapsed. err is set instead of data on the final chunk, carrying the
// upstream's terminal error (io.EOF included) through the same queue
// rather than a second signaling path.
type delayChunk struct {
	data []byte
	err  error
	at   time.Time
}

// delayedReader wraps src so every byte read from it is held back before
// Read returns it, by an amount that ramps from ~0 up to delay over the
// first delay's worth of wall-clock time (see the elapsed/effectiveDelay
// calculation in Read), then holds steady at delay. Reading continues from
// src in the background the whole time. This trades full stall protection
// during that initial ramp for a near-immediate first byte: a chunk read a
// duration `a` after streaming started is held for only min(a, delay), so
// early on there's little or no reserve banked yet and an upstream hiccup in
// those first few seconds can still reach the client, but by the time `a`
// reaches delay the reader has caught up to the same full-delay protection
// as before, and stays there for the rest of the stream.
type delayedReader struct {
	ctx   context.Context
	delay time.Duration
	start time.Time
	limit int
	buf   []byte
	err   error

	mu     sync.Mutex
	queue  []delayChunk
	queued int
	// added and drained wake the one reader and the one pump respectively.
	added, drained chan struct{}
}

func newDelayedReader(ctx context.Context, src io.Reader, delay time.Duration) *delayedReader {
	dr := &delayedReader{
		ctx:     ctx,
		delay:   delay,
		start:   time.Now(),
		limit:   delayBufferLimit(delay),
		added:   make(chan struct{}, 1),
		drained: make(chan struct{}, 1),
	}
	go dr.pump(src)
	return dr
}

// pump reads src to completion (or until ctx is done) and queues every chunk,
// timestamped — including the terminal error, so Read never needs a second
// path to learn the stream ended.
func (dr *delayedReader) pump(src io.Reader) {
	buf := make([]byte, bufferSize)
	for {
		n, err := src.Read(buf)
		if n > 0 && !dr.push(delayChunk{data: buf[:n], at: time.Now()}) {
			return
		}
		if err != nil {
			dr.push(delayChunk{err: err, at: time.Now()})
			return
		}
	}
}

// push queues a copy of c, waiting while the buffer is full. It reports false
// if ctx ended first.
func (dr *delayedReader) push(c delayChunk) bool {
	for {
		dr.mu.Lock()
		if dr.queued < dr.limit {
			dr.enqueueLocked(c)
			dr.mu.Unlock()
			signal(dr.added)
			return true
		}
		dr.mu.Unlock()
		select {
		case <-dr.drained:
		case <-dr.ctx.Done():
			return false
		}
	}
}

// enqueueLocked merges c into the newest chunk when they arrived together, so a
// stream delivered in tiny reads doesn't cost an entry per read.
func (dr *delayedReader) enqueueLocked(c delayChunk) {
	dr.queued += len(c.data)
	if n := len(dr.queue); n > 0 && c.err == nil {
		last := &dr.queue[n-1]
		if len(last.data)+len(c.data) <= bufferSize && c.at.Sub(last.at) < coalesceWindow {
			last.data = append(last.data, c.data...)
			return
		}
	}
	c.data = bytes.Clone(c.data)
	dr.queue = append(dr.queue, c)
}

// pop takes the oldest chunk, waiting for one to arrive.
func (dr *delayedReader) pop() (delayChunk, error) {
	for {
		dr.mu.Lock()
		if len(dr.queue) > 0 {
			c := dr.queue[0]
			dr.queue[0] = delayChunk{}
			dr.queue = dr.queue[1:]
			dr.queued -= len(c.data)
			dr.mu.Unlock()
			signal(dr.drained)
			return c, nil
		}
		dr.mu.Unlock()
		select {
		case <-dr.added:
		case <-dr.ctx.Done():
			return delayChunk{}, dr.ctx.Err()
		}
	}
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Read implements io.Reader, releasing each chunk pump read only once delay
// has passed since it read it.
func (dr *delayedReader) Read(p []byte) (int, error) {
	if len(dr.buf) == 0 {
		if dr.err != nil {
			return 0, dr.err
		}
		chunk, err := dr.pop()
		if err != nil {
			return 0, err
		}
		// Ramp the held-back amount from 0 up to dr.delay over the first
		// dr.delay of wall-clock time since streaming started, rather than
		// applying the full delay from the very first chunk — see the
		// delayedReader doc comment.
		effectiveDelay := min(dr.delay, chunk.at.Sub(dr.start))
		if wait := time.Until(chunk.at.Add(effectiveDelay)); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
			case <-dr.ctx.Done():
				timer.Stop()
				return 0, dr.ctx.Err()
			}
		}
		if chunk.err != nil {
			dr.err = chunk.err
			return 0, dr.err
		}
		dr.buf = chunk.data
	}
	n := copy(p, dr.buf)
	dr.buf = dr.buf[n:]
	return n, nil
}

// pipeResponseWriter adapts an io.Writer to http.ResponseWriter so
// streamWithReconnect — which needs a ResponseWriter to write and flush a
// live stream's bytes — can be pointed at an io.Pipe instead of the real
// client connection. Header/WriteHeader are meaningless for a pipe and
// Flush needs no implementation: bufferedCopy already tolerates
// http.ErrNotSupported from http.NewResponseController when the underlying
// writer doesn't support flushing, and an io.PipeWriter's Write already
// blocks until its reader consumes the bytes, so there's nothing to flush.
type pipeResponseWriter struct {
	w io.Writer
}

func (p pipeResponseWriter) Header() http.Header         { return http.Header{} }
func (p pipeResponseWriter) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p pipeResponseWriter) WriteHeader(int)             {}

// streamLive serves a live TS stream, optionally through the delay buffer
// described on delayedReader. Disabled, it's exactly streamWithReconnect;
// enabled, streamWithReconnect instead writes into an in-memory pipe (so its
// own reconnect/gap-bridging logic is unchanged) and a delayedReader between
// that pipe and the real client absorbs upstream hiccups shorter than the
// configured duration before they ever reach the client.
func (s *feedService) streamLive(ctx context.Context, w http.ResponseWriter, reqHeader http.Header, target *url.URL, initialBody io.ReadCloser) error {
	if s.clientBufferDelay == nil {
		return s.streamWithReconnect(ctx, w, reqHeader, target, initialBody)
	}

	// producerCtx is canceled as soon as this function stops reading from the
	// buffer (client disconnected downstream, or the real write to w failed)
	// so streamWithReconnect's own ctx.Err() check ends it promptly instead
	// of retrying against an upstream nothing is consuming anymore.
	producerCtx, cancelProducer := context.WithCancel(ctx)
	defer cancelProducer()

	pr, pw := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		err := s.streamWithReconnect(producerCtx, pipeResponseWriter{pw}, reqHeader, target, initialBody)
		pw.CloseWithError(err)
		errCh <- err
	}()

	dr := newDelayedReader(ctx, pr, *s.clientBufferDelay)
	_, copyErr := bufferedCopy(w, dr, nil)

	// Unblock the producer if it's still writing: canceling producerCtx alone
	// doesn't interrupt an in-flight, already-blocked pipe Write, only the
	// next ctx.Err() check.
	cancelProducer()
	pr.CloseWithError(copyErr)
	producerErr := <-errCh

	if copyErr != nil {
		return copyErr
	}
	return producerErr
}
