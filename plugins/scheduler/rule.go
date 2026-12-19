package scheduler

import (
	"fmt"
	"strings"
	"time"

	"github.com/bamboo-services/bamboo-base-go/foundation/v2/apperr"
	"github.com/robfig/cron/v3"
)

// Rule 定义时间计划的下次触发时刻计算规则。
// 预览（[Preview]）与运行时游标推进共用同一 [Rule.Next] 实现，保证口径完全一致。
type Rule interface {
	// Next 计算严格晚于 after 的下一次触发时刻。
	// 若规则不存在后续触发时刻（例如一次性计划已触发或过点），返回零值时间与 false。
	Next(after time.Time) (time.Time, bool)
	// String 返回规则的可读规范表达。
	String() string
}

// intervalRule 供调度器装配期校验固定间隔规则是否短于 PollInterval。
type intervalRule interface {
	Rule
	intervalDuration() time.Duration
	withAnchor(anchor time.Time) Rule
	hasAnchor() bool
}

// Preview 基于给定规则从 from 开始连续预览最多 count 次未来触发时刻。
// 与运行时游标推进复用同一 [Rule.Next] 实现；若 rule 为 nil 或 count <= 0 返回 nil。
func Preview(rule Rule, from time.Time, count int) []time.Time {
	if rule == nil || count <= 0 {
		return nil
	}
	results := make([]time.Time, 0, count)
	cursor := from
	for len(results) < count {
		next, ok := rule.Next(cursor)
		if !ok || next.IsZero() || !next.After(cursor) {
			break
		}
		results = append(results, next)
		cursor = next
	}
	return results
}

type atRule struct {
	instant time.Time
}

// At 构造一次性固定时刻触发规则。
// instant 必须为非零且带有明确时区偏移的时刻；当 after 早于 instant 时返回该时刻一次，之后返回 false。
func At(instant time.Time) (Rule, *apperr.Error) {
	if instant.IsZero() {
		return nil, lifecycleErr("scheduler: 一次性规则时刻不得为零值", fmt.Errorf("%w: At 时刻为零值", ErrInvalidRule))
	}
	if instant.Location() == nil {
		return nil, lifecycleErr("scheduler: 一次性规则必须包含明确时区", fmt.Errorf("%w: At 时刻缺少时区", ErrInvalidRule))
	}
	return &atRule{instant: instant}, nil
}

func (r *atRule) Next(after time.Time) (time.Time, bool) {
	if after.Before(r.instant) {
		return r.instant, true
	}
	return time.Time{}, false
}

func (r *atRule) String() string {
	return fmt.Sprintf("at(%s)", r.instant.Format(time.RFC3339Nano))
}

type everyRule struct {
	interval time.Duration
	anchor   time.Time
}

// Every 构造基于固定锚点的等间隔触发规则。
// interval 必须大于 0；当 anchor 非零时按精确锚点步长 anchor + k*interval > after 推进，
// 避免因轮询延迟累积时钟漂移；若 anchor 为零值，在内存源注册时以当前时刻为锚点，
// 独立调用 Next 时回退为 after + interval。
func Every(interval time.Duration, anchor time.Time) (Rule, *apperr.Error) {
	if interval <= 0 {
		return nil, lifecycleErr("scheduler: 固定间隔规则周期必须大于 0", fmt.Errorf("%w: Every 间隔 %v 非法", ErrInvalidRule, interval))
	}
	return &everyRule{
		interval: interval,
		anchor:   anchor,
	}, nil
}

func (r *everyRule) Next(after time.Time) (time.Time, bool) {
	if r.anchor.IsZero() {
		return after.Add(r.interval), true
	}
	if after.Before(r.anchor) {
		return r.anchor, true
	}
	elapsed := after.Sub(r.anchor)
	steps := elapsed/r.interval + 1
	next := r.anchor.Add(steps * r.interval)
	for !next.After(after) {
		next = next.Add(r.interval)
	}
	return next, true
}

func (r *everyRule) String() string {
	if r.anchor.IsZero() {
		return fmt.Sprintf("every(%s)", r.interval)
	}
	return fmt.Sprintf("every(%s, anchor=%s)", r.interval, r.anchor.Format(time.RFC3339Nano))
}

func (r *everyRule) intervalDuration() time.Duration {
	return r.interval
}

func (r *everyRule) hasAnchor() bool {
	return !r.anchor.IsZero()
}

func (r *everyRule) withAnchor(anchor time.Time) Rule {
	return &everyRule{
		interval: r.interval,
		anchor:   anchor,
	}
}

var strictFiveFieldParser = cron.NewParser(
	cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow,
)

