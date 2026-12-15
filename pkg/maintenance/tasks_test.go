package maintenance

import (
	"context"
	"testing"

	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
)

func TestAsyncTaskRegistrationCapsAttempts(t *testing.T) {
	job := NewAsyncTasksJob(nil)
	handler := func(context.Context, *dbgen.AsyncTask) ([]byte, error) {
		return nil, nil
	}
	if !job.Register("capped", handler, 51) {
		t.Fatal("expected registration to accept an attempt limit above the cap")
	}

	if got := job.handlerLimits(51)["capped"]; got != 50 {
		t.Errorf("registered attempt limit = %d, want 50", got)
	}
}
