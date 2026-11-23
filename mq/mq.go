package mq

import (
	"context"
	"errors"
	"io"

	"github.com/go-sphere/sphere/core/task"
)

// ErrPubSubClosed is returned by Broadcast and Subscribe after
// PubSub.RequestStop or task.Task.Stop.
var ErrPubSubClosed = errors.New("mq: pubsub closed")

// Queue is point-to-point messaging: one consumer, FIFO. Close semantics are
// driver-split — memory stops the queue; redis Close is a no-op.
//
// Consuming removes the record and nothing acknowledges it: a record taken by
// a consumer that then crashes, fails, or cannot decode it is not redelivered,
// and a Publish retried after an error can enqueue it twice. See the package
// comment for where to put work that needs retries.
//
// A ctx that is already done fails Publish and Consume with its error, without
// enqueuing or taking a message.
type Queue[T any] interface {
	// Publish sends a message to the specified topic queue.
	// The message will be delivered to one available consumer.
	Publish(ctx context.Context, topic string, data T) error

	// Consume retrieves the next available message from the specified topic queue.
	// This operation typically blocks until a message is available or the context is cancelled.
	Consume(ctx context.Context, topic string) (T, error)

	// TryConsume retrieves the next available message from the specified topic queue without blocking.
	//
	// Check the error first. A non-nil error means the message was not delivered
	// — the queue is closed, the context was cancelled, the transport broke —
	// and the bool must not be read as "nothing was waiting". A driver that
	// already took an element off the queue before failing to decode it reports
	// the error together with ok=true so the loss is not misreported as an empty
	// queue (see redis.DecodeError). Only when the error is nil does the bool
	// report whether a message was taken, with false meaning the queue was empty.
	//
	// A polling loop must therefore be written as:
	//
	//	v, ok, err := q.TryConsume(ctx, topic)
	//	if err != nil {
	//		return err
	//	}
	//	if !ok {
	//		time.Sleep(interval)
	//		continue
	//	}
	//
	// Branching on the bool first spins forever once the queue is closed, and
	// swallows every transport error on the way.
	TryConsume(ctx context.Context, topic string) (T, bool, error)

	// PurgeQueue removes all pending messages from the specified topic queue.
	PurgeQueue(ctx context.Context, topic string) error

	io.Closer
}

// Handler processes one PubSub message. ctx is the lifetime context of the
// Subscription and is cancelled before the subscription begins stopping.
// Handlers should use it to interrupt blocking work promptly.
//
// The returned error is logged by the driver and otherwise ignored: delivery is
// not retried, the message is not requeued, and the subscription stays alive. A
// panic in a Handler is recovered by the driver and likewise does not stop the
// subscription.
type Handler[T any] func(ctx context.Context, data T) error

// Subscription is the lifecycle handle returned by PubSub.Subscribe.
//
// Stop requests cancellation and returns without waiting for the Handler, so
// it is safe to call from inside that Handler. Done closes once the consumer
// goroutine and any running Handler have returned. Stop is idempotent.
//
// A non-nil error from Stop reports that the underlying transport could not be
// released (for example the Redis connection); the subscription still stops and
// Done still closes. Implementations holding no transport resource return nil.
type Subscription interface {
	Stop() error
	Done() <-chan struct{}
}

// PubSub provides best-effort typed publish-subscribe delivery.
//
// Lifecycle is two-phase so shutdown is reentrant-safe: RequestStop and
// StopTopic request cancellation; Done (or the channel returned by StopTopic)
// reports quiescence. The embedded task.Task makes a PubSub directly usable in
// task.Group and boot.Run. Start is the blocking lifecycle wait; it does not
// gate Subscribe or Broadcast, so subscriptions may be registered first.
type PubSub[T any] interface {
	task.Task

	// Broadcast sends a message to all subscribers of the specified topic.
	//
	// Delivery is best-effort: implementations must not block on a subscriber
	// that cannot keep up, so a slow or stalled subscriber may miss messages.
	// A nil error means the message was handed to the transport, not that every
	// subscriber observed it. Use Queue when messages must not be dropped.
	Broadcast(ctx context.Context, topic string, data T) error

	// Subscribe registers handler on topic. ctx controls the full subscription
	// lifetime, not just setup; cancelling it stops the subscription. The caller
	// owns the returned handle and may call Stop independently of the PubSub.
	Subscribe(ctx context.Context, topic string, handler Handler[T]) (Subscription, error)

	// StopTopic requests cancellation of every subscription currently registered
	// on topic. It does not wait and is safe to call from a Handler. The returned
	// channel closes when those subscriptions are quiescent, and is valid even
	// when the error is non-nil. Subscriptions that are still stopping count as
	// registered, so a repeated call waits for them too. Later Subscribe calls
	// create a new generation and are not covered by that channel.
	StopTopic(topic string) (<-chan struct{}, error)

	// RequestStop requests cancellation of every subscription and prevents future
	// Broadcast and Subscribe calls. It does not wait for Handlers and is safe to
	// call from a Handler. RequestStop is idempotent.
	RequestStop() error

	// Done closes after RequestStop has been called and every subscription and
	// running Handler has returned.
	Done() <-chan struct{}
}

// MessageQueue is Queue plus PubSub. Its Close method closes the Queue and
// requests PubSub stop without waiting; task.Task.Stop closes the Queue and
// waits for PubSub quiescence.
type MessageQueue[T any] interface {
	Queue[T]
	PubSub[T]
}
