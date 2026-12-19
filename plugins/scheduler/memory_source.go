package scheduler

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/bamboo-services/bamboo-base-go/foundation/v2/apperr"
	"github.com/bamboo-services/bamboo-base-go/foundation/v2/ctxkey"
)

const defaultMaxMemoryObservations = 4096

type memoryJobEntry struct {
	id        string
	rule      Rule
	targetKey ctxkey.Key
	timeout   time.Duration
	revision  int64
	nextAt    time.Time
	hasNext   bool
}

type observationKey struct {
	runID     string
	attemptNo int
}

// MemorySource 是调度器默认的纯内存 [Source] 实现。
//
// 零 SQLite、零外部服务依赖，支持 [At]、[Every] 与 [Cron] 规则，
// 内置时钟回退游标保护与按 (RunID, AttemptNo) 幂等的组件执行结果记录。
// 所有导出方法均并发安全。
type MemorySource struct {
	mu           sync.Mutex
	jobs         map[string]*memoryJobEntry
	highWaterNow time.Time
	runSeq       uint64

	obsIndex map[observationKey]int
	obsOrder []observationKey
	obsStore []Observation
	maxObs   int
}

// NewMemorySource 创建一个空的纯内存调度源 [MemorySource]。
func NewMemorySource() *MemorySource {
	return &MemorySource{
		jobs:     make(map[string]*memoryJobEntry),
		obsIndex: make(map[observationKey]int),
		maxObs:   defaultMaxMemoryObservations,
	}
}

