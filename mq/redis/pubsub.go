package redis

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/go-sphere/confstore/codec"
	"github.com/go-sphere/sphere/core/safe"
	"github.com/go-sphere/sphere/log"
	"github.com/go-sphere/sphere/mq"
	"github.com/redis/go-redis/v9"
)

const channelSendTimeout = 100 * time.Millisecond

var closedChan = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

type subscription[T any] struct {
	topic   string
	handler mq.Handler[T]
	raw     *redis.PubSub
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
	stop    sync.Once
	stopErr error
}

func (s *subscription[T]) Stop() error {
	// Keep the subscription registered until run() exits so StopTopic/RequestStop
	// still await any in-flight handler before removing it from p.subscriptions.
	return s.requestStop()
}

func (s *subscription[T]) Done() <-chan struct{} {
	return s.done
}

func (s *subscription[T]) requestStop() error {
	s.stop.Do(func() {
		s.cancel()
		s.stopErr = s.raw.Close()
	})
	return s.stopErr
}

// PubSub implements typed best-effort delivery over Redis Pub/Sub. The Redis
// client is injected and remains owned by the caller.
//
// A subscription's Handler runs inline on its receive goroutine, so a slow
// Handler delays that subscription's own delivery and its Done (Stop and the
// task lifecycle both wait for running handlers). If the Handler stalls long
// enough for go-redis' per-subscription buffer to fill, that subscription's
// messages are dropped, as best-effort delivery allows; other subscriptions
// have their own receive goroutines and are unaffected. Create it with
// NewPubSub; the zero value is not usable.
type PubSub[T any] struct {
	identifier string
	client     *redis.Client
	codec      codec.Codec

	mu            sync.RWMutex
	subscriptions map[string][]*subscription[T]
	closed        bool
	done          chan struct{}
	stopOnce      sync.Once
	stopErr       error
	handlers      sync.WaitGroup
}

// NewPubSub creates a Redis PubSub. WithClient is required; the PubSub never
// closes that shared Redis client.
func NewPubSub[T any](opt ...Option) (*PubSub[T], error) {
	opts := newOptions(opt...)
	if err := opts.validate(); err != nil {
		return nil, err
	}
	return newPubSubWithOptions[T](opts), nil
}

func newPubSubWithOptions[T any](opts *options) *PubSub[T] {
	return &PubSub[T]{
		identifier:    opts.identifier,
		client:        opts.client,
		codec:         opts.codec,
		subscriptions: make(map[string][]*subscription[T]),
		done:          make(chan struct{}),
	}
}

// Identifier returns the task.Task identifier configured with WithIdentifier.
func (p *PubSub[T]) Identifier() string {
	return p.identifier
}

// Start blocks until Stop completes or ctx is cancelled. Subscribe and
// Broadcast are available before Start; Start is only the task lifecycle wait.
// A caller running Start outside task.Group must still call Stop for cleanup.
func (p *PubSub[T]) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-p.done:
		return nil
	default:
	}
	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Broadcast publishes to topic. Calls that begin after RequestStop return
// mq.ErrPubSubClosed even though the injected Redis client remains usable.
func (p *PubSub[T]) Broadcast(ctx context.Context, topic string, data T) error {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.RLock()
	closed := p.closed
	p.mu.RUnlock()
	if closed {
		return mq.ErrPubSubClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := p.codec.Marshal(data)
	if err != nil {
		return err
	}
	return p.client.Publish(ctx, topic, raw).Err()
}

// Subscribe establishes a Redis subscription and starts handler delivery. ctx
// controls both setup and the returned subscription's full lifetime. It waits
// for Redis to confirm the subscription, so a Broadcast issued after Subscribe
// returns reaches it. A nil ctx or handler is an error; after RequestStop or
// Stop it returns mq.ErrPubSubClosed. Messages that fail to decode are logged
// and skipped.
func (p *PubSub[T]) Subscribe(ctx context.Context, topic string, handler mq.Handler[T]) (mq.Subscription, error) {
	if ctx == nil {
		return nil, errors.New("redis mq: subscription context is required")
	}
	if handler == nil {
		return nil, errors.New("redis mq: subscription handler is required")
	}
	p.mu.RLock()
	closed := p.closed
	p.mu.RUnlock()
	if closed {
		return nil, mq.ErrPubSubClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	raw := p.client.Subscribe(ctx, topic)
	// go-redis bounds the confirmation read by ctx's deadline only, so a
	// cancelled ctx interrupts it by closing the connection under the read.
	stopClose := context.AfterFunc(ctx, func() { _ = raw.Close() })
	_, err := raw.Receive(ctx)
	if !stopClose() {
		_ = raw.Close()
		return nil, ctx.Err()
	}
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = raw.Close()
		return nil, err
	}

	subCtx, cancel := context.WithCancel(ctx)
	sub := &subscription[T]{
		topic:   topic,
		handler: handler,
		raw:     raw,
		ctx:     subCtx,
		cancel:  cancel,
		done:    make(chan struct{}),
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = sub.requestStop()
		return nil, mq.ErrPubSubClosed
	}
	p.subscriptions[topic] = append(p.subscriptions[topic], sub)
	p.handlers.Add(1)
	p.mu.Unlock()

	go p.run(sub)
	return sub, nil
}

func (p *PubSub[T]) run(sub *subscription[T]) {
	defer p.handlers.Done()
	defer close(sub.done)
	defer func() { _ = sub.requestStop() }()
	defer p.remove(sub)
	defer safe.Recover()

	messages := sub.raw.Channel(redis.WithChannelSendTimeout(channelSendTimeout))
	for {
		select {
		case <-sub.ctx.Done():
			return
		case msg, ok := <-messages:
			if !ok {
				return
			}
			if sub.ctx.Err() != nil {
				return
			}
			var data T
			if err := p.unmarshal(msg.Payload, &data); err != nil {
				log.Error("failed to unmarshal subscription message", log.Err(err), log.String("topic", sub.topic))
				continue
			}
			p.dispatch(sub.ctx, sub.topic, sub.handler, data)
		}
	}
}

func (p *PubSub[T]) unmarshal(payload string, out *T) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("panic in codec unmarshal: %v", recovered)
		}
	}()
	return p.codec.Unmarshal([]byte(payload), out)
}

