package scheduler

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bamboo-services/bamboo-base-go/application/v2"
	"github.com/bamboo-services/bamboo-base-go/foundation/v2/apperr"
	"github.com/bamboo-services/bamboo-base-go/foundation/v2/ctxkey"
	"github.com/bamboo-services/bamboo-base-go/foundation/v2/logging"
)

type normalizedConfig struct {
	key                 ctxkey.Key
	name                string
	requires            []ctxkey.Key
	pollInterval        time.Duration
	maxObservers        int
	observerWaitTimeout time.Duration
	clock               Clock
	logger              *logging.Logger
	activator           application.Activator
	source              Source
	jobs                []Job
	wakeup              <-chan struct{}
}

// Plugin 实现 [application.RunnablePlugin] 与 [application.Quiescer]，
// 作为单实例 ModeWorker 受宿主应用统一编排，执行周期串行核对与动态组件激活观察。
type Plugin struct {
	cfg      normalizedConfig
	source   Source
	clock    Clock
	namedLog *logging.LogNamedLogger
	wakeup   *WakeupSignal

	startOnce sync.Once
	startErr  *apperr.Error
	started   atomic.Bool

	// 准入闸门与在途观察槽位追踪
	gateMu   sync.Mutex
	quiesced bool
	stopped  bool
	inFlight int
	zeroCond chan struct{}

	// 观察协程根上下文（仅在 Stop 超时兜底或正常收尾后取消，绝不用于业务组件取消）
	obsCtx    context.Context
	obsCancel context.CancelFunc

	// 核对循环取消控制（保护 Stop 与 Run 启动竞态）
	loopCancelMu sync.Mutex
	loopStopped  bool
	loopCancel   context.CancelFunc

	// Run 主循环退出屏障
	runMu      sync.Mutex
	runStarted bool
	runDone    chan struct{}

	// Stop 幂等控制
	stopOnce sync.Once
	stopErr  *apperr.Error
	stopDone chan struct{}
}

var (
	_ application.RunnablePlugin = (*Plugin)(nil)
	_ application.Quiescer       = (*Plugin)(nil)
)

// Register 校验全部调度配置与任务规则，向宿主 app 注册静态任务目标组件（若提供工厂）
// 与单个周期核对调度 Worker，并返回可用于提前唤醒的控制句柄 [Handle]。
//
// 校验约束（全量前置校验，任何失败均不产生半套注册）：
//   - PollInterval 零值取 [DefaultPollInterval]（5s），负值拒绝；
//   - 拒绝重复的 Job.ID；
//   - 拒绝间隔短于 PollInterval 的 [Every] 规则；
//   - 静态任务目标默认使用 [application.OverlapSkip]，且在 Job.Timeout > 0 时于组件 Run 包装超时；
//   - 严禁将动态 Component 目标键放入调度 Worker 的静态 Requires。
func Register(app *application.App, cfg Config) (*Handle, *apperr.Error) {
	if app == nil {
		return nil, lifecycleErr("scheduler: 宿主应用实例不得为 nil", fmt.Errorf("%w: app 为 nil", ErrInvalidConfig))
	}

	if cfg.Activator == nil {
		cfg.Activator = app.Activator()
	}

	norm, err := validateAndNormalizeConfig(cfg)
	if err != nil {
		return nil, err
	}

	for _, job := range norm.jobs {
		if job.Factory == nil {
			continue
		}
		compInfo := application.PluginInfo{
			Key:      job.TargetKey,
			Name:     fmt.Sprintf("scheduler_job_%s", job.ID),
			Mode:     application.ModeComponent,
			Requires: cloneKeys(job.Requires),
			Overlap:  job.Overlap,
		}
		if regErr := app.RegisterComponent(compInfo, wrapTimeoutFactory(job.Factory, job.Timeout)); regErr != nil {
			return nil, lifecycleErr("scheduler: 注册静态任务组件失败", regErr)
		}
	}

	wakeupSig := NewWakeupSignal()
	workerInfo, workerFactory := buildWorkerDefinition(norm, wakeupSig)
	if regErr := app.RegisterWorker(workerInfo, workerFactory); regErr != nil {
		return nil, lifecycleErr("scheduler: 注册周期核对调度 Worker 失败", regErr)
	}

	return &Handle{
		info:   clonePluginInfo(workerInfo),
		wakeup: wakeupSig,
	}, nil
}

