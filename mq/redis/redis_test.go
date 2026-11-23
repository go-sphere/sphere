package redis

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sphere/confstore/codec"
	"github.com/go-sphere/sphere/core/task"
	"github.com/go-sphere/sphere/core/task/tasktest"
	"github.com/go-sphere/sphere/internal/redistest"
	"github.com/go-sphere/sphere/mq"
	"github.com/redis/go-redis/v9"
)

func TestOptionsValidationAndNilOption(t *testing.T) {
	client := redistest.NewTestRedisClient(t)

	if _, err := NewQueue[int](); err == nil {
		t.Fatal("NewQueue without client succeeded, want error")
	}
	if _, err := NewPubSub[int](WithClient(client), WithCodec(nil)); err == nil {
		t.Fatal("NewPubSub with nil codec succeeded, want error")
	}
	if _, err := NewMessageQueue[int](WithClient(client), nil, WithIdentifier("custom-mq")); err != nil {
		t.Fatalf("NewMessageQueue with valid options failed: %v", err)
	}
	mqInst, err := NewMessageQueue[int](WithClient(client), WithIdentifier("custom-mq"), WithIdentifier(""))
	if err != nil {
		t.Fatalf("NewMessageQueue: %v", err)
	}
	if got := mqInst.Identifier(); got != "custom-mq" {
		t.Fatalf("Identifier() = %q, want custom-mq", got)
	}
}

func TestDecodeErrorMethods(t *testing.T) {
	inner := errors.New("bad json")
	err := &DecodeError{
		Topic: "orders",
		Raw:   []byte("{"),
		Err:   inner,
	}
	if !errors.Is(err, inner) {
		t.Fatalf("errors.Is(DecodeError, inner) = false")
	}
	if !strings.Contains(err.Error(), "orders") {
		t.Fatalf("DecodeError.Error() = %q, want topic name", err.Error())
	}
}

