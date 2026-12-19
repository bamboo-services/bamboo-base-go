package scheduler

import (
	"errors"
	"testing"
	"time"
)

func TestAtRule(t *testing.T) {
	if _, err := At(time.Time{}); !errors.Is(err, ErrInvalidRule) {
		t.Fatalf("expected ErrInvalidRule for zero instant, got %v", err)
	}

	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("load tz: %v", err)
	}
	target := time.Date(2026, 12, 20, 9, 0, 3, 0, loc)
	rule, rErr := At(target)
	if rErr != nil {
		t.Fatalf("At failed: %v", rErr)
	}

	// 早于目标时刻：返回一次
	next, ok := rule.Next(target.Add(-time.Second))
	if !ok || !next.Equal(target) {
		t.Fatalf("expected (%v, true), got (%v, %v)", target, next, ok)
	}

	// 等于或晚于目标时刻：不再触发
	if _, ok := rule.Next(target); ok {
		t.Fatal("expected false at exact instant")
	}
	if _, ok := rule.Next(target.Add(time.Second)); ok {
		t.Fatal("expected false after instant")
	}

	// Preview 最多返回 1 项
	preview := Preview(rule, target.Add(-time.Minute), 5)
	if len(preview) != 1 || !preview[0].Equal(target) {
		t.Fatalf("unexpected preview: %v", preview)
	}
}

func TestEveryRule(t *testing.T) {
	if _, err := Every(0, time.Now().UTC()); !errors.Is(err, ErrInvalidRule) {
		t.Fatalf("expected ErrInvalidRule for 0 interval, got %v", err)
	}
	if _, err := Every(-time.Second, time.Now().UTC()); !errors.Is(err, ErrInvalidRule) {
		t.Fatalf("expected ErrInvalidRule for negative interval, got %v", err)
	}

	anchor := time.Date(2026, 12, 20, 9, 0, 3, 0, time.UTC)
	rule, rErr := Every(time.Hour, anchor)
	if rErr != nil {
		t.Fatalf("Every failed: %v", rErr)
	}

	// after 早于锚点：首个触发点为锚点本身
	next, ok := rule.Next(time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC))
	if !ok || !next.Equal(anchor) {
		t.Fatalf("expected %v, got %v (%v)", anchor, next, ok)
	}

	// 09:00:05 核对后，按固定锚点步进至 10:00:03（无漂移）
	next, ok = rule.Next(time.Date(2026, 12, 20, 9, 0, 5, 0, time.UTC))
	want := time.Date(2026, 12, 20, 10, 0, 3, 0, time.UTC)
	if !ok || !next.Equal(want) {
		t.Fatalf("expected %v, got %v (%v)", want, next, ok)
	}

	// 恰好命中锚点步点 10:00:03，应返回严格晚于的 11:00:03
	next, ok = rule.Next(want)
	want2 := time.Date(2026, 12, 20, 11, 0, 3, 0, time.UTC)
	if !ok || !next.Equal(want2) {
		t.Fatalf("expected %v, got %v (%v)", want2, next, ok)
	}

	// 跨越多轮延迟（例如休眠 3.5 小时），一步跳至严格晚于 after 的锚点时刻
	next, ok = rule.Next(time.Date(2026, 12, 20, 12, 30, 0, 0, time.UTC))
	want3 := time.Date(2026, 12, 20, 13, 0, 3, 0, time.UTC)
	if !ok || !next.Equal(want3) {
		t.Fatalf("expected %v, got %v (%v)", want3, next, ok)
	}

	preview := Preview(rule, time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC), 3)
	if len(preview) != 3 {
		t.Fatalf("expected 3 preview items, got %d", len(preview))
	}
	if !preview[0].Equal(anchor) || !preview[1].Equal(want) || !preview[2].Equal(want2) {
		t.Fatalf("unexpected preview sequence: %v", preview)
	}
}

func TestCronRule_ValidationRejections(t *testing.T) {
	badExprs := []struct {
		name string
		expr string
	}{
		{"empty", ""},
		{"six_fields_seconds", "0 0 9 * * *"},
		{"four_fields", "0 9 * *"},
		{"embedded_cron_tz", "CRON_TZ=Asia/Shanghai 0 9 * * 1-5"},
		{"embedded_tz", "TZ=UTC 0 9 * * 1-5"},
		{"embedded_cron_tz_lower", "cron_tz=UTC 0 9 * * *"},
		{"descriptor_every", "@every 5m"},
		{"descriptor_daily", "@daily"},
		{"descriptor_hourly", "@hourly"},
		{"invalid_minute", "61 9 * * *"},
		{"unreachable_feb_31", "0 0 31 2 *"},
	}

	for _, tc := range badExprs {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Cron(tc.expr, time.UTC); !errors.Is(err, ErrInvalidRule) {
				t.Fatalf("expected ErrInvalidRule for %q, got %v", tc.expr, err)
			}
		})
	}

	if _, err := Cron("0 9 * * *", nil); !errors.Is(err, ErrInvalidRule) {
		t.Fatalf("expected ErrInvalidRule for nil location, got %v", err)
	}
	if _, err := CronByZone("0 9 * * *", ""); !errors.Is(err, ErrInvalidRule) {
		t.Fatalf("expected ErrInvalidRule for empty tzName, got %v", err)
	}
	if _, err := CronByZone("0 9 * * *", "Local"); !errors.Is(err, ErrInvalidRule) {
		t.Fatalf("expected ErrInvalidRule for Local tzName, got %v", err)
	}
	if _, err := CronByZone("0 9 * * *", "Invalid/Zone"); !errors.Is(err, ErrInvalidRule) {
		t.Fatalf("expected ErrInvalidRule for invalid IANA tz, got %v", err)
	}
}