// New 校验配置并返回调度 Worker 的 [application.PluginInfo] 与延迟实例化工厂函数。
// 工厂函数为纯内存构造，不启动任何后台协程、不创建定时器、不产生 I/O。
// 若需同时自动注册静态任务组件与获取 [Handle]，请优先使用 [Register]。
func New(cfg Config) (application.PluginInfo, func() application.RunnablePlugin, *apperr.Error) {
	norm, err := validateAndNormalizeConfig(cfg)
	if err != nil {
		return application.PluginInfo{}, nil, err
	}
	info, factory := buildWorkerDefinition(norm, NewWakeupSignal())
	return info, factory, nil
}

// Wakeup 提前唤醒调度 Worker 立即执行一轮串行核对。
// 多次并发调用自动合并，永不阻塞调用方。
func (p *Plugin) Wakeup() {
	if p == nil || p.wakeup == nil {
		return
	}
	p.wakeup.Wakeup()
}

// Start 校验激活器并初始化默认内存源（若未注入自定义 Source）。
// 本方法在生命周期中保证仅执行一次，重复调用幂等返回相同结果。
func (p *Plugin) Start(_ context.Context) *apperr.Error {
	p.startOnce.Do(func() {
		p.startErr = p.doStart()
		if p.startErr == nil {
			p.started.Store(true)
		}
	})
	return p.startErr
}

func (p *Plugin) doStart() *apperr.Error {
	if p.cfg.activator == nil {
		return lifecycleErr("scheduler: 缺少受管组件激活器", ErrNoActivator)
	}

	if p.cfg.source != nil {
		p.source = p.cfg.source
		return nil
	}

	memSource := NewMemorySource()
	now := p.clock.Now().UTC()
	for _, job := range p.cfg.jobs {
		if err := memSource.AddJob(job, now); err != nil {
			return err
		}
	}
	p.source = memSource
	return nil
}

// Run 启动单 Worker 串行周期核对循环，直至 runCtx 取消或 [Plugin.Stop] 被调用。
//
// 执行顺序：
//  1. 若 Source 实现了 [Reconciler]，先调用一次 Reconcile(runCtx, clock.Now())；
//  2. 立即执行首轮核对；
//  3. 监听单一周期节拍器与唤醒通道，串行调用 ClaimDue 并以 runCtx 激活目标组件；
//  4. 慢核对跨过多个 tick 时合并为一次使用最新墙钟的重查；单次失败记录告警且绝不令 Run 提前退出。
func (p *Plugin) Run(runCtx context.Context) *apperr.Error {
	if !p.started.Load() {
		return lifecycleErr("scheduler: 调度器尚未 Start 或 Start 失败", ErrSchedulerNotReady)
	}
	if runCtx == nil {
		runCtx = context.Background()
	}

	loopCtx, loopCancel := context.WithCancel(runCtx)

	p.loopCancelMu.Lock()
	p.loopCancel = loopCancel
	if p.loopStopped {
		loopCancel()
	}
	p.loopCancelMu.Unlock()

	p.runMu.Lock()
	p.runStarted = true
	runDone := p.runDone
	p.runMu.Unlock()

	defer func() {
		loopCancel()
		close(runDone)
	}()

	if loopCtx.Err() != nil {
		return nil
	}

	// 1. 启动前可选对账钩子
	if reconciler, ok := p.source.(Reconciler); ok {
		if err := reconciler.Reconcile(loopCtx, p.clock.Now().UTC()); err != nil {
			if loopCtx.Err() != nil {
				return nil
			}
			p.logWarn(loopCtx, "scheduler: 启动对账返回错误，继续进入周期核对", "error", err)
		}
	}

	if loopCtx.Err() != nil {
		return nil
	}

	// 2. 启动单一周期节拍器并立即执行首轮核对
	ticker := p.clock.NewTicker(p.cfg.pollInterval)
	defer ticker.Stop()

	p.pollOnce(runCtx, loopCtx)

	tickCh := ticker.C()
	internalWakeCh := p.wakeup.Chan()
	externalWakeCh := p.cfg.wakeup

	// 3. 串行核对主循环
	for {
		select {
		case <-loopCtx.Done():
			return nil
		default:
		}

		select {
		case <-loopCtx.Done():
			return nil
		case <-tickCh:
			p.drainSignals(tickCh, internalWakeCh, externalWakeCh)
			p.pollOnce(runCtx, loopCtx)
		case <-internalWakeCh:
			p.drainSignals(tickCh, internalWakeCh, externalWakeCh)
			p.pollOnce(runCtx, loopCtx)
		case <-externalWakeCh:
			p.drainSignals(tickCh, internalWakeCh, externalWakeCh)
			p.pollOnce(runCtx, loopCtx)
		}
	}
}

