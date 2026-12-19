package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/bamboo-services/bamboo-base-go/application/v2"
)

func TestMemorySource_ClaimAndBackwardsClockProtection(t *testing.T) {
	base := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	anchor := time.Date(2026, 12, 20, 9, 0, 3, 0, time.UTC)
	rule, err := Every(time.Hour, anchor)
	if err != nil {
		t.Fatalf("Every failed: %v", err)
	}

	ms := NewMemorySource()
	if err := ms.AddJob(Job{ID: "hourly_03", Rule: rule, TargetKey: "comp_a"}, base); err != nil {
		t.Fatalf("AddJob failed: %v", err)
	}

	// 09:00:00 未到点
	items, err := ms.ClaimDue(context.Background(), base, 10)
	if err != nil || len(items) != 0 {
		t.Fatalf("expected 0 items at 09:00:00, got %d (err=%v)", len(items), err)
	}

	// 09:00:05 认领 09:00:03 这一轮，游标推进至 10:00:03
	t05 := time.Date(2026, 12, 20, 9, 0, 5, 0, time.UTC)
	items, err = ms.ClaimDue(context.Background(), t05, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("expected 1 item at 09:00:05, got %d (err=%v)", len(items), err)
	}
	if !items[0].Fire.ScheduledAt.Equal(anchor) {
		t.Fatalf("ScheduledAt = %v, want %v", items[0].Fire.ScheduledAt, anchor)
	}
	if !items[0].Fire.TriggeredAt.Equal(t05) {
		t.Fatalf("TriggeredAt = %v, want %v", items[0].Fire.TriggeredAt, t05)
	}

	wantNext := time.Date(2026, 12, 20, 10, 0, 3, 0, time.UTC)
	nextAt, ok := ms.NextRun("hourly_03")
	if !ok || !nextAt.Equal(wantNext) {
		t.Fatalf("NextRun = (%v, %v), want (%v, true)", nextAt, ok, wantNext)
	}

	// 09:00:10 不再重复认领
	t10 := time.Date(2026, 12, 20, 9, 0, 10, 0, time.UTC)
	items, err = ms.ClaimDue(context.Background(), t10, 10)
	if err != nil || len(items) != 0 {
		t.Fatalf("expected 0 items at 09:00:10, got %d (err=%v)", len(items), err)
	}

	// 时钟回拨至 09:00:04 或 08:55:00：游标绝不倒拨，不重触发
	for _, back := range []time.Time{
		time.Date(2026, 12, 20, 9, 0, 4, 0, time.UTC),
		time.Date(2026, 12, 20, 8, 55, 0, 0, time.UTC),
	} {
		items, err = ms.ClaimDue(context.Background(), back, 10)
		if err != nil || len(items) != 0 {
			t.Fatalf("expected 0 items on backwards clock %v, got %d (err=%v)", back, len(items), err)
		}
		gotNext, ok := ms.NextRun("hourly_03")
		if !ok || !gotNext.Equal(wantNext) {
			t.Fatalf("cursor rewound on backwards clock %v: got %v, want %v", back, gotNext, wantNext)
		}
	}
}

func TestMemorySource_OneShotAndLimitOrderingAndIdempotentRecord(t *testing.T) {
	base := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	r1, _ := At(base.Add(2 * time.Second))
	r2, _ := At(base.Add(1 * time.Second))

	ms := NewMemorySource()
	if err := ms.AddJob(Job{ID: "job_b", Rule: r1, TargetKey: "comp_b"}, base); err != nil {
		t.Fatalf("AddJob b: %v", err)
	}
	if err := ms.AddJob(Job{ID: "job_a", Rule: r2, TargetKey: "comp_a"}, base); err != nil {
		t.Fatalf("AddJob a: %v", err)
	}

	// limit=1 仅认领最早到期的 job_a，job_b 留到下轮
	items, err := ms.ClaimDue(context.Background(), base.Add(5*time.Second), 1)
	if err != nil || len(items) != 1 || items[0].Fire.ScheduleID != "job_a" {
		t.Fatalf("expected [job_a], got %+v (err=%v)", items, err)
	}
	if _, ok := ms.NextRun("job_a"); ok {
		t.Fatal("one-shot job_a should have no next run after claim")
	}

	items2, err := ms.ClaimDue(context.Background(), base.Add(5*time.Second), 1)
	if err != nil || len(items2) != 1 || items2[0].Fire.ScheduleID != "job_b" {
		t.Fatalf("expected [job_b], got %+v (err=%v)", items2, err)
	}

	// Record 按 (RunID, AttemptNo) 幂等
	obs1 := Observation{Fire: items[0].Fire, Dispatched: true, Outcome: application.OutcomeSuccess}
	obs2 := Observation{Fire: items[0].Fire, Dispatched: true, Outcome: application.OutcomeFailed}
	if err := ms.Record(context.Background(), obs1); err != nil {
		t.Fatalf("Record 1: %v", err)
	}
	if err := ms.Record(context.Background(), obs2); err != nil {
		t.Fatalf("Record 2: %v", err)
	}
	all := ms.Observations()
	if len(all) != 1 || all[0].Outcome != application.OutcomeFailed {
		t.Fatalf("expected idempotent 1 observation updated, got %+v", all)
	}
}
