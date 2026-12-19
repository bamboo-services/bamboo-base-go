package scheduler

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bamboo-services/bamboo-base-go/application/v2"
	"github.com/bamboo-services/bamboo-base-go/foundation/v2/apperr"
)

type funcComponent struct {
	runFn func(ctx context.Context) *apperr.Error
}

func (c *funcComponent) Start(_ context.Context) *apperr.Error { return nil }
func (c *funcComponent) Stop(_ context.Context) *apperr.Error  { return nil }
func (c *funcComponent) Run(ctx context.Context) *apperr.Error {
	if c.runFn != nil {
		return c.runFn(ctx)
	}
	return nil
}

func TestIntegration_ApplicationEndToEndMemoryMode(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	clk := newFakeClock(t0)

	app := application.New(
		application.WithGraceTimeout(1*time.Second),
		application.WithCleanupTimeout(1*time.Second),
		application.WithShutdownTimeout(3*time.Second),
	)

	var (
		okMu        sync.Mutex
		okFires     []Fire
		okDone      = make(chan Fire, 4)
		failDone    = make(chan struct{}, 2)
		timeoutDone = make(chan error, 2)
		skipCount   atomic.Int32
		skipStarted = make(chan struct{}, 1)
		skipRelease = make(chan struct{})
	)

	okRule, err := Every(5*time.Second, t0.Add(5*time.Second))
	if err != nil {
		t.Fatalf("Every okRule: %v", err)
	}
	failRule, err := At(t0.Add(5 * time.Second))
	if err != nil {
		t.Fatalf("At failRule: %v", err)
	}
	timeoutRule, err := At(t0.Add(5 * time.Second))
	if err != nil {
		t.Fatalf("At timeoutRule: %v", err)
	}
	overlapRule, err := Every(5*time.Second, t0.Add(5*time.Second))
	if err != nil {
		t.Fatalf("Every overlapRule: %v", err)
	}

	handle, err := Register(app, Config{
		PollInterval: 5 * time.Second,
		Clock:        clk,
		Jobs: []Job{
			{
				ID:        "job_ok",
				Rule:      okRule,
				TargetKey: "e2e_ok_comp",
				Factory: func() application.RunnablePlugin {
					return &funcComponent{
						runFn: func(ctx context.Context) *apperr.Error {
							fire, ok := application.PayloadFrom[Fire](ctx)
							if !ok {
								return apperr.New(SchedulerError, "missing Fire payload")
							}
							okMu.Lock()
							okFires = append(okFires, fire)
							okMu.Unlock()
							okDone <- fire
							return nil
						},
					}
				},
			},
			{
				ID:        "job_fail",
				Rule:      failRule,
				TargetKey: "e2e_fail_comp",
				Factory: func() application.RunnablePlugin {
					return &funcComponent{
						runFn: func(_ context.Context) *apperr.Error {
							failDone <- struct{}{}
							return apperr.New(SchedulerError, "simulated component failure")
						},
					}
				},
			},
			{
				ID:        "job_timeout",
				Rule:      timeoutRule,
				TargetKey: "e2e_timeout_comp",
				Timeout:   30 * time.Millisecond,
				Factory: func() application.RunnablePlugin {
					return &funcComponent{
						runFn: func(ctx context.Context) *apperr.Error {
							<-ctx.Done()
							timeoutDone <- ctx.Err()
							return lifecycleErr("job timed out", ctx.Err())
						},
					}
				},
			},
			{
				ID:        "job_overlap",
				Rule:      overlapRule,
				TargetKey: "e2e_overlap_comp",
				Factory: func() application.RunnablePlugin {
					return &funcComponent{
						runFn: func(ctx context.Context) *apperr.Error {
							skipCount.Add(1)
							select {
							case skipStarted <- struct{}{}:
							default:
							}
							select {
							case <-skipRelease:
								return nil
							case <-ctx.Done():
								return lifecycleErr("cancelled", ctx.Err())
							}
						},
					}
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}
	if len(handle.Info().Requires) != 0 {
		t.Fatalf("Worker Requires must not contain dynamic job keys: %v", handle.Info().Requires)
	}

	appErrCh := make(chan *apperr.Error, 1)
	go func() {
		appErrCh <- app.Run()
	}()

	// 等待调度 Worker 创建节拍器（此时 App 已进入 StateRunning）
	select {
	case <-clk.created:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for app/scheduler startup")
	}

	// 推进到 :05 并唤醒：4 条任务同时到期
	clk.Set(t0.Add(5 * time.Second))
	handle.Wakeup()

	select {
	case fire := <-okDone:
		if fire.ScheduleID != "job_ok" || !fire.ScheduledAt.Equal(t0.Add(5*time.Second)) {
			t.Fatalf("unexpected fire payload: %+v", fire)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for job_ok")
	}

	select {
	case <-failDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for job_fail")
	}

	select {
	case tErr := <-timeoutDone:
		if !errors.Is(tErr, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded in Job.Timeout wrapper, got %v", tErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for job_timeout")
	}

	select {
	case <-skipStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for job_overlap")
	}

	// 推进到 :10：job_fail 失败未令 Worker 退出，App 依然 Running；
	// job_ok 应再次运行，job_overlap 因默认 OverlapSkip 仍在执行而被跳过（计数保持 1）
	clk.TickAt(t0.Add(10 * time.Second))

	select {
	case fire := <-okDone:
		if !fire.ScheduledAt.Equal(t0.Add(10 * time.Second)) {
			t.Fatalf("second job_ok fire = %v, want %v", fire.ScheduledAt, t0.Add(10*time.Second))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second job_ok (Worker may have exited after job_fail!)")
	}

	if got := skipCount.Load(); got != 1 {
		t.Fatalf("expected job_overlap to be skipped while busy (count=1), got %d", got)
	}
	if app.State() != application.StateRunning {
		t.Fatalf("expected App still StateRunning, got %v", app.State())
	}

	// 放行阻塞的 job_overlap，随后优雅停机
	close(skipRelease)

	shutStart := time.Now()
	if err := app.Shutdown(); err != nil {
		t.Fatalf("app.Shutdown failed: %v", err)
	}
	if runErr := <-appErrCh; runErr != nil {
		t.Fatalf("app.Run returned error: %v", runErr)
	}
	if app.State() != application.StateStopped {
		t.Fatalf("expected StateStopped, got %v", app.State())
	}
	if elapsed := time.Since(shutStart); elapsed > 2*time.Second {
		t.Fatalf("shutdown took too long: %v", elapsed)
	}
}