// Quiesce 原子关闭新任务认领闸门，并等待当前在途观察协程排空或直至 ctx 结束。
func (p *Plugin) Quiesce(ctx context.Context) *apperr.Error {
	if ctx == nil {
		ctx = context.Background()
	}

	p.gateMu.Lock()
	p.quiesced = true
	zeroCh := p.zeroCond
	p.gateMu.Unlock()

	select {
	case <-zeroCh:
		return nil
	case <-ctx.Done():
		return lifecycleErr("scheduler: 静默排空等待在途观察超时或被取消", ctx.Err())
	}
}

// Stop 幂等停止调度器：关闭认领闸门、中止周期核对循环并等待主循环与在途观察在 ctx 预算内收尾。
// 严格遵守宿主关机预算，不叠加硬编码长超时；重复调用共享同一退出结果。
func (p *Plugin) Stop(ctx context.Context) *apperr.Error {
	if ctx == nil {
		ctx = context.Background()
	}
	p.stopOnce.Do(func() {
		p.stopErr = p.doStop(ctx)
		close(p.stopDone)
	})
	<-p.stopDone
	return p.stopErr
}

func (p *Plugin) doStop(ctx context.Context) *apperr.Error {
	p.gateMu.Lock()
	p.quiesced = true
	p.stopped = true
	p.gateMu.Unlock()

	p.loopCancelMu.Lock()
	p.loopStopped = true
	cancelLoop := p.loopCancel
	p.loopCancelMu.Unlock()
	if cancelLoop != nil {
		cancelLoop()
	}

	p.runMu.Lock()
	started := p.runStarted
	runDone := p.runDone
	p.runMu.Unlock()

	if started {
		select {
		case <-runDone:
		case <-ctx.Done():
			p.obsCancel()
			return lifecycleErr("scheduler: 停止调度器等待核对循环退出超时或被取消", ctx.Err())
		}
	}

	p.gateMu.Lock()
	zeroCh := p.zeroCond
	p.gateMu.Unlock()

	select {
	case <-zeroCh:
		p.obsCancel()
		return nil
	case <-ctx.Done():
		p.obsCancel()
		return lifecycleErr("scheduler: 停止调度器等待在途观察超时或被取消", ctx.Err())
	}
}