// AddJob 向内存调度源注册一条静态任务，并基于基准时刻 now 计算首个未来触发点。
//
// 若任务规则为未指定锚点的 [Every] 规则，将以 now（UTC）作为固定锚点；
// 若 now 为零值，自动使用当前系统 UTC 时刻。
func (m *MemorySource) AddJob(job Job, now time.Time) *apperr.Error {
	if job.ID == "" {
		return lifecycleErr("scheduler: 内存源任务 ID 不能为空", fmt.Errorf("%w: 任务 ID 为空", ErrInvalidJob))
	}
	if job.Rule == nil {
		return lifecycleErr("scheduler: 内存源任务规则不能为空", fmt.Errorf("%w: 任务 %q 缺少 Rule", ErrInvalidRule, job.ID))
	}
	if !job.TargetKey.IsValid() {
		return lifecycleErr("scheduler: 内存源任务目标组件键非法", fmt.Errorf("%w: 任务 %q TargetKey=%q 非法", ErrInvalidJob, job.ID, job.TargetKey))
	}
	if job.Timeout < 0 {
		return lifecycleErr("scheduler: 内存源任务超时不能为负数", fmt.Errorf("%w: 任务 %q Timeout=%v 非法", ErrInvalidJob, job.ID, job.Timeout))
	}

	baseNow := now.UTC()
	if now.IsZero() {
		baseNow = time.Now().UTC()
	}

	effectiveRule := job.Rule
	if ir, ok := job.Rule.(intervalRule); ok && !ir.hasAnchor() {
		effectiveRule = ir.withAnchor(baseNow)
	}

	next, hasNext := effectiveRule.Next(baseNow)
	var nextUTC time.Time
	if hasNext && !next.IsZero() {
		nextUTC = next.UTC()
	} else {
		hasNext = false
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if _, exists := m.jobs[job.ID]; exists {
		return lifecycleErr("scheduler: 内存源存在重复任务 ID", fmt.Errorf("%w: %q", ErrDuplicateJobID, job.ID))
	}

	m.jobs[job.ID] = &memoryJobEntry{
		id:        job.ID,
		rule:      effectiveRule,
		targetKey: job.TargetKey,
		timeout:   job.Timeout,
		revision:  1,
		nextAt:    nextUTC,
		hasNext:   hasNext,
	}
	return nil
}

// RemoveJob 从内存调度源中移除指定 scheduleID 的任务，返回是否存在并被移除。
func (m *MemorySource) RemoveJob(scheduleID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.jobs[scheduleID]; !exists {
		return false
	}
	delete(m.jobs, scheduleID)
	return true
}

// NextRun 查询指定任务当前游标的下次预定触发时刻（UTC）。
// 若任务不存在或无后续触发时刻（如一次性任务已触发），返回零值与 false。
func (m *MemorySource) NextRun(scheduleID string) (time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, exists := m.jobs[scheduleID]
	if !exists || !entry.hasNext {
		return time.Time{}, false
	}
	return entry.nextAt, true
}

// ClaimDue 原子认领在时刻 now 已到期的任务，最多返回 limit 条，按 (nextAt, ID) 升序稳定选取。
//
// 时钟回退保护：已推进的游标绝不因 now 回退而倒拨，避免重复认领已触发时点；
// 仅推进实际被认领任务的游标，超出 limit 的到期任务保留在下一轮核对认领。
func (m *MemorySource) ClaimDue(ctx context.Context, now time.Time, limit int) ([]ClaimedItem, *apperr.Error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, lifecycleErr("scheduler: 内存源认领任务时上下文已结束", ctx.Err())
	}
	if limit <= 0 {
		return nil, nil
	}

	nowUTC := now.UTC()

	m.mu.Lock()
	defer m.mu.Unlock()

	if nowUTC.After(m.highWaterNow) {
		m.highWaterNow = nowUTC
	}

	due := make([]*memoryJobEntry, 0)
	for _, entry := range m.jobs {
		if !entry.hasNext {
			continue
		}
		if !entry.nextAt.After(nowUTC) {
			due = append(due, entry)
		}
	}
	if len(due) == 0 {
		return nil, nil
	}

	sort.Slice(due, func(i, j int) bool {
		if !due[i].nextAt.Equal(due[j].nextAt) {
			return due[i].nextAt.Before(due[j].nextAt)
		}
		return due[i].id < due[j].id
	})

	if len(due) > limit {
		due = due[:limit]
	}

	claimed := make([]ClaimedItem, 0, len(due))
	for _, entry := range due {
		scheduledAt := entry.nextAt
		m.runSeq++
		runID := fmt.Sprintf("mem_%s_%d", entry.id, m.runSeq)
		triggerKey := fmt.Sprintf("time:%s:%d", entry.id, scheduledAt.UnixMilli())

		// 计算严格单调递增的游标推进基准：取 nowUTC、历史最高墙钟与本次 scheduledAt 中的最大值，
		// 确保时钟回退不会让游标倒走。
		cursorBase := nowUTC
		if m.highWaterNow.After(cursorBase) {
			cursorBase = m.highWaterNow
		}
		if scheduledAt.After(cursorBase) {
			cursorBase = scheduledAt
		}

		next, ok := entry.rule.Next(cursorBase)
		if !ok || next.IsZero() || !next.After(scheduledAt) {
			entry.hasNext = false
			entry.nextAt = time.Time{}
		} else {
			entry.nextAt = next.UTC()
			entry.hasNext = true
		}

		claimed = append(claimed, ClaimedItem{
			Fire: Fire{
				ScheduleID:  entry.id,
				RunID:       runID,
				AttemptNo:   1,
				Revision:    entry.revision,
				Source:      "time",
				TriggerKey:  triggerKey,
				ScheduledAt: scheduledAt,
				TriggeredAt: nowUTC,
			},
			TargetKey: entry.targetKey,
			Timeout:   entry.timeout,
		})
	}

	return claimed, nil
}

// Record 按 (Fire.RunID, Fire.AttemptNo) 幂等记录单次组件观察结果。
func (m *MemorySource) Record(ctx context.Context, obs Observation) *apperr.Error {
	if ctx != nil && ctx.Err() != nil {
		return lifecycleErr("scheduler: 内存源记录观察结果时上下文已结束", ctx.Err())
	}

	key := observationKey{
		runID:     obs.Fire.RunID,
		attemptNo: obs.Fire.AttemptNo,
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if idx, exists := m.obsIndex[key]; exists {
		m.obsStore[idx] = obs
		return nil
	}

	if m.maxObs > 0 && len(m.obsStore) >= m.maxObs {
		evictKey := m.obsOrder[0]
		delete(m.obsIndex, evictKey)
		m.obsOrder = m.obsOrder[1:]
		m.obsStore = m.obsStore[1:]
		for i, k := range m.obsOrder {
			m.obsIndex[k] = i
		}
	}

	idx := len(m.obsStore)
	m.obsStore = append(m.obsStore, obs)
	m.obsOrder = append(m.obsOrder, key)
	m.obsIndex[key] = idx
	return nil
}

// Observations 返回当前内存源已记录的全部观察结果快照副本。
func (m *MemorySource) Observations() []Observation {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.obsStore) == 0 {
		return nil
	}
	out := make([]Observation, len(m.obsStore))
	copy(out, m.obsStore)
	return out
}
