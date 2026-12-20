package maintenance

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/difficulty"
)

type FingerprintWarmupJob struct {
	Levels *difficulty.Levels
	Now    func() time.Time

	lastAttempt atomic.Pointer[time.Time]
}

var _ common.PeriodicJob = (*FingerprintWarmupJob)(nil)

func (*FingerprintWarmupJob) Name() string            { return "fingerprint-warmup" }
func (*FingerprintWarmupJob) Interval() time.Duration { return 30 * time.Minute }
func (*FingerprintWarmupJob) Jitter() time.Duration   { return 10 * time.Minute }
func (*FingerprintWarmupJob) Timeout() time.Duration  { return 30 * time.Second }
func (*FingerprintWarmupJob) NewParams() any          { return struct{}{} }

func (j *FingerprintWarmupJob) now() time.Time {
	if j.Now != nil {
		return j.Now()
	}
	return time.Now()
}

func (*FingerprintWarmupJob) Trigger() <-chan struct{} {
	// RunPeriodicJob subscribes once, so seed the empty cache immediately on startup
	start := make(chan struct{}, 1)
	start <- struct{}{}
	return start
}

func (j *FingerprintWarmupJob) RunOnce(ctx context.Context, _ any) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	// The scheduler already adds jitter. HTTP launches bypass its timer, so let the full jitter window pass
	// before a manual run can take over. Reserve the interval before querying so failures also limit retries.
	delay := j.Interval()
	if manual, _ := ctx.Value(manualPeriodicRunContextKey{}).(bool); manual {
		delay += j.Jitter()
	}
	now := j.now()
	last := j.lastAttempt.Load()
	if last != nil && now.Sub(*last) < delay {
		return nil
	}
	if !j.lastAttempt.CompareAndSwap(last, &now) {
		return nil
	}

	count, err := j.Levels.UpdateFingerprints(ctx, now)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to refresh fingerprint snapshot", common.ErrAttr(err))
		return err
	}
	slog.DebugContext(ctx, "Finished fingerprint warmup", "profiles_loaded", count)
	return nil
}
