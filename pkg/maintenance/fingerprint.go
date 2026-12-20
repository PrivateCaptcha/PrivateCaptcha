package maintenance

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/db"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/difficulty"
)

type FingerprintWarmupJob struct {
	Levels *difficulty.Levels
	Count  int

	lastAttempt atomic.Pointer[time.Time]
}

type FingerprintWarmupParams struct {
	Count int       `json:"count"`
	Now   time.Time `json:"-"`
}

var _ common.PeriodicJob = (*FingerprintWarmupJob)(nil)

func (*FingerprintWarmupJob) Name() string            { return "fingerprint_warmup_job" }
func (*FingerprintWarmupJob) Interval() time.Duration { return 30 * time.Minute }
func (*FingerprintWarmupJob) Jitter() time.Duration   { return 10 * time.Minute }
func (*FingerprintWarmupJob) Timeout() time.Duration  { return 30 * time.Second }

func (j *FingerprintWarmupJob) NewParams() any {
	count := j.Count
	if count == 0 {
		count = difficulty.MaxFingerprintSnapshotSize
	}
	return &FingerprintWarmupParams{Count: count}
}

func (*FingerprintWarmupJob) Trigger() <-chan struct{} {
	// RunPeriodicJob subscribes once, so seed the empty cache immediately on startup
	start := make(chan struct{}, 1)
	start <- struct{}{}
	return start
}

func (j *FingerprintWarmupJob) RunOnce(ctx context.Context, params any) error {
	if err := ctx.Err(); err != nil {
		slog.ErrorContext(ctx, "Cannot start fingerprint warmup", common.ErrAttr(err))
		return err
	}
	p, ok := params.(*FingerprintWarmupParams)
	if !ok || p == nil {
		slog.ErrorContext(ctx, "Job parameter has incorrect type", "params", params, "job", j.Name())
		p = j.NewParams().(*FingerprintWarmupParams)
	}
	if p.Count <= 0 || p.Count > difficulty.MaxFingerprintSnapshotSize {
		slog.ErrorContext(ctx, "Invalid fingerprint warmup count", "count", p.Count, common.ErrAttr(db.ErrInvalidInput))
		return db.ErrInvalidInput
	}

	// The scheduler already adds jitter. HTTP launches bypass its timer, so let the full jitter window pass
	// before a manual run can take over. Reserve the interval before querying so failures also limit retries.
	delay := j.Interval()
	if manual, _ := ctx.Value(manualPeriodicRunContextKey{}).(bool); manual {
		delay += j.Jitter()
	}
	now := p.Now
	if now.IsZero() {
		now = time.Now()
	}
	last := j.lastAttempt.Load()
	if last != nil && now.Sub(*last) < delay {
		return nil
	}
	if !j.lastAttempt.CompareAndSwap(last, &now) {
		return nil
	}

	count, err := j.Levels.UpdateFingerprints(ctx, now, p.Count)
	if err != nil {
		return err
	}
	slog.DebugContext(ctx, "Finished fingerprint warmup", "profiles_loaded", count)
	return nil
}
