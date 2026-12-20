package maintenance

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/difficulty"
	"github.com/justinas/alice"
)

type warmupStore struct {
	common.TimeSeriesStore
	queries atomic.Int32
	release chan struct{}
	err     error
}

func (s *warmupStore) RetrieveFingerprintStats(ctx context.Context, _ time.Time, _ common.FingerprintQueryParams) (map[uint64]common.FingerprintStats, error) {
	if s.queries.Add(1) == 1 {
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, s.err
}

func TestFingerprintWarmupSchedule(t *testing.T) {
	// Keep the unrelated bucket cache timers outside the simulated clock
	store := &warmupStore{}
	job := &FingerprintWarmupJob{Levels: difficulty.NewLevels(store, 1, time.Minute)}
	if job.Interval() != 30*time.Minute || job.Jitter() != 10*time.Minute {
		t.Fatalf("unexpected interval %v or jitter %v", job.Interval(), job.Jitter())
	}
	synctest.Test(t, func(t *testing.T) {
		store.release = make(chan struct{})
		var workers sync.WaitGroup
		manager := NewJobs(nil, 1, &workers)
		defer workers.Wait()
		defer manager.Stop()
		manager.Add(job)
		mux := http.NewServeMux()
		manager.Setup(mux, alice.New(common.APIKeyMiddleware("test")))
		check := func(want int32) {
			t.Helper()
			synctest.Wait()
			if got := store.queries.Load(); got != want {
				t.Errorf("at %v: got %d queries, want %d", time.Now(), got, want)
			}
		}
		manual := func() {
			t.Helper()
			req := httptest.NewRequest(http.MethodPost, "/maintenance/periodic/"+job.Name(), nil)
			req.Header.Set(common.HeaderAPIKey, "test")
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatal(w.Code)
			}
			time.Sleep(time.Second) // HTTP maintenance launches have an initial pause
			check(1)
		}
		start := time.Now()
		manager.RunAll()
		check(1)
		manual() // While the startup query is blocked
		close(store.release)
		synctest.Wait()
		published := time.Now()
		manual() // After publication, during the same cooldown
		time.Sleep(time.Until(start.Add(job.Interval())) - time.Nanosecond)
		check(1)
		if err := job.RunOnce(t.Context(), job.NewParams()); err != nil {
			t.Fatal(err)
		}
		check(1)
		time.Sleep(time.Until(published.Add(job.Interval() + job.Jitter())))
		check(2)
	})
}

func TestFingerprintWarmupRetry(t *testing.T) {
	now := time.Now()
	store := &warmupStore{
		release: make(chan struct{}),
		err:     context.DeadlineExceeded,
	}
	close(store.release)
	job := &FingerprintWarmupJob{
		Levels: difficulty.NewLevels(store, 1, time.Minute),
		Now:    func() time.Time { return now },
	}
	if err := job.RunOnce(t.Context(), nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("failed refresh returned %v", err)
	}
	store.err = nil
	now = now.Add(time.Minute)
	if err := job.RunOnce(t.Context(), nil); err != nil || store.queries.Load() != 1 {
		t.Fatalf("immediate retry after failure: %d attempts, %v", store.queries.Load(), err)
	}
	now = now.Add(30 * time.Minute)
	if err := job.RunOnce(withManualPeriodicRun(t.Context()), nil); err != nil || store.queries.Load() != 1 {
		t.Fatalf("manual run preempted the scheduler during jitter: %d attempts, %v", store.queries.Load(), err)
	}
	now = now.Add(10 * time.Minute)
	if err := job.RunOnce(withManualPeriodicRun(t.Context()), nil); err != nil || store.queries.Load() != 2 {
		t.Fatalf("retry after cooldown: %d attempts, %v", store.queries.Load(), err)
	}
}
