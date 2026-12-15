package maintenance

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"runtime/debug"
	"sync"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/db"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
)

const maxAsyncTaskAttempts = 50

var (
	errHandlerCrashed = errors.New("async task handler crashed")
	errUnknownHandler = errors.New("handler is not register for the task")
)

type asyncTaskRegistration struct {
	fn          db.AsyncTaskHandler
	maxAttempts int32
}

// AsyncTaskJob is more of a dead-letter-queue rather than of a "real" processing
// because we should be processing tasks almost immediately
type AsyncTasksJob struct {
	mux          sync.Mutex
	handlers     map[string]asyncTaskRegistration
	BusinessDB   db.Implementor
	Count        int
	PastInterval time.Duration
	Semaphore    chan struct{}
}

func NewAsyncTasksJob(store db.Implementor) *AsyncTasksJob {
	return &AsyncTasksJob{
		handlers:     make(map[string]asyncTaskRegistration),
		BusinessDB:   store,
		Count:        5,
		PastInterval: 24 * time.Hour,
		Semaphore:    make(chan struct{}, 10), // we allow 10 "immediate" background jobs
	}
}

type AsyncTasksParams struct {
	Count        int           `json:"count"`
	PastInterval time.Duration `json:"past_interval"`
	MaxAttempts  *int32        `json:"max_attempts,omitempty"` // Optional cap for this run.
}

var _ common.PeriodicJob = (*AsyncTasksJob)(nil)
var _ db.AsyncTasks = (*AsyncTasksJob)(nil)

func (j *AsyncTasksJob) Timeout() time.Duration {
	return j.Interval()
}

func (j *AsyncTasksJob) Trigger() <-chan struct{} { return nil }

func (j *AsyncTasksJob) Register(handler string, fn db.AsyncTaskHandler, maxAttempts int32) bool {
	if maxAttempts <= 0 {
		return false
	}

	j.mux.Lock()
	defer j.mux.Unlock()

	if _, ok := j.handlers[handler]; ok {
		return false
	}

	j.handlers[handler] = asyncTaskRegistration{
		fn:          fn,
		maxAttempts: min(maxAttempts, maxAsyncTaskAttempts),
	}
	return true
}

func (j *AsyncTasksJob) Deregister(handler string) {
	j.mux.Lock()
	defer j.mux.Unlock()

	delete(j.handlers, handler)
}

func (j *AsyncTasksJob) Interval() time.Duration {
	return 5 * time.Minute
}

func (j *AsyncTasksJob) Jitter() time.Duration {
	return 1 * time.Minute
}
func (j *AsyncTasksJob) Name() string {
	return "async_tasks_job"
}

func (j *AsyncTasksJob) NewParams() any {
	return &AsyncTasksParams{
		Count:        j.Count,
		PastInterval: j.PastInterval,
	}
}

func (j *AsyncTasksJob) RunOnce(ctx context.Context, params any) error {
	p, ok := params.(*AsyncTasksParams)
	if !ok || (p == nil) {
		slog.ErrorContext(ctx, "Job parameter has incorrect type", "params", params, "job", j.Name())
		p = j.NewParams().(*AsyncTasksParams)
	}

	// we want this context to be cancelled for other potential instance of the job to acquire the lock (before the DB query)
	handlerCtx, cancel := context.WithTimeout(ctx, j.Interval())
	defer cancel()

	attemptCap := int32(math.MaxInt32)
	if p.MaxAttempts != nil {
		attemptCap = *p.MaxAttempts
	}
	tasks, err := j.BusinessDB.Impl().RetrievePendingAsyncTasks(ctx, p.Count, time.Now().UTC().Add(-p.PastInterval), j.handlerLimits(attemptCap))
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve pending tasks", common.ErrAttr(err))
		return err
	}

	for _, task := range tasks {
		if err := j.doExecute(handlerCtx, &task.AsyncTask, attemptCap); err != nil {
			slog.ErrorContext(ctx, "Failed to execute task handler", "handler", task.AsyncTask.Handler, "taskID", db.UUIDToString(task.AsyncTask.ID), common.ErrAttr(err))
		}
	}

	return nil
}

func (j *AsyncTasksJob) handlerLimits(attemptCap int32) map[string]int32 {
	j.mux.Lock()
	defer j.mux.Unlock()

	limits := make(map[string]int32, len(j.handlers))
	for id, handler := range j.handlers {
		limits[id] = min(handler.maxAttempts, attemptCap)
	}
	return limits
}

func (j *AsyncTasksJob) getHandlerSafe(id string) (asyncTaskRegistration, bool) {
	j.mux.Lock()
	defer j.mux.Unlock()

	handler, ok := j.handlers[id]
	return handler, ok
}

func (j *AsyncTasksJob) Execute(ctx context.Context, task *dbgen.AsyncTask) error {
	select {
	case j.Semaphore <- struct{}{}:
		// release semaphore on exit
		defer func() { <-j.Semaphore }()
	default:
		// We strictly DO NOT want to wait. We skip this execution.
		// Returning nil means "no error", as the task remains in DB
		slog.InfoContext(ctx, "Skipping premature execution: concurrency limit reached", "taskID", db.UUIDToString(task.ID))
		return nil
	}

	return j.doExecute(ctx, task, math.MaxInt32)
}

func (j *AsyncTasksJob) doExecute(ctx context.Context, task *dbgen.AsyncTask, attemptCap int32) error {
	if handler, ok := j.getHandlerSafe(task.Handler); ok {
		// Enforce the attempt limit atomically across immediate and periodic executions.
		claimed, err := j.BusinessDB.Impl().ClaimAsyncTask(ctx, task.ID, min(handler.maxAttempts, attemptCap))
		if err != nil {
			slog.ErrorContext(ctx, "Failed to claim async task", "taskID", db.UUIDToString(task.ID), common.ErrAttr(err))
			return err
		}
		if !claimed {
			// Another runner already claimed or completed this task, or it has
			// exhausted its attempts. Skip the handler to avoid duplicate
			// execution and duplicate side effects.
			slog.InfoContext(ctx, "Skipping async task: already claimed or completed", "taskID", db.UUIDToString(task.ID), "handler", task.Handler, "attempts", task.ProcessingAttempts)
			return nil
		}

		output, err := executeHandlerSafe(ctx, handler.fn, task)
		var processedAt time.Time
		if err == nil {
			processedAt = time.Now().UTC()
		}
		// UpdateAsyncTask is guarded by processed_at IS NULL, so a late write
		// from a stale run cannot clobber a task that another runner already
		// completed. The processing_attempts increment was performed by the
		// claim above; this update only records the result.
		if updateErr := j.BusinessDB.Impl().UpdateAsyncTask(ctx, task.ID, output, processedAt); updateErr != nil {
			slog.ErrorContext(ctx, "Failed to update async task", "taskID", db.UUIDToString(task.ID), common.ErrAttr(updateErr))
		}

		return err
	}

	return errUnknownHandler
}

func executeHandlerSafe(ctx context.Context, handler db.AsyncTaskHandler, task *dbgen.AsyncTask) (output []byte, err error) {
	defer func() {
		if rvr := recover(); rvr != nil {
			slog.ErrorContext(ctx, "Async task handler crashed", "handler", task.Handler, "panic", rvr, "stack", string(debug.Stack()))
			output = nil
			err = errHandlerCrashed
		}
	}()

	return handler(ctx, task)
}
