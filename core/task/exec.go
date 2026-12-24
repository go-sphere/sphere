package task

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-sphere/sphere/core/safe"
)

type taskPanicError struct {
	name  string
	value any
}

func (e *taskPanicError) Error() string {
	return fmt.Sprintf("%s panic: %v", e.name, e.value)
}

func (e *taskPanicError) Unwrap() error {
	err, _ := e.value.(error)
	return err
}

func isTaskPanic(err error) bool {
	_, ok := errors.AsType[*taskPanicError](err)
	return ok
}

// guard calls fn, a task's Start or Stop, and prefixes its error with id. A
// panic becomes an error.
func guard(ctx context.Context, id string, fn func(context.Context) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			safe.LogRecovered(id, r)
			err = &taskPanicError{name: id, value: r}
		}
	}()
	if err := fn(ctx); err != nil {
		return fmt.Errorf("%s: %w", id, err)
	}
	return nil
}