func (p *PubSub[T]) dispatch(ctx context.Context, topic string, handler mq.Handler[T], data T) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Error("recovered from panic in subscription handler", log.Any("error", recovered), log.String("topic", topic))
		}
	}()
	if err := handler(ctx, data); err != nil {
		log.Error("subscription handler error", log.Err(err), log.String("topic", topic))
	}
}

func (p *PubSub[T]) remove(target *subscription[T]) {
	p.mu.Lock()
	subs := p.subscriptions[target.topic]
	for i, sub := range subs {
		if sub != target {
			continue
		}
		subs = slices.Delete(subs, i, i+1)
		if len(subs) == 0 {
			delete(p.subscriptions, target.topic)
		} else {
			p.subscriptions[target.topic] = subs
		}
		break
	}
	p.mu.Unlock()
}

// StopTopic requests cancellation of the topic's current subscriptions and
// returns a channel that closes after their handlers return. The subscriptions
// remain in the map until their consumer goroutine returns, so a repeated call,
// or one after RequestStop, still waits for the handlers that are running
// rather than reporting an empty topic. The channel is valid even when the
// error is non-nil.
func (p *PubSub[T]) StopTopic(topic string) (<-chan struct{}, error) {
	// Cloned because remove edits the registered slice in place.
	p.mu.RLock()
	subs := slices.Clone(p.subscriptions[topic])
	p.mu.RUnlock()

	var stopErr error
	for _, sub := range subs {
		stopErr = errors.Join(stopErr, sub.requestStop())
	}
	return subscriptionsDone(subs), stopErr
}

// RequestStop prevents new operations and requests cancellation of every
// current subscription. It does not wait for handlers and is safe to call from
// one. External lifecycle owners should call Stop.
func (p *PubSub[T]) RequestStop() error {
	p.stopOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		var subs []*subscription[T]
		for _, topicSubs := range p.subscriptions {
			subs = append(subs, topicSubs...)
		}
		// The entries are deliberately left in place rather than cleared: each
		// subscription's consumer goroutine removes its own entry when it returns,
		// and until then StopTopic can still resolve a topic-scoped completion
		// channel instead of falling back to whole-instance quiescence.
		p.mu.Unlock()

		for _, sub := range subs {
			p.stopErr = errors.Join(p.stopErr, sub.requestStop())
		}
		go func() {
			p.handlers.Wait()
			close(p.done)
		}()
	})
	return p.stopErr
}

// Done closes after RequestStop and after every subscription handler has
// returned.
func (p *PubSub[T]) Done() <-chan struct{} {
	return p.done
}

// Stop implements task.Task. It requests shutdown and waits for quiescence or
// ctx cancellation. A handler must call RequestStop instead of waiting on
// itself through Stop.
func (p *PubSub[T]) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	stopErr := p.RequestStop()
	select {
	case <-p.done:
		return stopErr
	default:
	}
	select {
	case <-p.done:
		return stopErr
	case <-ctx.Done():
		if stopErr != nil {
			return fmt.Errorf("redis mq: stop: %w", errors.Join(stopErr, ctx.Err()))
		}
		return fmt.Errorf("redis mq: stop: %w", ctx.Err())
	}
}

func subscriptionsDone[T any](subs []*subscription[T]) <-chan struct{} {
	switch len(subs) {
	case 0:
		return closedChan
	case 1:
		return subs[0].done
	}
	done := make(chan struct{})
	go func() {
		for _, sub := range subs {
			<-sub.done
		}
		close(done)
	}()
	return done
}
