package db

import (
	"context"

	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
)

// DefaultAsyncTaskMaxAttempts includes the immediate execution attempt.
const DefaultAsyncTaskMaxAttempts int32 = 2

type AsyncTaskHandler = func(ctx context.Context, task *dbgen.AsyncTask) ([]byte, error)

type AsyncTasks interface {
	// Register sets a positive total attempt limit, including immediate execution.
	// Limits above the supported maximum are capped.
	Register(handler string, fn AsyncTaskHandler, maxAttempts int32) bool
	Execute(ctx context.Context, task *dbgen.AsyncTask) error
}
