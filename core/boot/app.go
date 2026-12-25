package boot

import (
	"context"
	"errors"

	"github.com/go-sphere/sphere/core/task"
)

// Application is the set of tasks that Run drives. It is a thin wrapper around
// task.Group: Start and Stop forward to the group, so an Application is
// single-use like its group. Create it with NewApplication,
// NewStagedApplication, or NewApplicationFromGroup; the zero value is not
// usable.
type Application struct {
	group *task.Group
}

// NewApplication groups the given tasks with task.NewGroup (concurrent start
// and stop). For ordered drain use NewStagedApplication. Close injector-owned
// clients (sql.DB, Redis) in after-stop hooks or the injector cleanup after
// Run returns — not as a sibling Task of the HTTP server.
func NewApplication(tasks ...task.Task) *Application {
	return &Application{
		group: task.NewGroup(tasks...),
	}
}

// NewApplicationFromGroup uses g as the application's group without wrapping
// it in another NewGroup. Use this (or NewStagedApplication) when g already
// has stages or Group options. A nil g is replaced by an empty group.
// The Application takes over g: do not Start or Stop g directly afterwards.
func NewApplicationFromGroup(g *task.Group) *Application {
	if g == nil {
		g = task.NewGroup()
	}
	return &Application{group: g}
}

// NewStagedApplication groups the tasks into stages with task.NewStagedGroup.
// Stages start in order, each once every Start of the previous one has returned,
// and stop in reverse order, each once the one after it is done. Put tasks whose
// Start blocks, such as servers and consumers, in the last stage: in an earlier
// one they keep the later stages from starting, which is logged as a warning.
func NewStagedApplication(stages ...[]task.Task) *Application {
	return NewApplicationFromGroup(task.NewStagedGroup(stages...))
}

// Identifier returns the fixed string "application".
func (a *Application) Identifier() string {
	return "application"
}

// Start runs the tasks and returns as task.Group's Start does: when one fails,
// when all have returned, or after Stop. It stops nothing itself. Run calls Start
// and Stop; only call them directly to drive an Application without Run.
func (a *Application) Start(ctx context.Context) error {
	if a == nil || a.group == nil {
		return errors.New("boot: application has nil group")
	}
	return a.group.Start(ctx)
}

// Stop stops the tasks within ctx, as task.Group's Stop does.
func (a *Application) Stop(ctx context.Context) error {
	if a == nil || a.group == nil {
		return nil
	}
	return a.group.Stop(ctx)
}