func (p *Plugin) pollOnce(runCtx context.Context, loopCtx context.Context) {
	if loopCtx.Err() != nil {
		return
	}

	freeSlots := p.freeObserverSlots()
	if freeSlots <= 0 {
		return
	}

	now := p.clock.Now().UTC()
	items, err := p.source.ClaimDue(loopCtx, now, freeSlots)
	if err != nil {
		if loopCtx.Err() != nil {
			return
		}
		p.logWarn(loopCtx, "scheduler: 本轮认领到期任务失败，等待下轮重试", "error", err)
		return
	}
	if len(items) == 0 {
		return
	}

	for _, item := range items {
		if !p.tryAcquireObserverSlot() {
			// 在 ClaimDue 返回后若进入静默/停止或槽位不足，立即向 Source 回写未派发状态，不遗留悬挂 claimed
			obs := Observation{
				Fire:       item.Fire,
				Dispatched: false,
				Err:        lifecycleErr("scheduler: 调度器已进入排空或槽位耗尽，未派发已认领项", ErrSchedulerStopping),
				FinishedAt: p.clock.Now().UTC(),
			}
			p.recordObservation(runCtx, obs)
			continue
		}

		// 严格使用 Worker 的 runCtx 激活目标组件（禁止使用 Start ctx 或 context.Background）
		handle, actErr := p.cfg.activator.Activate(runCtx, item.TargetKey, application.WithPayload(item.Fire))
		if actErr != nil {
			p.releaseObserverSlot()
			obs := Observation{
				Fire:       item.Fire,
				Dispatched: false,
				Err:        actErr,
				FinishedAt: p.clock.Now().UTC(),
			}
			p.recordObservation(runCtx, obs)
			p.logWarn(runCtx, "scheduler: 激活目标组件被拒绝",
				"schedule_id", item.Fire.ScheduleID,
				"run_id", item.Fire.RunID,
				"target", string(item.TargetKey),
				"error", actErr,
			)
			continue
		}

		if handle == nil {
			p.releaseObserverSlot()
			obs := Observation{
				Fire:       item.Fire,
				Dispatched: false,
				Err:        lifecycleErr("scheduler: 激活器返回了空的 RunHandle", ErrInvalidActivatorResult),
				FinishedAt: p.clock.Now().UTC(),
			}
			p.recordObservation(runCtx, obs)
			continue
		}

		go p.observeRun(runCtx, item, handle)
	}
}

func (p *Plugin) observeRun(runCtx context.Context, item ClaimedItem, handle application.RunHandle) {
	defer p.releaseObserverSlot()

	var waitCtx context.Context
	var waitCancel context.CancelFunc
	if p.cfg.observerWaitTimeout > 0 {
		waitCtx, waitCancel = context.WithTimeout(p.obsCtx, p.cfg.observerWaitTimeout)
	} else {
		waitCtx, waitCancel = context.WithCancel(p.obsCtx)
	}
	defer waitCancel()

	res, waitErr := handle.Wait(waitCtx)
	finishedAt := p.clock.Now().UTC()

	obs := Observation{
		Fire:       item.Fire,
		Dispatched: true,
		Outcome:    res.Outcome,
		Result:     res,
		Err:        waitErr,
		FinishedAt: finishedAt,
	}

	// 若未获得组件真实终态且因等待窗口超时或观察上下文取消而返回，记 Unknown=true，不误判为组件已停止
	if waitErr != nil && res.Outcome == 0 && (waitCtx.Err() != nil || errors.Is(waitErr, context.DeadlineExceeded) || errors.Is(waitErr, context.Canceled)) {
		obs.Unknown = true
	}

	p.recordObservation(runCtx, obs)
}

func (p *Plugin) recordObservation(runCtx context.Context, obs Observation) {
	recCtx := runCtx
	var cancel context.CancelFunc
	if recCtx == nil || recCtx.Err() != nil {
		base := context.Background()
		if recCtx != nil {
			base = context.WithoutCancel(recCtx)
		}
		recCtx, cancel = context.WithTimeout(base, time.Second)
		defer cancel()
	}

	if recErr := p.source.Record(recCtx, obs); recErr != nil {
		p.logWarn(recCtx, "scheduler: 回写组件观察结果失败",
			"schedule_id", obs.Fire.ScheduleID,
			"run_id", obs.Fire.RunID,
			"attempt_no", obs.Fire.AttemptNo,
			"error", recErr,
		)
	}
}

func (p *Plugin) freeObserverSlots() int {
	p.gateMu.Lock()
	defer p.gateMu.Unlock()
	if p.quiesced || p.stopped {
		return 0
	}
	free := p.cfg.maxObservers - p.inFlight
	if free < 0 {
		return 0
	}
	return free
}

