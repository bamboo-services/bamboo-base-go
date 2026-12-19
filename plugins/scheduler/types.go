package scheduler

import (
	"context"
	"time"

	"github.com/bamboo-services/bamboo-base-go/application/v2"
	"github.com/bamboo-services/bamboo-base-go/foundation/v2/apperr"
	"github.com/bamboo-services/bamboo-base-go/foundation/v2/ctxkey"
	"github.com/bamboo-services/bamboo-base-go/foundation/v2/logging"
)

// 周期核对调度器默认常量配置。
const (
	// DefaultPollInterval 是默认的周期核对间隔（5 秒）。
	// 该间隔为应用级核对周期，不要求与单条计划的触发时点对齐。
	DefaultPollInterval = 5 * time.Second

	// DefaultSchedulerPluginKey 是调度 Worker 在应用拓扑中的默认组件主键。
	DefaultSchedulerPluginKey ctxkey.Key = "plugin_scheduler"

	// DefaultObserverLimit 是默认的最大并发在途观察协程名额上限。
	DefaultObserverLimit = 16
)

// Fire 是调度器激活目标组件时通过 [application.WithPayload] 传入的只读触发上下文。
// 组件可在 [application.RunnablePlugin.Run] 内通过 application.PayloadFrom[scheduler.Fire](ctx) 读取。
type Fire struct {
	ScheduleID  string    // 计划唯一标识。
	RunID       string    // 本次触发运行的唯一标识。
	AttemptNo   int       // 本次运行的尝试序号（首次执行为 1）。
	Revision    int64     // 认领时锁定的计划版本号。
	Source      string    // 触发来源（如 "time"、"manual"、"git"、"webhook"）。
	TriggerKey  string    // 幂等去重触发键。
	ScheduledAt time.Time // 计划预定触发时刻（UTC）。
	TriggeredAt time.Time // 实际核对认领时刻（UTC）。
}

// ClaimedItem 表示 [Source.ClaimDue] 原子认领的一条待激活项。
type ClaimedItem struct {
	Fire      Fire          // 注入目标组件上下文的触发载荷。
	TargetKey ctxkey.Key    // 目标受管组件的注册主键（必须来自受信配置）。
	Timeout   time.Duration // 可选的单次组件执行超时元信息。
}

// Observation 记录单次认领项在激活派发及观察结束后的组件执行结果。
type Observation struct {
	Fire       Fire                  // 对应的触发载荷。
	Dispatched bool                  // 目标组件是否已被 Activator 成功接纳。
	Outcome    application.Outcome   // 组件最终归宿分类；未接纳或观察超时时为零值。
	Result     application.RunResult // [application.RunHandle.Wait] 返回的完整运行账单。
	Err        *apperr.Error         // 激活拒绝、组件失败或观察等待超时错误；成功时为 nil。
	Unknown    bool                  // 是否因观察窗口超时等原因未能确认组件真实终态。
	FinishedAt time.Time             // 本次观察结束时刻（UTC）。
}

// Source 定义调度器的触发源认领与结果回写契约。
// 默认内存模式由 [MemorySource] 实现；持久化宿主可自行实现以接入 SQLite 等存储。
type Source interface {
	// ClaimDue 原子认领在时刻 now 已到期的待执行项，返回条目数不得超过 limit。
	// 无到期项或 limit <= 0 时返回空切片与 nil。
	ClaimDue(ctx context.Context, now time.Time, limit int) ([]ClaimedItem, *apperr.Error)

	// Record 按 (Fire.RunID, Fire.AttemptNo) 幂等记录组件激活或执行观察结果。
	Record(ctx context.Context, obs Observation) *apperr.Error
}

// Reconciler 是供 [Source] 按需实现的可选启动对账接口。
// 若注入的 Source 实现此接口，调度 Worker 的 Run 在首次核对前会先调用一次 Reconcile。
type Reconciler interface {
	// Reconcile 在开放首轮核对前恢复或对账未决运行记录。
	Reconcile(ctx context.Context, now time.Time) *apperr.Error
}

