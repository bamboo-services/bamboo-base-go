package scheduler

import (
	"errors"

	"github.com/bamboo-services/bamboo-base-go/foundation/v2/apperr"
	"github.com/bamboo-services/bamboo-base-go/foundation/v2/control"
)

// 周期调度器错误哨兵，保留在 [*apperr.Error] 原因链中供 errors.Is 精确判定。
var (
	// ErrNoActivator 表示未显式注入 [application.Activator]，禁止启动调度器。
	ErrNoActivator = errors.New("scheduler: 未显式注入 application.Activator")

	// ErrInvalidConfig 表示调度器配置参数非法（如负的核对周期、非法组件键或冲突配置）。
	ErrInvalidConfig = errors.New("scheduler: 调度器配置非法")

	// ErrInvalidRule 表示时间规则构造参数非法（如非法 5 段 Cron、内嵌时区、描述符、非法时区或非正间隔）。
	ErrInvalidRule = errors.New("scheduler: 时间规则非法")

	// ErrInvalidJob 表示静态任务定义非法（如空 ID、缺少目标与工厂、或负超时）。
	ErrInvalidJob = errors.New("scheduler: 静态任务定义非法")

	// ErrDuplicateJobID 表示静态任务列表中存在重复的任务 ID。
	ErrDuplicateJobID = errors.New("scheduler: 存在重复的任务 ID")

	// ErrIntervalTooShort 表示固定间隔规则的周期短于应用级 PollInterval。
	ErrIntervalTooShort = errors.New("scheduler: 固定间隔规则周期短于调度器核对周期 PollInterval")

	// ErrSchedulerNotReady 表示调度器尚未完成 Start 初始化即被调用 Run。
	ErrSchedulerNotReady = errors.New("scheduler: 调度器尚未 Start 或 Start 失败")

	// ErrSchedulerStopping 表示调度器正在静默排空或停机，拒绝继续派发已认领项。
	ErrSchedulerStopping = errors.New("scheduler: 调度器正在静默排空或停机")

	// ErrInvalidActivatorResult 表示激活器未返回错误却返回了空的 RunHandle。
	ErrInvalidActivatorResult = errors.New("scheduler: 激活器返回了空的 RunHandle")
)

// lifecycleErr 将调度器配置、校验及生命周期失败原因归一为框架统一错误。
//
// 归一顺序与内核保持一致：
//   - 原因链中已存在 [*apperr.Error] 时沿用其错误码与描述并保留完整原因链；
//   - 取消与超时经 [control.Classify] 归一为控制类错误码（49900 / 50401），
//     原生 context 哨兵继续保留供 errors.Is 判定；
//   - 其余原因统一以专属错误码 [SchedulerError]（50042 / SCHEDULER_ERROR）兜底。
func lifecycleErr(msg apperr.ErrMessage, cause error) *apperr.Error {
	if apperr.IsNil(cause) {
		return nil
	}
	if structured := apperr.Find(cause); structured != nil {
		return apperr.From(&structured.Code, structured.ErrorMessage, cause)
	}
	if classified := control.Classify(cause, control.PhaseOperation); classified != nil {
		return apperr.New(&classified.Code, msg, cause)
	}
	return apperr.From(SchedulerError, msg, cause)
}
