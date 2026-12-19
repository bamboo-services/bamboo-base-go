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
	"github.com/bamboo-services/bamboo-base-go/foundation/v2/ctxkey"
)

type fakeTicker struct {
	ch      chan time.Time
	stopped atomic.Bool
}

func (t *fakeTicker) C() <-chan time.Time {
	return t.ch
}

func (t *fakeTicker) Stop() {
	t.stopped.Store(true)
}

type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	tickers []*fakeTicker
	created chan *fakeTicker
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{
		now:     start.UTC(),
		created: make(chan *fakeTicker, 4),
	}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t.UTC()
	c.mu.Unlock()
}

func (c *fakeClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	c.mu.Unlock()
	return now
}

func (c *fakeClock) NewTicker(_ time.Duration) Ticker {
	tk := &fakeTicker{ch: make(chan time.Time, 16)}
	c.mu.Lock()
	c.tickers = append(c.tickers, tk)
	c.mu.Unlock()
	select {
	case c.created <- tk:
	default:
	}
	return tk
}

func (c *fakeClock) TickAt(t time.Time) {
	c.Set(t)
	c.mu.Lock()
	tks := append([]*fakeTicker(nil), c.tickers...)
	c.mu.Unlock()
	for _, tk := range tks {
		if tk.stopped.Load() {
			continue
		}
		select {
		case tk.ch <- t.UTC():
		default:
		}
	}
}

type testRunHandle struct {
	id      string
	waitFn  func(ctx context.Context) (application.RunResult, *apperr.Error)
	started chan struct{}
}

func (h *testRunHandle) InstanceID() string {
	return h.id
}

func (h *testRunHandle) Wait(ctx context.Context) (application.RunResult, *apperr.Error) {
	if h.started != nil {
		select {
		case h.started <- struct{}{}:
		default:
		}
	}
	if h.waitFn != nil {
		return h.waitFn(ctx)
	}
	return application.RunResult{
		InstanceID: h.id,
		Outcome:    application.OutcomeSuccess,
		Dispatched: true,
	}, nil
}

type testActivator struct {
	mu    sync.Mutex
	calls []struct {
		ctx context.Context
		key ctxkey.Key
	}
	activateFn func(ctx context.Context, key ctxkey.Key, opts ...application.ActivateOption) (application.RunHandle, *apperr.Error)
	notify     chan ctxkey.Key
}

func newTestActivator() *testActivator {
	return &testActivator{notify: make(chan ctxkey.Key, 32)}
}

func (a *testActivator) Activate(ctx context.Context, key ctxkey.Key, opts ...application.ActivateOption) (application.RunHandle, *apperr.Error) {
	a.mu.Lock()
	a.calls = append(a.calls, struct {
		ctx context.Context
		key ctxkey.Key
	}{ctx: ctx, key: key})
	a.mu.Unlock()

	select {
	case a.notify <- key:
	default:
	}

	if a.activateFn != nil {
		return a.activateFn(ctx, key, opts...)
	}
	return &testRunHandle{id: "inst_" + string(key)}, nil
}

type customSource struct {
	reconcileFn func(ctx context.Context, now time.Time) *apperr.Error
	claimFn     func(ctx context.Context, now time.Time, limit int) ([]ClaimedItem, *apperr.Error)
	recordFn    func(ctx context.Context, obs Observation) *apperr.Error
}

func (s *customSource) Reconcile(ctx context.Context, now time.Time) *apperr.Error {
	if s.reconcileFn != nil {
		return s.reconcileFn(ctx, now)
	}
	return nil
}

func (s *customSource) ClaimDue(ctx context.Context, now time.Time, limit int) ([]ClaimedItem, *apperr.Error) {
	if s.claimFn != nil {
		return s.claimFn(ctx, now, limit)
	}
	return nil, nil
}

func (s *customSource) Record(ctx context.Context, obs Observation) *apperr.Error {
	if s.recordFn != nil {
		return s.recordFn(ctx, obs)
	}
	return nil
}

