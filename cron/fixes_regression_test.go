package cron

import (
	"errors"
	"testing"
	"time"

	"xbot/storage/common"
)

func TestNextCronTime_DSTFallBackNoInfiniteLoop(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("timezone America/New_York unavailable: %v", err)
	}

	// 2026-11-01 is US DST fall-back day (01:59 EDT -> 01:00 EST).
	// Starting at 00:30 EDT and searching for 03:00 must advance past the
	// repeated 01:00 hour without spinning forever.
	now := time.Date(2026, 11, 1, 0, 30, 0, 0, loc)

	done := make(chan time.Time, 1)
	errCh := make(chan error, 1)
	go func() {
		got, err := nextCronTime("0 3 * * *", now)
		if err != nil {
			errCh <- err
			return
		}
		done <- got
	}()

	select {
	case err := <-errCh:
		t.Fatalf("nextCronTime failed: %v", err)
	case got := <-done:
		want := time.Date(2026, 11, 1, 3, 0, 0, 0, loc)
		if !got.Equal(want) {
			t.Fatalf("nextCronTime DST fall-back = %s, want %s", got.Format(time.RFC3339), want.Format(time.RFC3339))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("nextCronTime entered an infinite loop on DST fall-back day")
	}
}

func TestParseCronField_StrictAtoiAndSunday7(t *testing.T) {
	// Trailing garbage must be rejected (old fmt.Sscanf silently accepted "5abc").
	for _, bad := range []string{"5abc * * * *", "0 1-5x * * *", "*/2x * * * *", "0 0 * * 8"} {
		if err := ValidateCronExpr(bad); err == nil {
			t.Errorf("expected invalid cron expr %q to be rejected", bad)
		}
	}

	// dow == 7 must be accepted and treated identically to 0 (Sunday).
	// Sat 2026-09-05 10:00 -> next Sunday is 2026-09-06 09:00.
	sat := time.Date(2026, 9, 5, 10, 0, 0, 0, time.UTC)
	got7, err := nextCronTime("0 9 * * 7", sat)
	if err != nil {
		t.Fatalf("dow=7 should be valid: %v", err)
	}
	got0, err := nextCronTime("0 9 * * 0", sat)
	if err != nil {
		t.Fatalf("dow=0 should be valid: %v", err)
	}
	if !got7.Equal(got0) || got7.Weekday() != time.Sunday {
		t.Fatalf("dow=7 (%s) must equal dow=0 (%s) on Sunday", got7, got0)
	}
}

type failingCronStore struct {
	jobs      []*common.CronJob
	failWrite bool
}

func (f *failingCronStore) AddJob(job *common.CronJob) error { return nil }
func (f *failingCronStore) RemoveJob(id string) error {
	if f.failWrite {
		return errors.New("db write error")
	}
	return nil
}
func (f *failingCronStore) GetJob(id string) (*common.CronJob, error)          { return nil, nil }
func (f *failingCronStore) ListJobs() ([]*common.CronJob, error)               { return f.jobs, nil }
func (f *failingCronStore) ListJobsBySender(string) ([]*common.CronJob, error) { return f.jobs, nil }
func (f *failingCronStore) ListJobsByChannelChatID(string, string) ([]*common.CronJob, error) {
	return f.jobs, nil
}
func (f *failingCronStore) ListAllJobs() ([]*common.CronJob, error) { return f.jobs, nil }
func (f *failingCronStore) UpdateNextRun(id string, nextRun time.Time) error {
	if f.failWrite {
		return errors.New("db write error")
	}
	return nil
}
func (f *failingCronStore) UpdateLastTrigger(id string, lastTrigger time.Time) error { return nil }
func (f *failingCronStore) MigrateFromJSON(string) error                             { return nil }

func TestCheckAndFire_DBFailureSkipsCallback(t *testing.T) {
	now := time.Now()
	store := &failingCronStore{
		failWrite: true,
		jobs: []*common.CronJob{
			{ID: "oneshot_fail", Message: "m1", OneShot: true, NextRun: now.Add(-time.Second)},
			{ID: "interval_fail", Message: "m2", EverySeconds: 60, NextRun: now.Add(-time.Second)},
		},
	}
	s := NewScheduler(store)
	fired := 0
	s.SetNotifyCronFunc(func(_, _, _, _ string) {
		fired++
	})

	s.checkAndFire(now)
	if fired != 0 {
		t.Fatalf("expected 0 callbacks when DB update/remove fails, got %d", fired)
	}
}

func TestSchedulerStop_WaitsCleanly(t *testing.T) {
	store := &failingCronStore{}
	s := NewScheduler(store)
	s.StartDelayed(10 * time.Second)
	s.Stop()
	// Second Stop must be idempotent.
	s.Stop()
}
