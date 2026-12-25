package boot_test

import (
	"context"
	"time"

	"github.com/go-sphere/sphere/core/boot"
	"github.com/go-sphere/sphere/core/task"
	"github.com/go-sphere/sphere/infra/redis"
)

// ExampleAddBeforeStart_readinessProbe shows how to fail fast when a critical
// backend is unreachable at startup.
//
// Constructors such as redis.NewClient build
// their clients lazily and deliberately do NOT probe the backend at construction
// time, so a bad host does not block or panic inside New. When you want an eager
// readiness check, opt into one as a before-start hook. Use a bounded context so a
// hung dial cannot stall boot indefinitely; returning an error aborts startup.
func ExampleAddBeforeStart_readinessProbe() {
	client, err := redis.NewClient(redis.Config{URL: "redis://localhost:6379/0"})
	if err != nil {
		panic(err)
	}

	options := []boot.Option{
		boot.AddBeforeStart(func(ctx context.Context) error {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			return client.Ping(ctx).Err()
		}),
	}

	// Pass the options through to boot.Run(conf, builder, options...).
	_ = options
}

// One-shot recipe: the job runs, Run stops it and returns.
func ExampleRun_oneShot() {
	type conf struct{}
	_ = boot.Run(&conf{}, func(*conf) (*boot.Application, error) {
		job := task.NewFunc("migrate", func(context.Context) error {
			return nil
		}, nil)
		return boot.NewApplication(job), nil
	})
}

// HTTP and companions start concurrently. Close injector-owned clients after
// the tasks have stopped, not as a sibling Task of the server.
func ExampleRun_httpAndInfra() {
	httpSrv := task.NewFunc("http", nil, nil)
	consumer := task.NewFunc("mq", nil, nil)
	_ = boot.NewApplication(httpSrv, consumer)
}

// Silk injectors often return (*App, cleanup, error). Run's builder cannot
// take the cleanup, so call it after Run returns, when the tasks have stopped.
func ExampleRun_wireCleanup() {
	type conf struct{}
	app, cleanup, err := initializeExampleApp()
	if err != nil {
		return
	}
	defer cleanup()
	_ = boot.Run(&conf{}, func(*conf) (*boot.Application, error) {
		return app, nil
	})
}

// Ordered drain: last stage (HTTP) stops before the previous stage.
func ExampleRun_staged() {
	closer := task.NewFunc("cache-trim", func(context.Context) error {
		return nil
	}, nil)
	httpSrv := task.NewFunc("http", nil, nil)

	_ = boot.NewStagedApplication(
		[]task.Task{closer},
		[]task.Task{httpSrv},
	)
}

func ExampleNewApplicationFromGroup() {
	migrate := task.NewFunc("migrate", nil, nil)
	httpSrv := task.NewFunc("http", nil, nil)
	group := task.NewStagedGroupWithOptions(
		[][]task.Task{{migrate}, {httpSrv}},
		task.WithStartTimeout(time.Minute),
	)
	_ = boot.NewApplicationFromGroup(group)
}

func initializeExampleApp() (*boot.Application, func(), error) {
	return boot.NewApplication(), func() {}, nil
}