func TestCronRule_WeekdayAndPreviewMatchesRuntime(t *testing.T) {
	rule, err := CronByZone("0 9 * * 1-5", "Asia/Shanghai")
	if err != nil {
		t.Fatalf("CronByZone failed: %v", err)
	}

	loc, _ := time.LoadLocation("Asia/Shanghai")
	// 2026-12-18 为周五 10:00，下 3 次应为周一 12-21、周二 12-22、周三 12-23 的 09:00+08:00
	from := time.Date(2026, 12, 18, 10, 0, 0, 0, loc)
	preview := Preview(rule, from, 3)
	if len(preview) != 3 {
		t.Fatalf("expected 3 preview timestamps, got %d", len(preview))
	}

	wantDays := []int{21, 22, 23}
	cursor := from
	for i, day := range wantDays {
		want := time.Date(2026, 12, day, 9, 0, 0, 0, loc)
		if !preview[i].Equal(want) {
			t.Fatalf("preview[%d] = %v, want %v", i, preview[i], want)
		}
		runtimeNext, ok := rule.Next(cursor)
		if !ok || !runtimeNext.Equal(preview[i]) {
			t.Fatalf("runtime Next mismatch at %d: runtime=%v preview=%v", i, runtimeNext, preview[i])
		}
		cursor = runtimeNext
	}
}

func TestCronRule_DSTSpringForwardAndFallBack(t *testing.T) {
	nyLoc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load America/New_York: %v", err)
	}

	// 1. 夏令时前跳（Spring-Forward）：2026-03-08 02:00 直接跳到 03:00，02:30 当天不存在，必须跳过不补跑
	springRule, rErr := Cron("30 2 * * *", nyLoc)
	if rErr != nil {
		t.Fatalf("Cron spring-forward failed: %v", rErr)
	}
	fromSpring := time.Date(2026, 3, 8, 0, 0, 0, 0, nyLoc)
	springNext, ok := springRule.Next(fromSpring)
	if !ok {
		t.Fatal("expected next trigger after spring-forward day")
	}
	wantSpring := time.Date(2026, 3, 9, 2, 30, 0, 0, nyLoc)
	if !springNext.Equal(wantSpring) {
		t.Fatalf("spring-forward: got %v, want %v (must skip nonexistent 2026-03-08 02:30)", springNext, wantSpring)
	}

	// 2. 夏令时回拨（Fall-Back）：2026-11-01 01:30 出现两次（-04:00 EDT 与 -05:00 EST），
	//    须视为两个不同的 UTC 瞬间，且预览保留明确偏移。
	fallRule, rErr := Cron("30 1 * * *", nyLoc)
	if rErr != nil {
		t.Fatalf("Cron fall-back failed: %v", rErr)
	}
	fromFall := time.Date(2026, 11, 1, 0, 0, 0, 0, nyLoc)
	preview := Preview(fallRule, fromFall, 3)
	if len(preview) != 3 {
		t.Fatalf("expected 3 fall-back previews, got %d", len(preview))
	}

	wantUTC1 := time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC) // 01:30 -04:00 EDT
	wantUTC2 := time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC) // 01:30 -05:00 EST
	wantUTC3 := time.Date(2026, 11, 2, 6, 30, 0, 0, time.UTC) // 次日 01:30 -05:00 EST

	if !preview[0].UTC().Equal(wantUTC1) {
		t.Fatalf("fall-back[0]: got %v (UTC %v), want UTC %v", preview[0], preview[0].UTC(), wantUTC1)
	}
	if !preview[1].UTC().Equal(wantUTC2) {
		t.Fatalf("fall-back[1]: got %v (UTC %v), want UTC %v", preview[1], preview[1].UTC(), wantUTC2)
	}
	if !preview[2].UTC().Equal(wantUTC3) {
		t.Fatalf("fall-back[2]: got %v (UTC %v), want UTC %v", preview[2], preview[2].UTC(), wantUTC3)
	}

	_, off0 := preview[0].Zone()
	_, off1 := preview[1].Zone()
	if off0 == off1 {
		t.Fatalf("expected distinct DST offsets for fall-back pair, both got %d", off0)
	}
}