func (p *Plugin) tryAcquireObserverSlot() bool {
	p.gateMu.Lock()
	defer p.gateMu.Unlock()
	if p.quiesced || p.stopped || p.inFlight >= p.cfg.maxObservers {
		return false
	}
	if p.inFlight == 0 {
		p.zeroCond = make(chan struct{})
	}
	p.inFlight++
	return true
}

func (p *Plugin) releaseObserverSlot() {
	p.gateMu.Lock()
	defer p.gateMu.Unlock()
	p.inFlight--
	if p.inFlight < 0 {
		p.inFlight = 0
	}
	if p.inFlight == 0 {
		close(p.zeroCond)
	}
}

func (p *Plugin) drainSignals(tickCh <-chan time.Time, wakeCh1 <-chan struct{}, wakeCh2 <-chan struct{}) {
	for {
		select {
		case <-tickCh:
		case <-wakeCh1:
		case <-wakeCh2:
		default:
			return
		}
	}
}

func (p *Plugin) logWarn(ctx context.Context, msg string, args ...any) {
	if p.namedLog == nil {
		return
	}
	p.namedLog.SugarWarn(ctx, msg, args...)
}

func buildWorkerDefinition(norm normalizedConfig, wakeupSig *WakeupSignal) (application.PluginInfo, func() application.RunnablePlugin) {
	info := application.PluginInfo{
		Key:      norm.key,
		Name:     norm.name,
		Mode:     application.ModeWorker,
		Requires: cloneKeys(norm.requires), // 严禁将动态组件目标键写入静态 Requires
	}

	factory := func() application.RunnablePlugin {
		zeroCh := make(chan struct{})
		close(zeroCh)
		obsCtx, obsCancel := context.WithCancel(context.Background())

		p := &Plugin{
			cfg:       norm,
			clock:     norm.clock,
			wakeup:    wakeupSig,
			zeroCond:  zeroCh,
			obsCtx:    obsCtx,
			obsCancel: obsCancel,
			runDone:   make(chan struct{}),
			stopDone:  make(chan struct{}),
		}
		if norm.logger != nil {
			p.namedLog = norm.logger.WithName("SCHEDULER")
		}
		return p
	}

	return info, factory
}