func TestPlugin_ValidationAndLifecycleGuards(t *testing.T) {
	// 1. 负 PollInterval 被拒绝
	if _, _, err := New(Config{PollInterval: -time.Second}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for negative PollInterval, got %v", err)
	}

	// 2. 重复 Job ID 被拒绝
	r, _ := Every(10*time.Second, time.Now().UTC())
	if _, _, err := New(Config{
		PollInterval: 5 * time.Second,
		Jobs: []Job{
			{ID: "dup", Rule: r, TargetKey: "comp_1"},
			{ID: "dup", Rule: r, TargetKey: "comp_2"},
		},
	}); !errors.Is(err, ErrDuplicateJobID) {
		t.Fatalf("expected ErrDuplicateJobID, got %v", err)
	}

	// 3. Every 间隔短于 PollInterval 被拒绝
	shortRule, _ := Every(2*time.Second, time.Now().UTC())
	if _, _, err := New(Config{
		PollInterval: 5 * time.Second,
		Jobs:         []Job{{ID: "short", Rule: shortRule, TargetKey: "comp_short"}},
	}); !errors.Is(err, ErrIntervalTooShort) {
		t.Fatalf("expected ErrIntervalTooShort, got %v", err)
	}

	// 4. 动态目标组件 Key 严禁出现在 Worker Requires 中
	if _, _, err := New(Config{
		PollInterval: 5 * time.Second,
		Requires:     []ctxkey.Key{"comp_target"},
		Jobs:         []Job{{ID: "j1", Rule: r, TargetKey: "comp_target"}},
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig when targetKey in Worker Requires, got %v", err)
	}

	// 5. 缺少 Activator 时 Start 返回 ErrNoActivator
	info, factory, err := New(Config{PollInterval: 5 * time.Second})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	if info.Mode != application.ModeWorker {
		t.Fatalf("expected ModeWorker, got %v", info.Mode)
	}
	p := factory()
	if err := p.Start(context.Background()); !errors.Is(err, ErrNoActivator) {
		t.Fatalf("expected ErrNoActivator, got %v", err)
	}

	// 6. 未 Start 直接 Run 返回 ErrSchedulerNotReady
	if err := p.Run(context.Background()); !errors.Is(err, ErrSchedulerNotReady) {
		t.Fatalf("expected ErrSchedulerNotReady, got %v", err)
	}
}

func TestPlugin_090003ClaimedOnceAt090005AndRunCtxUsed(t *testing.T) {
	t00 := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	t03 := time.Date(2026, 12, 20, 9, 0, 3, 0, time.UTC)
	t05 := time.Date(2026, 12, 20, 9, 0, 5, 0, time.UTC)
	t10 := time.Date(2026, 12, 20, 9, 0, 10, 0, time.UTC)

	clk := newFakeClock(t00)
	rule, _ := Every(time.Hour, t03)
	ms := NewMemorySource()
	if err := ms.AddJob(Job{ID: "hourly_03", Rule: rule, TargetKey: "target_hourly"}, t00); err != nil {
		t.Fatalf("AddJob: %v", err)
	}

	act := newTestActivator()
	_, factory, err := New(Config{
		PollInterval: 5 * time.Second,
		Clock:        clk,
		Activator:    act,
		Source:       ms,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	p := factory().(*Plugin)
	startCtx, cancelStart := context.WithCancel(context.Background())
	if err := p.Start(startCtx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	cancelStart() // 故意立即取消 startCtx，确保 Activate 绝未使用 startCtx

	type runKey struct{}
	runCtx, cancelRun := context.WithCancel(context.WithValue(context.Background(), runKey{}, "worker-run-ctx"))
	defer cancelRun()

	runDone := make(chan *apperr.Error, 1)
	go func() {
		runDone <- p.Run(runCtx)
	}()

	<-clk.created // 等待 ticker 创建完成

	// 09:00:05 触发核对，认领一次
	clk.TickAt(t05)
	select {
	case key := <-act.notify:
		if key != "target_hourly" {
			t.Fatalf("unexpected target key: %s", key)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for activation at 09:00:05")
	}

	// 09:00:10 再次核对，不得重触发
	clk.TickAt(t10)
	// 发送唤醒并做一轮同步停机以确保持续串行核对都已处理
	p.Wakeup()

	stopCtx, cancelStop := context.WithTimeout(context.Background(), time.Second)
	defer cancelStop()
	if err := p.Quiesce(stopCtx); err != nil {
		t.Fatalf("Quiesce: %v", err)
	}
	if err := p.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if runErr := <-runDone; runErr != nil {
		t.Fatalf("Run returned error: %v", runErr)
	}

	act.mu.Lock()
	callCount := len(act.calls)
	firstCtx := act.calls[0].ctx
	act.mu.Unlock()

	if callCount != 1 {
		t.Fatalf("expected exactly 1 activation, got %d", callCount)
	}
	if firstCtx.Value(runKey{}) != "worker-run-ctx" {
		t.Fatal("Activate did not receive Worker's runCtx")
	}
	nextAt, ok := ms.NextRun("hourly_03")
	wantNext := time.Date(2026, 12, 20, 10, 0, 3, 0, time.UTC)
	if !ok || !nextAt.Equal(wantNext) {
		t.Fatalf("NextRun = (%v, %v), want (%v, true)", nextAt, ok, wantNext)
	}
}

func TestPlugin_SlowClaimDueIsStrictlySerialAndCoalescesTicks(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	clk := newFakeClock(t0)

	var inClaim int32
	var maxConcurrent int32
	var mu sync.Mutex
	var claimTimes []time.Time

	firstPollDone := make(chan struct{})
	slowEntered := make(chan struct{})
	slowRelease := make(chan struct{})
	coalescedDone := make(chan struct{})

	var callNum int32
	src := &customSource{
		claimFn: func(_ context.Context, now time.Time, _ int) ([]ClaimedItem, *apperr.Error) {
			cur := atomic.AddInt32(&inClaim, 1)
			for {
				prev := atomic.LoadInt32(&maxConcurrent)
				if cur <= prev || atomic.CompareAndSwapInt32(&maxConcurrent, prev, cur) {
					break
				}
			}
			defer atomic.AddInt32(&inClaim, -1)

			n := atomic.AddInt32(&callNum, 1)
			mu.Lock()
			claimTimes = append(claimTimes, now)
			mu.Unlock()

			switch n {
			case 1:
				close(firstPollDone)
			case 2:
				// 模拟核对耗时 12 秒跨越 09:00:10 与 09:00:15 多个 tick
				close(slowEntered)
				<-slowRelease
			case 3:
				close(coalescedDone)
			}
			return nil, nil
		},
	}

	_, factory, err := New(Config{
		PollInterval: 5 * time.Second,
		Clock:        clk,
		Activator:    newTestActivator(),
		Source:       src,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	p := factory().(*Plugin)
	if err := p.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	runDone := make(chan *apperr.Error, 1)
	go func() { runDone <- p.Run(runCtx) }()

	<-clk.created
	<-firstPollDone

	// 09:00:05 触发慢查询
	clk.TickAt(t0.Add(5 * time.Second))
	<-slowEntered

	// 慢查询进行中跨越多个 tick（:10 与 :15），最终在 :17 完成
	clk.TickAt(t0.Add(10 * time.Second))
	clk.TickAt(t0.Add(15 * time.Second))
	clk.Set(t0.Add(17 * time.Second))
	close(slowRelease)

	// 合并后只触发一次最新墙钟（:17）核对
	select {
	case <-coalescedDone:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for coalesced poll")
	}

	stopCtx, cancelStop := context.WithTimeout(context.Background(), time.Second)
	defer cancelStop()
	if err := p.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	<-runDone

	if got := atomic.LoadInt32(&maxConcurrent); got != 1 {
		t.Fatalf("ClaimDue max concurrency = %d, want 1", got)
	}

	mu.Lock()
	times := append([]time.Time(nil), claimTimes...)
	mu.Unlock()

	if len(times) != 3 {
		t.Fatalf("expected exactly 3 polls (initial + slow + 1 coalesced), got %d: %v", len(times), times)
	}
	if !times[2].Equal(t0.Add(17 * time.Second)) {
		t.Fatalf("coalesced poll used stale time %v, want fresh clock.Now() %v", times[2], t0.Add(17*time.Second))
	}
}

func TestPlugin_SlowComponentDoesNotBlockOtherSchedules(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	clk := newFakeClock(t0)

	ms := NewMemorySource()
	rSlow, _ := At(t0.Add(5 * time.Second))
	rFast, _ := At(t0.Add(10 * time.Second))
	_ = ms.AddJob(Job{ID: "slow_job", Rule: rSlow, TargetKey: "comp_slow"}, t0)
	_ = ms.AddJob(Job{ID: "fast_job", Rule: rFast, TargetKey: "comp_fast"}, t0)

	slowRelease := make(chan struct{})
	slowWaitEntered := make(chan struct{}, 1)
	fastRecorded := make(chan struct{}, 1)

	act := newTestActivator()
	act.activateFn = func(_ context.Context, key ctxkey.Key, _ ...application.ActivateOption) (application.RunHandle, *apperr.Error) {
		if key == "comp_slow" {
			return &testRunHandle{
				id:      "slow_inst",
				started: slowWaitEntered,
				waitFn: func(ctx context.Context) (application.RunResult, *apperr.Error) {
					select {
					case <-slowRelease:
						return application.RunResult{InstanceID: "slow_inst", Outcome: application.OutcomeSuccess, Dispatched: true}, nil
					case <-ctx.Done():
						return application.RunResult{}, lifecycleErr("cancelled", ctx.Err())
					}
				},
			}, nil
		}
		return &testRunHandle{id: "fast_inst"}, nil
	}

	wrappedSrc := &customSource{
		claimFn: ms.ClaimDue,
		recordFn: func(ctx context.Context, obs Observation) *apperr.Error {
			err := ms.Record(ctx, obs)
			if obs.Fire.ScheduleID == "fast_job" {
				select {
				case fastRecorded <- struct{}{}:
				default:
				}
			}
			return err
		},
	}

	_, factory, err := New(Config{
		PollInterval: 5 * time.Second,
		MaxObservers: 4,
		Clock:        clk,
		Activator:    act,
		Source:       wrappedSrc,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	p := factory().(*Plugin)
	_ = p.Start(context.Background())

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	runDone := make(chan *apperr.Error, 1)
	go func() { runDone <- p.Run(runCtx) }()

	<-clk.created

	// :05 触发慢组件（模拟 30s 阻塞）
	clk.TickAt(t0.Add(5 * time.Second))
	<-slowWaitEntered

	// 慢组件仍在阻塞，:10 另一条计划仍有空闲观察槽位，必须按期触发并完成记录
	clk.TickAt(t0.Add(10 * time.Second))
	select {
	case <-fastRecorded:
	case <-time.After(time.Second):
		t.Fatal("fast_job was blocked by slow_job")
	}

	// 放行慢组件并平滑收尾
	close(slowRelease)
	stopCtx, cancelStop := context.WithTimeout(context.Background(), time.Second)
	defer cancelStop()
	if err := p.Quiesce(stopCtx); err != nil {
		t.Fatalf("Quiesce: %v", err)
	}
	if err := p.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	<-runDone
}

func TestPlugin_ActivateRejection_ObserverTimeout_Reconcile_And_Wakeup(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	clk := newFakeClock(t0)

	var reconciled atomic.Int32
	var claimCount atomic.Int32
	var obsMu sync.Mutex
	var observations []Observation
	obsNotify := make(chan Observation, 8)
	componentCancelled := atomic.Bool{}

	src := &customSource{
		reconcileFn: func(_ context.Context, _ time.Time) *apperr.Error {
			reconciled.Add(1)
			return nil
		},
		claimFn: func(_ context.Context, now time.Time, limit int) ([]ClaimedItem, *apperr.Error) {
			n := claimCount.Add(1)
			switch n {
			case 1:
				// 首轮模拟瞬时存储错误：Worker 绝不能退出
				return nil, lifecycleErr("transient db error", errors.New("busy"))
			case 2:
				// 第二轮返回 1 个被 Activate 拒绝的任务 + 1 个触发 ObserverWaitTimeout 的慢任务
				if limit < 2 {
					t.Errorf("expected limit >= 2, got %d", limit)
				}
				return []ClaimedItem{
					{
						Fire:      Fire{ScheduleID: "rej_job", RunID: "r1", AttemptNo: 1, ScheduledAt: now, TriggeredAt: now},
						TargetKey: "comp_reject",
					},
					{
						Fire:      Fire{ScheduleID: "unknown_job", RunID: "r2", AttemptNo: 1, ScheduledAt: now, TriggeredAt: now},
						TargetKey: "comp_hang",
					},
				}, nil
			default:
				return nil, nil
			}
		},
		recordFn: func(_ context.Context, obs Observation) *apperr.Error {
			obsMu.Lock()
			observations = append(observations, obs)
			obsMu.Unlock()
			obsNotify <- obs
			return nil
		},
	}

	act := newTestActivator()
	act.activateFn = func(_ context.Context, key ctxkey.Key, _ ...application.ActivateOption) (application.RunHandle, *apperr.Error) {
		if key == "comp_reject" {
			return nil, apperr.New(SchedulerError, "skipped", application.ErrComponentSkipped)
		}
		return &testRunHandle{
			id: "hang_inst",
			waitFn: func(ctx context.Context) (application.RunResult, *apperr.Error) {
				<-ctx.Done()
				// 仅观察等待超时返回，未取消运行中的组件
				return application.RunResult{}, lifecycleErr("observer wait timeout", ctx.Err())
			},
		}, nil
	}

	_, factory, err := New(Config{
		PollInterval:        5 * time.Second,
		MaxObservers:        2,
		ObserverWaitTimeout: 40 * time.Millisecond,
		Clock:               clk,
		Activator:           act,
		Source:              src,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	p := factory().(*Plugin)
	_ = p.Start(context.Background())

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	runDone := make(chan *apperr.Error, 1)
	go func() { runDone <- p.Run(runCtx) }()

	<-clk.created

	// 通过 Wakeup 立即触发第二轮核对（无需等待下次 tick）
	p.Wakeup()

	got := make(map[string]Observation)
	for len(got) < 2 {
		select {
		case obs := <-obsNotify:
			got[obs.Fire.ScheduleID] = obs
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for observations, got %+v", got)
		}
	}

	if reconciled.Load() != 1 {
		t.Fatalf("Reconcile count = %d, want 1", reconciled.Load())
	}
	if rej := got["rej_job"]; rej.Dispatched || !errors.Is(rej.Err, application.ErrComponentSkipped) {
		t.Fatalf("unexpected rej_job observation: %+v", rej)
	}
	if unk := got["unknown_job"]; !unk.Dispatched || !unk.Unknown || componentCancelled.Load() {
		t.Fatalf("unexpected unknown_job observation: %+v", unk)
	}

	// 两个槽位均已释放，Quiesce 与 Stop 立即返回且 Stop 幂等
	stopCtx, cancelStop := context.WithTimeout(context.Background(), time.Second)
	defer cancelStop()
	if err := p.Quiesce(stopCtx); err != nil {
		t.Fatalf("Quiesce: %v", err)
	}
	if err := p.Stop(stopCtx); err != nil {
		t.Fatalf("Stop 1: %v", err)
	}
	if err := p.Stop(stopCtx); err != nil {
		t.Fatalf("Stop 2 (idempotent): %v", err)
	}
	<-runDone
}

func TestPlugin_StopRespectsHostBudgetWithoutHardcodedSleep(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	clk := newFakeClock(t0)

	started := make(chan struct{}, 1)
	src := &customSource{
		claimFn: func(_ context.Context, now time.Time, _ int) ([]ClaimedItem, *apperr.Error) {
			if now.Equal(t0) {
				return []ClaimedItem{{
					Fire:      Fire{ScheduleID: "stuck", RunID: "r_stuck", AttemptNo: 1, ScheduledAt: now, TriggeredAt: now},
					TargetKey: "comp_stuck",
				}}, nil
			}
			return nil, nil
		},
	}

	act := newTestActivator()
	act.activateFn = func(_ context.Context, _ ctxkey.Key, _ ...application.ActivateOption) (application.RunHandle, *apperr.Error) {
		return &testRunHandle{
			id:      "stuck_inst",
			started: started,
			waitFn: func(ctx context.Context) (application.RunResult, *apperr.Error) {
				<-ctx.Done()
				return application.RunResult{}, lifecycleErr("wait cancelled", ctx.Err())
			},
		}, nil
	}

	_, factory, err := New(Config{
		PollInterval: 5 * time.Second,
		Clock:        clk,
		Activator:    act,
		Source:       src,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p := factory().(*Plugin)
	_ = p.Start(context.Background())

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	runDone := make(chan *apperr.Error, 1)
	go func() { runDone <- p.Run(runCtx) }()

	<-started

	// 宿主给予 60ms 预算，Stop 必须在预算内快速返回超时错误，无任何 30s 硬编码等待
	start := time.Now()
	stopCtx, cancelStop := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancelStop()

	stopErr := p.Stop(stopCtx)
	elapsed := time.Since(start)
	if !errors.Is(stopErr, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on Stop budget exhaustion, got %v", stopErr)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("Stop exceeded host budget drastically: %v", elapsed)
	}
	<-runDone
}
