package reverseproxy

import (
	"bytes"
	"errors"
	"io"
	"sync"
)

// cacheQueueMaxBytes is how many bytes a cacheQueue holds before it reports
// overflow: 512 KiB of a response that the cache is not keeping up with.
// Dropping the cache beyond that point is deliberate: the alternative is to
// hold the bytes, and with them the upstream response, in memory for as long as
// the backend stalls. The bound is in bytes rather than chunks, so a response
// that arrives in many small reads is not dropped sooner than a large one.
const cacheQueueMaxBytes = 512 * 1024

// errCacheQueueFull is reported by cacheQueue.Write once the queue holds
// cacheQueueMaxBytes. It is the caller's signal to abandon the cache and keep
// serving the client.
var errCacheQueueFull = errors.New("reverseproxy: cache queue is full")

// cacheQueue is the hand-off between the code copying the upstream body to the
// client and the goroutine saving that body to the cache.
//
// Unlike an io.Pipe, a write never waits for the reader (cache.Save), so a
// stalled cache backend cannot throttle the client copy. The cache is
// best-effort; the client must not pay for it.
//
// Write appends a copy of the chunk and returns immediately. A queue that
// would exceed cacheQueueMaxBytes is reported as errCacheQueueFull rather than
// blocking. Read drains the queue in order and then reports the writer's
// terminal error, or io.EOF when the stream ended cleanly. One goroutine writes
// and one reads; CloseWithError may be called from either and more than once,
// and any bytes already queued are still delivered.
type cacheQueue struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	err    error
	closed bool
	// ready holds a token whenever buf may be non-empty and is closed with the
	// stream, so a blocked Read wakes for either.
	ready chan struct{}
}

func newCacheQueue() *cacheQueue {
	return &cacheQueue{ready: make(chan struct{}, 1)}
}

// Write appends p. It never blocks: a write that would take the queue past
// cacheQueueMaxBytes reports errCacheQueueFull so the caller can drop the cache
// instead of the client's stream. A single chunk larger than the limit is
// accepted into an empty queue. A write after CloseWithError reports
// io.ErrClosedPipe.
func (q *cacheQueue) Write(p []byte) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return 0, io.ErrClosedPipe
	}
	if q.buf.Len() > 0 && q.buf.Len()+len(p) > cacheQueueMaxBytes {
		return 0, errCacheQueueFull
	}
	q.buf.Write(p)
	select {
	case q.ready <- struct{}{}:
	default:
	}
	return len(p), nil
}

// CloseWithError ends the stream once. Queued bytes are still readable;
// afterwards Read reports err, or io.EOF when err is nil.
func (q *cacheQueue) CloseWithError(err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	q.closed = true
	q.err = err
	close(q.ready)
}

// Read drains queued bytes in order, blocking only until the writer queues more
// or ends the stream.
func (q *cacheQueue) Read(p []byte) (int, error) {
	for {
		q.mu.Lock()
		if q.buf.Len() > 0 {
			n, _ := q.buf.Read(p)
			q.mu.Unlock()
			return n, nil
		}
		if q.closed {
			err := q.err
			q.mu.Unlock()
			if err != nil {
				return 0, err
			}
			return 0, io.EOF
		}
		q.mu.Unlock()
		<-q.ready
	}
}