func validateAndNormalizeConfig(cfg Config) (normalizedConfig, *apperr.Error) {
	if cfg.PollInterval < 0 {
		return normalizedConfig{}, lifecycleErr("scheduler: 核对周期 PollInterval 不能为负数", fmt.Errorf("%w: PollInterval=%v", ErrInvalidConfig, cfg.PollInterval))
	}
	pollInterval := cfg.PollInterval
	if pollInterval == 0 {
		pollInterval = DefaultPollInterval
	}

	if cfg.MaxObservers < 0 {
		return normalizedConfig{}, lifecycleErr("scheduler: 最大并发观察数 MaxObservers 不能为负数", fmt.Errorf("%w: MaxObservers=%d", ErrInvalidConfig, cfg.MaxObservers))
	}
	maxObservers := cfg.MaxObservers
	if maxObservers == 0 {
		maxObservers = DefaultObserverLimit
	}

	if cfg.ObserverWaitTimeout < 0 {
		return normalizedConfig{}, lifecycleErr("scheduler: 观察等待超时 ObserverWaitTimeout 不能为负数", fmt.Errorf("%w: ObserverWaitTimeout=%v", ErrInvalidConfig, cfg.ObserverWaitTimeout))
	}

	key := cfg.Key
	if key == "" {
		key = DefaultSchedulerPluginKey
	} else if !key.IsValid() {
		return normalizedConfig{}, lifecycleErr("scheduler: 调度器组件 Key 非法", fmt.Errorf("%w: Key=%q", ErrInvalidConfig, key))
	}

	name := cfg.Name
	if name == "" {
		name = "plugin_scheduler"
	}

	reqSet := make(map[ctxkey.Key]struct{}, len(cfg.Requires))
	requires := make([]ctxkey.Key, 0, len(cfg.Requires))
	for _, rk := range cfg.Requires {
		if !rk.IsValid() {
			return normalizedConfig{}, lifecycleErr("scheduler: Worker Requires 包含非法键", fmt.Errorf("%w: Requires Key=%q", ErrInvalidConfig, rk))
		}
		if _, dup := reqSet[rk]; !dup {
			reqSet[rk] = struct{}{}
			requires = append(requires, rk)
		}
	}

	if cfg.Source != nil && len(cfg.Jobs) > 0 {
		return normalizedConfig{}, lifecycleErr("scheduler: 自定义 Source 与静态 Jobs 不能同时配置", fmt.Errorf("%w: 同时配置了 Source 与 %d 条 Jobs", ErrInvalidConfig, len(cfg.Jobs)))
	}

	clk := cfg.Clock
	if clk == nil {
		clk = SystemClock{}
	}

	seenJobIDs := make(map[string]struct{}, len(cfg.Jobs))
	seenFactoryTargets := make(map[ctxkey.Key]struct{}, len(cfg.Jobs))
	normalizedJobs := make([]Job, 0, len(cfg.Jobs))

	for idx, job := range cfg.Jobs {
		if job.ID == "" {
			return normalizedConfig{}, lifecycleErr("scheduler: 静态任务 ID 不能为空", fmt.Errorf("%w: jobs[%d] ID 为空", ErrInvalidJob, idx))
		}
		if _, dup := seenJobIDs[job.ID]; dup {
			return normalizedConfig{}, lifecycleErr("scheduler: 存在重复的静态任务 ID", fmt.Errorf("%w: jobs[%d] ID=%q 重复", ErrDuplicateJobID, idx, job.ID))
		}
		seenJobIDs[job.ID] = struct{}{}

		if job.Rule == nil {
			return normalizedConfig{}, lifecycleErr("scheduler: 静态任务缺少时间规则", fmt.Errorf("%w: job %q Rule 为 nil", ErrInvalidRule, job.ID))
		}
		if ir, ok := job.Rule.(intervalRule); ok {
			if ir.intervalDuration() < pollInterval {
				return normalizedConfig{}, lifecycleErr(
					"scheduler: 固定间隔规则周期短于应用核对周期 PollInterval",
					fmt.Errorf("%w: job %q 间隔 %v < PollInterval %v", ErrIntervalTooShort, job.ID, ir.intervalDuration(), pollInterval),
				)
			}
		}

		if job.Timeout < 0 {
			return normalizedConfig{}, lifecycleErr("scheduler: 静态任务超时不能为负数", fmt.Errorf("%w: job %q Timeout=%v", ErrInvalidJob, job.ID, job.Timeout))
		}

		targetKey := job.TargetKey
		if targetKey == "" {
			if job.Factory == nil {
				return normalizedConfig{}, lifecycleErr("scheduler: 静态任务未提供 Factory 时必须指定 TargetKey", fmt.Errorf("%w: job %q TargetKey 与 Factory 均为空", ErrInvalidJob, job.ID))
			}
			targetKey = deriveJobTargetKey(job.ID)
		} else if !targetKey.IsValid() {
			return normalizedConfig{}, lifecycleErr("scheduler: 静态任务目标组件键非法", fmt.Errorf("%w: job %q TargetKey=%q 非法", ErrInvalidJob, job.ID, targetKey))
		}

		if targetKey == key {
			return normalizedConfig{}, lifecycleErr("scheduler: 静态任务目标组件键不得与调度 Worker 主键相同", fmt.Errorf("%w: job %q TargetKey=%q 与 Worker 冲突", ErrInvalidJob, job.ID, targetKey))
		}
		if _, inWorkerReqs := reqSet[targetKey]; inWorkerReqs {
			return normalizedConfig{}, lifecycleErr("scheduler: 严禁将动态目标组件键写入 Worker 的静态 Requires", fmt.Errorf("%w: job %q TargetKey=%q 出现在 Worker Requires 中", ErrInvalidConfig, job.ID, targetKey))
		}

		if job.Factory != nil {
			if _, dup := seenFactoryTargets[targetKey]; dup {
				return normalizedConfig{}, lifecycleErr("scheduler: 多个静态任务不能为同一 TargetKey 重复提供 Factory", fmt.Errorf("%w: job %q 重复注册 TargetKey=%q", ErrInvalidJob, job.ID, targetKey))
			}
			seenFactoryTargets[targetKey] = struct{}{}

			for _, jreq := range job.Requires {
				if !jreq.IsValid() {
					return normalizedConfig{}, lifecycleErr("scheduler: 静态任务 Requires 包含非法键", fmt.Errorf("%w: job %q Requires Key=%q", ErrInvalidJob, job.ID, jreq))
				}
			}
		}

		overlap := job.Overlap
		if overlap.Kind == 0 {
			overlap.Kind = application.OverlapSkip
		}

		jobCopy := Job{
			ID:        job.ID,
			Rule:      job.Rule,
			TargetKey: targetKey,
			Factory:   job.Factory,
			Overlap:   overlap,
			Timeout:   job.Timeout,
			Requires:  cloneKeys(job.Requires),
		}
		normalizedJobs = append(normalizedJobs, jobCopy)
	}

	return normalizedConfig{
		key:                 key,
		name:                name,
		requires:            requires,
		pollInterval:        pollInterval,
		maxObservers:        maxObservers,
		observerWaitTimeout: cfg.ObserverWaitTimeout,
		clock:               clk,
		logger:              cfg.Logger,
		activator:           cfg.Activator,
		source:              cfg.Source,
		jobs:                normalizedJobs,
		wakeup:              cfg.Wakeup,
	}, nil
}