func TestQueuePublishCanceledContextSkipsMarshal(t *testing.T) {
	client := redistest.NewTestRedisClient(t)
	marshals := 0
	spyCodec := codec.NewCodec(
		func(any) ([]byte, error) {
			marshals++
			return []byte("1"), nil
		},
		func([]byte, any) error { return nil },
	)
	q, err := NewQueue[int](WithClient(client), WithCodec(spyCodec))
	if err != nil {
		t.Fatalf("NewQueue: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := q.Publish(ctx, "t", 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("Publish(canceled) = %v, want context.Canceled", err)
	}
	if marshals != 0 {
		t.Fatalf("marshal calls = %d, want 0", marshals)
	}
}

func TestPubSubSubscriptionStopWaitsAndCloseLeavesClientOpen(t *testing.T) {
	client := redistest.NewTestRedisClient(t)
	ps, err := NewPubSub[int](WithClient(client))
	if err != nil {
		t.Fatalf("NewPubSub: %v", err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	once := sync.OnceFunc(func() { close(entered) })
	sub, err := ps.Subscribe(t.Context(), "topic", func(context.Context, int) error {
		once()
		<-release
		return nil
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if err := ps.Broadcast(t.Context(), "topic", 1); err != nil {
		t.Fatalf("Broadcast: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not enter")
	}

	if err := sub.Stop(); err != nil {
		t.Fatalf("sub.Stop(): %v", err)
	}
	done, err := ps.StopTopic("topic")
	if err != nil {
		t.Fatalf("StopTopic(): %v", err)
	}
	select {
	case <-done:
		t.Fatal("StopTopic closed done before stopped subscription handler finished")
	case <-time.After(50 * time.Millisecond):
	}
	releaseOnce()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("StopTopic did not close after handler finished")
	}

	if err := ps.Stop(t.Context()); err != nil {
		t.Fatalf("ps.Stop: %v", err)
	}
	if err := ps.Broadcast(t.Context(), "topic", 2); !errors.Is(err, mq.ErrPubSubClosed) {
		t.Fatalf("Broadcast after Stop = %v, want mq.ErrPubSubClosed", err)
	}
	if err := client.Ping(t.Context()).Err(); err != nil {
		t.Fatalf("injected redis client closed unexpectedly: %v", err)
	}
}

func TestQueueDecodeErrorOnConsumeAndTryConsume(t *testing.T) {
	ctx := t.Context()
	client := redistest.NewTestRedisClient(t)
	q, err := NewQueue[int](WithClient(client))
	if err != nil {
		t.Fatalf("NewQueue: %v", err)
	}

	badPayload := []byte("not-an-int")
	if err := client.RPush(ctx, "decode-try", badPayload).Err(); err != nil {
		t.Fatalf("RPush: %v", err)
	}
	_, found, err := q.TryConsume(ctx, "decode-try")
	var decErr *DecodeError
	if !errors.As(err, &decErr) || !found || !bytes.Equal(decErr.Raw, badPayload) {
		t.Fatalf("TryConsume undecodable = (found=%v, err=%v), want found=true & *DecodeError", found, err)
	}

	if err := client.RPush(ctx, "decode-consume", badPayload).Err(); err != nil {
		t.Fatalf("RPush consume: %v", err)
	}
	_, err = q.Consume(ctx, "decode-consume")
	decErr = nil
	if !errors.As(err, &decErr) || !bytes.Equal(decErr.Raw, badPayload) {
		t.Fatalf("Consume undecodable = %v, want *DecodeError with raw payload", err)
	}
}

func TestPubSubCustomCodecPanicRecoveryAndMessageQueueLifecycle(t *testing.T) {
	client := redistest.NewTestRedisClient(t)
	panickingCodec := codec.NewCodec(
		codec.JsonCodec().Marshal,
		func(data []byte, v any) error {
			if string(data) == `"boom"` {
				panic("codec boom")
			}
			return codec.JsonCodec().Unmarshal(data, v)
		},
	)
	ps, err := NewPubSub[string](WithClient(client), WithCodec(panickingCodec))
	if err != nil {
		t.Fatalf("NewPubSub: %v", err)
	}
	t.Cleanup(func() { _ = ps.Stop(context.Background()) })

	received := make(chan string, 1)
	if _, err := ps.Subscribe(t.Context(), "codec-panic", func(_ context.Context, msg string) error {
		received <- msg
		return nil
	}); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if err := ps.Broadcast(t.Context(), "codec-panic", "boom"); err != nil {
		t.Fatalf("Broadcast boom: %v", err)
	}
	if err := ps.Broadcast(t.Context(), "codec-panic", "ok"); err != nil {
		t.Fatalf("Broadcast ok: %v", err)
	}
	select {
	case got := <-received:
		if got != "ok" {
			t.Fatalf("received %q, want ok", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("subscription did not stay alive after codec panic")
	}

	tasktest.AssertLifecycleContract(t, func() task.Task {
		mqInst, err := NewMessageQueue[int](WithClient(client))
		if err != nil {
			t.Fatalf("NewMessageQueue: %v", err)
		}
		return mqInst
	})
}

// stallSubscribeProxy forwards to backend, but holds back everything the
// server sends on a connection once the client has written SUBSCRIBE on it.
// held is closed when the first reply is being held; the replies are dropped
// when the test ends.
func stallSubscribeProxy(t *testing.T, backend string) (addr string, held <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	heldCh := make(chan struct{})
	markHeld := sync.OnceFunc(func() { close(heldCh) })
	release := make(chan struct{})
	t.Cleanup(func() {
		close(release)
		_ = ln.Close()
	})
	go func() {
		for {
			front, err := ln.Accept()
			if err != nil {
				return
			}
			back, err := net.Dial("tcp", backend)
			if err != nil {
				_ = front.Close()
				continue
			}
			stall := make(chan struct{})
			go func() { // client to server
				defer func() { _ = back.Close() }()
				buf := make([]byte, 4096)
				stalled := false
				for {
					n, err := front.Read(buf)
					if n > 0 {
						if !stalled && bytes.Contains(bytes.ToLower(buf[:n]), []byte("subscribe")) {
							stalled = true
							close(stall)
						}
						if _, werr := back.Write(buf[:n]); werr != nil {
							return
						}
					}
					if err != nil {
						return
					}
				}
			}()
			go func() { // server to client
				defer func() { _ = front.Close() }()
				buf := make([]byte, 4096)
				for {
					n, err := back.Read(buf)
					if n > 0 {
						select {
						case <-stall:
							markHeld()
							<-release
							return
						default:
						}
						if _, werr := front.Write(buf[:n]); werr != nil {
							return
						}
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	return ln.Addr().String(), heldCh
}

// TestSubscribeHonoursCancelWhileConfirmationStalls pins that cancelling ctx
// interrupts Subscribe while it waits for Redis to confirm the subscription.
// go-redis bounds that read by a ctx deadline only, so a cancel-only ctx used
// to leave Subscribe blocked for as long as the server stayed silent, out of
// reach of RequestStop as well because nothing was registered yet.
func TestSubscribeHonoursCancelWhileConfirmationStalls(t *testing.T) {
	backend := redistest.NewTestRedisClient(t).Options().Addr
	addr, held := stallSubscribeProxy(t, backend)
	client := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = client.Close() })

	ps, err := NewPubSub[int](WithClient(client))
	if err != nil {
		t.Fatalf("NewPubSub: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := ps.Subscribe(ctx, "topic", func(context.Context, int) error { return nil })
		result <- err
	}()

	select {
	case <-held:
	case err := <-result:
		t.Fatalf("Subscribe returned %v before its confirmation was held back", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the proxy never saw a SUBSCRIBE reply to hold")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Subscribe = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Subscribe stayed blocked after its ctx was cancelled")
	}
}