// Job 描述静态纯内存模式下的单条调度任务配置。
type Job struct {
	// ID 是任务在调度器内的唯一标识，不能为空且不可重复。
	ID string

	// Rule 是任务的时间触发规则（由 [At]、[Every]、[Cron] 或 [CronByZone] 构造）。
	Rule Rule

	// TargetKey 是目标 Component 在应用拓扑中的注册键。
	// 若提供 Factory 且 TargetKey 为空，[Register] 会基于 ID 自动派生合法内部键；
	// 若 Factory 为 nil，则必须提供已预注册的目标组件 TargetKey。
	TargetKey ctxkey.Key

	// Factory 是静态任务的组件工厂函数；为 nil 时表示复用已预注册的 TargetKey 目标组件。
	Factory func() application.RunnablePlugin

	// Overlap 是目标动态组件的重入并发策略；零值默认采用 [application.OverlapSkip]。
	Overlap application.OverlapPolicy

	// Timeout 是可选的单次组件 Run 超时约束；大于 0 时在组件 Run 包装层派生 context.WithTimeout。
	Timeout time.Duration

	// Requires 是该静态目标组件自身依赖的共享资源键集合。
	Requires []ctxkey.Key
}

// WakeupSignal 提供非阻塞、自动合并的调度唤醒信号。
// 内部使用容量为 1 的结构通道，高频并发调用 [WakeupSignal.Wakeup] 永不阻塞。
type WakeupSignal struct {
	ch chan struct{}
}

// NewWakeupSignal 创建并返回一个已初始化的 [WakeupSignal]。
func NewWakeupSignal() *WakeupSignal {
	return &WakeupSignal{
		ch: make(chan struct{}, 1),
	}
}

// Wakeup 非阻塞发送一次唤醒信号；若已有未消费信号则安全合并。
func (w *WakeupSignal) Wakeup() {
	if w == nil || w.ch == nil {
		return
	}
	select {
	case w.ch <- struct{}{}:
	default:
	}
}

// Chan 返回只读唤醒信号通道，供调度循环监听。
func (w *WakeupSignal) Chan() <-chan struct{} {
	if w == nil {
		return nil
	}
	return w.ch
}

// Config 定义周期核对调度器的配置选项。
type Config struct {
	// Key 是调度 Worker 在应用拓扑中的组件主键；为空时默认使用 [DefaultSchedulerPluginKey]。
	Key ctxkey.Key

	// Name 是调度 Worker 的人类可读名称；为空时默认使用 "plugin_scheduler"。
	Name string

	// Requires 声明调度 Worker 自身实际依赖的共享资源键集合。
	// 严禁将动态激活目标 Component Key 写入此字段。
	Requires []ctxkey.Key

	// PollInterval 是应用级周期核对间隔；零值取 [DefaultPollInterval]（5s），负值拒绝启动。
	PollInterval time.Duration

	// MaxObservers 是在途观察协程最大并发数；零值取 [DefaultObserverLimit]（16），负值拒绝启动。
	MaxObservers int

	// ObserverWaitTimeout 是观察协程等待 [application.RunHandle.Wait] 的可选超时上限。
	// 小于等于 0 表示无额外等待超时；大于 0 且超时时记录 Observation{Unknown: true}，
	// 不取消业务组件、不阻塞后续核对。
	ObserverWaitTimeout time.Duration

	// Clock 是可注入时钟；为 nil 时默认使用 [SystemClock]。
	Clock Clock

	// Logger 是可选结构化日志器；为 nil 时不输出告警日志。
	Logger *logging.Logger

	// Activator 是受管组件激活器；通过 [Register] 注册时自动从 app.Activator() 填充，
	// 直接调用 [New] 时应显式注入。
	Activator application.Activator

	// Source 是自定义触发源与结果记录器；为 nil 时使用内置纯内存 [MemorySource]。
	Source Source

	// Jobs 是静态内存模式任务列表；与自定义 Source 互斥。
	Jobs []Job

	// Wakeup 是可选的外部唤醒通道；收到信号时立即触发一轮串行核对。
	Wakeup <-chan struct{}
}

// Handle 是 [Register] 返回的调度器控制句柄，提供提前唤醒与注册信息查询能力。
type Handle struct {
	info   application.PluginInfo
	wakeup *WakeupSignal
}

// Wakeup 提前唤醒调度 Worker 立即发起一轮串行核对。
// 多次并发调用自动合并，永不阻塞调用方。
func (h *Handle) Wakeup() {
	if h == nil || h.wakeup == nil {
		return
	}
	h.wakeup.Wakeup()
}

// Info 返回调度 Worker 注册到应用的元信息副本。
func (h *Handle) Info() application.PluginInfo {
	if h == nil {
		return application.PluginInfo{}
	}
	return clonePluginInfo(h.info)
}
