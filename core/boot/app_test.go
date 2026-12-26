package boot

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestApplicationStartPreservesUnexpectedWrappedCancellation(t *testing.T) {
	taskErr := errors.New("task failed")
	task := &mockTask{
		identifier: "wrapped-cancellation",
		startFunc: func(context.Context) error {
			return fmt.Errorf("%w before shutdown: %w", taskErr, context.Canceled)
		},
	}

	err := NewApplication(task).Start(context.Background())
	if err == nil {
		t.Fatal("expected wrapped cancellation to be returned")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want wrapped context.Canceled", err)
	}
	if !errors.Is(err, taskErr) {
		t.Fatalf("error = %v, want wrapped task failure %v", err, taskErr)
	}
}

func TestApplicationNilGuards(t *testing.T) {
	var nilApp *Application
	if err := nilApp.Start(context.Background()); err == nil {
		t.Fatal("nil Application.Start = nil, want error")
	}
	if err := nilApp.Stop(context.Background()); err != nil {
		t.Fatalf("nil Application.Stop = %v, want nil", err)
	}

	empty := &Application{}
	if err := empty.Start(context.Background()); err == nil {
		t.Fatal("zero Application.Start = nil, want error")
	}
	if err := empty.Stop(context.Background()); err != nil {
		t.Fatalf("zero Application.Stop = %v, want nil", err)
	}
}

func TestNewApplicationFromNilGroupIsEmpty(t *testing.T) {
	app := NewApplicationFromGroup(nil)
	if err := errors.Join(app.Start(t.Context()), app.Stop(t.Context())); err != nil {
		t.Errorf("err = %v, want nil", err)
	}
}
