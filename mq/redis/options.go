package redis

import (
	"errors"

	"github.com/go-sphere/confstore/codec"
	"github.com/redis/go-redis/v9"
)

// options holds configuration parameters for Redis-based message queue implementations.
type options struct {
	client     *redis.Client
	codec      codec.Codec
	identifier string
}

func newOptions(opt ...Option) *options {
	opts := &options{
		codec:      codec.JsonCodec(),
		identifier: "redis-pubsub",
	}
	for _, o := range opt {
		if o != nil {
			o(opts)
		}
	}
	return opts
}

// Option defines a function type for configuring Redis message queue options.
type Option func(*options)

// WithIdentifier sets the task.Task identifier used by PubSub and
// MessageQueue. The default is "redis-pubsub"; empty identifiers are ignored.
func WithIdentifier(identifier string) Option {
	return func(o *options) {
		if identifier != "" {
			o.identifier = identifier
		}
	}
}

// WithClient sets the Redis client instance to be used for message queue operations.
// This option is required and must be provided when creating Redis-based message queues.
func WithClient(client *redis.Client) Option {
	return func(o *options) {
		o.client = client
	}
}

// WithCodec sets the codec used for message serialization and deserialization.
// If not specified, JSON codec is used by default.
func WithCodec(codec codec.Codec) Option {
	return func(o *options) {
		o.codec = codec
	}
}

func (o *options) validate() error {
	if o.client == nil {
		return errors.New("redis mq: redis client is required")
	}
	if o.codec == nil {
		return errors.New("redis mq: codec is required")
	}
	return nil
}