func deriveJobTargetKey(jobID string) ctxkey.Key {
	const prefix = "scheduler_job_"
	var b strings.Builder
	b.Grow(len(prefix) + len(jobID))
	b.WriteString(prefix)

	sanitized := false
	for i := 0; i < len(jobID); i++ {
		c := jobID[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
			sanitized = true
		}
	}

	candidate := b.String()
	if sanitized || len(candidate) > 128 {
		h := fnv.New64a()
		_, _ = h.Write([]byte(jobID))
		suffix := fmt.Sprintf("_%016x", h.Sum64())
		maxBase := 128 - len(suffix)
		if len(candidate) > maxBase {
			candidate = candidate[:maxBase]
		}
		candidate += suffix
	}
	return ctxkey.Key(candidate)
}

func cloneKeys(keys []ctxkey.Key) []ctxkey.Key {
	if len(keys) == 0 {
		return nil
	}
	out := make([]ctxkey.Key, len(keys))
	copy(out, keys)
	return out
}

func clonePluginInfo(info application.PluginInfo) application.PluginInfo {
	return application.PluginInfo{
		Key:      info.Key,
		Name:     info.Name,
		Mode:     info.Mode,
		Provides: cloneKeys(info.Provides),
		Requires: cloneKeys(info.Requires),
		Overlap:  info.Overlap,
	}
}

type timeoutPlugin struct {
	inner   application.RunnablePlugin
	timeout time.Duration
}

func (p *timeoutPlugin) Start(ctx context.Context) *apperr.Error {
	return p.inner.Start(ctx)
}

func (p *timeoutPlugin) Run(ctx context.Context) *apperr.Error {
	runCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	return p.inner.Run(runCtx)
}

func (p *timeoutPlugin) Stop(ctx context.Context) *apperr.Error {
	return p.inner.Stop(ctx)
}

func wrapTimeoutFactory(fac func() application.RunnablePlugin, timeout time.Duration) func() application.RunnablePlugin {
	if timeout <= 0 {
		return fac
	}
	return func() application.RunnablePlugin {
		inner := fac()
		if inner == nil {
			return nil
		}
		return &timeoutPlugin{
			inner:   inner,
			timeout: timeout,
		}
	}
}