type cronRule struct {
	expr  string
	loc   *time.Location
	sched *cron.SpecSchedule
}

// Cron 构造严格 5 段式（分、时、日、月、周）Cron 触发规则并绑定独立时区 loc。
//
// 校验约束：
//   - loc 不得为 nil；
//   - 拒绝 6 段秒级表达式；
//   - 拒绝在表达式中内嵌 CRON_TZ= 或 TZ=；
//   - 拒绝 @every、@daily、@hourly 等描述符；
//   - 拒绝在闰年日历上无任何合法触发点的不可能日期（如 2 月 31 日）。
func Cron(expr string, loc *time.Location) (Rule, *apperr.Error) {
	if loc == nil {
		return nil, lifecycleErr("scheduler: Cron 规则必须显式提供非空时区", fmt.Errorf("%w: loc 为 nil", ErrInvalidRule))
	}

	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return nil, lifecycleErr("scheduler: Cron 表达式不能为空", fmt.Errorf("%w: Cron 表达式为空", ErrInvalidRule))
	}

	upper := strings.ToUpper(trimmed)
	if strings.HasPrefix(upper, "CRON_TZ=") || strings.HasPrefix(upper, "TZ=") {
		return nil, lifecycleErr("scheduler: Cron 表达式禁止内嵌时区前缀，请通过独立时区参数传入", fmt.Errorf("%w: 禁止内嵌 CRON_TZ=/TZ=: %q", ErrInvalidRule, expr))
	}

	if strings.HasPrefix(trimmed, "@") {
		return nil, lifecycleErr("scheduler: Cron 表达式禁止使用描述符，请使用标准 5 段表达式", fmt.Errorf("%w: 禁止描述符 %q", ErrInvalidRule, expr))
	}

	fields := strings.Fields(trimmed)
	if len(fields) != 5 {
		return nil, lifecycleErr("scheduler: Cron 表达式必须严格包含 5 段（分 时 日 月 周）", fmt.Errorf("%w: 期望 5 段，实际 %d 段 (%q)", ErrInvalidRule, len(fields), expr))
	}

	canonical := strings.Join(fields, " ")
	parsed, err := strictFiveFieldParser.Parse(canonical)
	if err != nil {
		return nil, lifecycleErr("scheduler: Cron 表达式语法非法", fmt.Errorf("%w: 解析 %q 失败: %w", ErrInvalidRule, expr, err))
	}

	specSched, ok := parsed.(*cron.SpecSchedule)
	if !ok {
		return nil, lifecycleErr("scheduler: 不支持的 Cron 调度表类型", fmt.Errorf("%w: 无法转换为 SpecSchedule (%q)", ErrInvalidRule, expr))
	}
	specSched.Location = loc

	// 使用确定性闰年基点校验至少存在一个未来合法触发时刻，拒绝如 2 月 31 日等永不触发规则
	probe := time.Date(2024, time.January, 1, 0, 0, 0, 0, loc)
	if specSched.Next(probe).IsZero() {
		return nil, lifecycleErr("scheduler: Cron 规则无任何可用触发时刻", fmt.Errorf("%w: 表达式 %q 在日历上不可达", ErrInvalidRule, expr))
	}

	return &cronRule{
		expr:  canonical,
		loc:   loc,
		sched: specSched,
	}, nil
}

// CronByZone 按 IANA 时区名称（如 "Asia/Shanghai"、"America/New_York"、"UTC"）构造严格 5 段 Cron 规则。
// 拒绝空时区名、隐式 "Local" 及无法加载的非法时区名称。
func CronByZone(expr string, tzName string) (Rule, *apperr.Error) {
	tz := strings.TrimSpace(tzName)
	if tz == "" {
		return nil, lifecycleErr("scheduler: IANA 时区名不能为空", fmt.Errorf("%w: tzName 为空", ErrInvalidRule))
	}
	if strings.EqualFold(tz, "local") {
		return nil, lifecycleErr("scheduler: 禁止使用隐式 Local 时区，请显式传入 IANA 时区名", fmt.Errorf("%w: 禁止使用 Local 时区", ErrInvalidRule))
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, lifecycleErr("scheduler: 非法的 IANA 时区名", fmt.Errorf("%w: 加载时区 %q 失败: %w", ErrInvalidRule, tz, err))
	}
	return Cron(expr, loc)
}

func (r *cronRule) Next(after time.Time) (time.Time, bool) {
	next := r.sched.Next(after.In(r.loc))
	if next.IsZero() {
		return time.Time{}, false
	}
	return next.In(r.loc), true
}

func (r *cronRule) String() string {
	return fmt.Sprintf("cron(%s, tz=%s)", r.expr, r.loc.String())
}
