package cron

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	log "xbot/logger"
	"xbot/storage"
	"xbot/storage/common"
)

// InjectFunc is the function type for injecting messages into the agent.
// Deprecated: use NotifyCronFunc for the unified bg notification pipeline.
type InjectFunc func(channel, chatID, senderID, content string)

// NotifyCronFunc pushes a cron fired notification into the background notification
// pipeline (BgTaskManager.NotifyCh). When set, cron triggers reuse the same
// busy/idle routing as bg task completions.
type NotifyCronFunc func(channel, chatID, senderID, message string)

// Scheduler manages the cron job scheduling loop.
// Cron jobs are fired via NotifyCronFunc through the bg notification pipeline,
// reusing the same routing as bg task completions (busy → tool message, idle → user message).
type Scheduler struct {
	cronSvc      storage.CronStore
	injectFunc   InjectFunc     // deprecated, kept for tests
	notifyCronFn NotifyCronFunc // preferred: unified bg notification pipeline
	stopCh       chan struct{}
	once         sync.Once
	wg           sync.WaitGroup
	running      bool
	mu           sync.Mutex
}

// NewScheduler creates a new Scheduler
func NewScheduler(cronSvc storage.CronStore) *Scheduler {
	return &Scheduler{
		cronSvc: cronSvc,
		stopCh:  make(chan struct{}),
	}
}

// SetInjectFunc sets the message injection function
func (s *Scheduler) SetInjectFunc(fn InjectFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.injectFunc = fn
}

// SetNotifyCronFunc sets the function that pushes cron notifications into the
// bg notification pipeline. When set, cron triggers reuse the same busy/idle
// routing as bg task completions.
func (s *Scheduler) SetNotifyCronFunc(fn NotifyCronFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notifyCronFn = fn
}

// Start starts the scheduler loop
func (s *Scheduler) Start() {
	s.once.Do(func() {
		s.mu.Lock()
		s.running = true
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.runLoop()
		}()
		log.Info("Cron scheduler started")
	})
}

// StartDelayed starts the scheduler after a delay, first cleaning up expired jobs
// This is useful when the scheduler needs to wait for other initialization (like tool indexing)
func (s *Scheduler) StartDelayed(delay time.Duration) {
	s.once.Do(func() {
		s.mu.Lock()
		s.running = true
		s.mu.Unlock()

		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			// Wait for the delay, but allow Stop() to interrupt
			log.WithField("delay", delay).Info("Cron scheduler waiting before start")
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-s.stopCh:
				timer.Stop()
				s.mu.Lock()
				s.running = false
				s.mu.Unlock()
				log.Info("Cron scheduler stopped during delay")
				return
			}

			// Clean up expired jobs before first tick
			s.cleanupExpiredJobs()

			log.Info("Cron scheduler started after delay")
			s.runLoop()
		}()
	})
}

// cleanupExpiredJobs removes or updates expired jobs on startup
func (s *Scheduler) cleanupExpiredJobs() {
	now := time.Now()
	jobs, err := s.cronSvc.ListAllJobs()
	if err != nil {
		log.WithError(err).Error("Failed to list cron jobs during cleanup")
		return
	}

	cleaned := 0
	for _, job := range jobs {
		if job.OneShot && job.NextRun.Before(now) {
			if job.DelaySeconds > 0 {
				// delay_seconds one-shot jobs represent relative time ("N seconds from
				// creation"). If expired during downtime, keep them so checkAndFire
				// triggers immediately on the first tick — the user expected them to
				// fire eventually, not be silently dropped.
				log.WithFields(log.Fields{
					"job_id":   job.ID,
					"next_run": job.NextRun,
				}).Info("Preserving expired delay_seconds one-shot job for immediate fire")
				continue
			}
			// At-based one-shot jobs: the scheduled moment has passed.
			// Remove them (matching traditional cron catch-up semantics).
			if err := s.cronSvc.RemoveJob(job.ID); err != nil {
				log.WithError(err).WithField("job_id", job.ID).Warn("Failed to remove expired one-shot job")
			} else {
				log.WithFields(log.Fields{
					"job_id":   job.ID,
					"next_run": job.NextRun,
				}).Info("Removed expired one-shot cron job on startup")
				cleaned++
			}
		} else if !job.OneShot && job.NextRun.Before(now) {
			// For recurring jobs with expired next_run, recalculate next run
			var nextRun time.Time
			var err error

			if job.EverySeconds > 0 {
				// Simple interval: calculate next run from now
				nextRun = now.Add(time.Duration(job.EverySeconds) * time.Second)
			} else if job.CronExpr != "" {
				// Cron expression: calculate next run from now
				nextRun, err = nextCronTime(job.CronExpr, now)
				if err != nil {
					log.WithError(err).WithField("job_id", job.ID).Warn("Failed to calculate next cron time, removing job")
					if remErr := s.cronSvc.RemoveJob(job.ID); remErr != nil {
						log.WithError(remErr).WithField("job_id", job.ID).Warn("Failed to remove invalid cron job")
					} else {
						cleaned++
					}
					continue
				}
			} else {
				continue
			}

			if err := s.cronSvc.UpdateNextRun(job.ID, nextRun); err != nil {
				log.WithError(err).WithField("job_id", job.ID).Warn("Failed to update expired recurring job")
			} else {
				log.WithFields(log.Fields{
					"job_id":   job.ID,
					"old_next": job.NextRun,
					"new_next": nextRun,
				}).Info("Updated expired recurring cron job on startup")
				cleaned++
			}
		}
	}

	if cleaned > 0 {
		log.WithField("count", cleaned).Info("Cleaned up expired cron jobs on startup")
	}
}

// Stop stops the scheduler and waits for any in-flight tick to finish.
func (s *Scheduler) Stop() {
	s.mu.Lock()
	if s.running {
		select {
		case <-s.stopCh:
			// already closed
		default:
			close(s.stopCh)
		}
		s.running = false
	}
	s.mu.Unlock()
	s.wg.Wait()
}

// runLoop is the main scheduling loop
func (s *Scheduler) runLoop() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-s.stopCh:
			log.Info("Cron scheduler stopped")
			return
		case now := <-ticker.C:
			s.checkAndFire(now)
		}
	}
}

// checkAndFire checks for due jobs and fires them
func (s *Scheduler) checkAndFire(now time.Time) {
	s.mu.Lock()
	notifyCronFn := s.notifyCronFn
	injectFunc := s.injectFunc
	s.mu.Unlock()

	if notifyCronFn == nil && injectFunc == nil {
		return
	}

	jobs, err := s.cronSvc.ListAllJobs()
	if err != nil {
		log.WithError(err).Error("Failed to list cron jobs")
		return
	}

	for _, job := range jobs {
		if now.Before(job.NextRun) {
			continue
		}

		if job.OneShot && job.LastTrigger != nil {
			continue
		}

		if job.LastTrigger != nil && now.Sub(*job.LastTrigger) < time.Second {
			log.WithFields(log.Fields{
				"job_id":       job.ID,
				"last_trigger": job.LastTrigger,
			}).Warn("Cron job triggered too recently, skipping")
			continue
		}

		// Persist schedule advancement BEFORE invoking the callback so that a DB
		// failure never causes repeated fire storms on subsequent ticks.
		if job.OneShot {
			if err := s.cronSvc.RemoveJob(job.ID); err != nil {
				log.WithError(err).WithField("job_id", job.ID).Error("Failed to remove one-shot job; skipping fire to prevent duplicate triggers")
				continue
			}
		} else if job.EverySeconds > 0 {
			// Update next run for interval jobs.
			// Base next_run on the scheduled time (job.NextRun), not the actual
			// fire time (now), to prevent accumulated drift when the 5s ticker
			// fires slightly late. If multiple intervals were missed, advance
			// forward until we reach a future time.
			interval := time.Duration(job.EverySeconds) * time.Second
			nextRun := job.NextRun.Add(interval)
			for !nextRun.After(now) {
				nextRun = nextRun.Add(interval)
			}
			if err := s.cronSvc.UpdateNextRun(job.ID, nextRun); err != nil {
				log.WithError(err).WithField("job_id", job.ID).Error("Failed to update interval job; skipping fire to prevent duplicate triggers")
				continue
			}
			if err := s.cronSvc.UpdateLastTrigger(job.ID, now); err != nil {
				log.WithError(err).WithField("job_id", job.ID).Warn("Failed to update last trigger time")
			}
		} else if job.CronExpr != "" {
			// Calculate next run for cron expression jobs
			next, err := nextCronTime(job.CronExpr, now)
			if err != nil {
				log.WithError(err).WithField("job_id", job.ID).Error("Failed to calculate next cron time, removing job")
				_ = s.cronSvc.RemoveJob(job.ID)
				continue
			}
			if err := s.cronSvc.UpdateNextRun(job.ID, next); err != nil {
				log.WithError(err).WithField("job_id", job.ID).Error("Failed to update cron job; skipping fire to prevent duplicate triggers")
				continue
			}
			if err := s.cronSvc.UpdateLastTrigger(job.ID, now); err != nil {
				log.WithError(err).WithField("job_id", job.ID).Warn("Failed to update last trigger time")
			}
		} else {
			if err := s.cronSvc.UpdateLastTrigger(job.ID, now); err != nil {
				log.WithError(err).WithField("job_id", job.ID).Warn("Failed to update last trigger time")
			}
		}

		log.WithFields(log.Fields{
			"job_id":  job.ID,
			"channel": job.Channel,
			"chat_id": job.ChatID,
		}).Info("Cron job fired")

		if notifyCronFn != nil {
			notifyCronFn(job.Channel, job.ChatID, job.SenderID, job.Message)
		} else {
			injectFunc(job.Channel, job.ChatID, job.SenderID, job.Message)
		}
	}
}

// CalculateNextRun calculates the next run time for a job
func CalculateNextRun(job *common.CronJob, now time.Time) (time.Time, error) {
	if job.At != "" {
		t, err := time.ParseInLocation("2006-01-02T15:04:05", job.At, time.Local)
		if err != nil {
			t, err = time.Parse(time.RFC3339, job.At)
			if err != nil {
				return time.Time{}, fmt.Errorf("invalid datetime %q: use ISO format like 2026-02-12T10:30:00", job.At)
			}
		}
		return t, nil
	}
	if job.DelaySeconds > 0 {
		return now.Add(time.Duration(job.DelaySeconds) * time.Second), nil
	}
	if job.EverySeconds > 0 {
		return now.Add(time.Duration(job.EverySeconds) * time.Second), nil
	}
	if job.CronExpr != "" {
		return nextCronTime(job.CronExpr, now)
	}
	return time.Time{}, fmt.Errorf("no schedule specified")
}

// ===== Simple cron expression parser (5 fields: min hour dom mon dow) =====

// ValidateCronExpr pre-validates a cron expression format
func ValidateCronExpr(expr string) error {
	_, err := nextCronTime(expr, time.Now())
	return err
}

// nextCronTime calculates the next trigger time for a cron expression after now
func nextCronTime(expr string, now time.Time) (time.Time, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return time.Time{}, fmt.Errorf("cron expression must have exactly 5 fields (min hour dom mon dow), got %d", len(fields))
	}

	minuteSet, err := parseCronField(fields[0], 0, 59)
	if err != nil {
		return time.Time{}, fmt.Errorf("minute field: %w", err)
	}
	hourSet, err := parseCronField(fields[1], 0, 23)
	if err != nil {
		return time.Time{}, fmt.Errorf("hour field: %w", err)
	}
	domSet, err := parseCronField(fields[2], 1, 31)
	if err != nil {
		return time.Time{}, fmt.Errorf("day-of-month field: %w", err)
	}
	monSet, err := parseCronField(fields[3], 1, 12)
	if err != nil {
		return time.Time{}, fmt.Errorf("month field: %w", err)
	}
	dowSet, err := parseCronField(fields[4], 0, 7)
	if err != nil {
		return time.Time{}, fmt.Errorf("day-of-week field: %w", err)
	}
	if dowSet[7] {
		dowSet[0] = true
		delete(dowSet, 7)
	}

	// Start searching from now+1 minute, max 4 years
	t := now.Truncate(time.Minute).Add(time.Minute)
	limit := t.Add(4 * 365 * 24 * time.Hour)

	// Day-field semantics (Vixie cron): when BOTH day-of-month and day-of-week
	// are restricted (neither is "*"), a day matches if EITHER field hits (OR).
	// Otherwise the AND applies — but one side being "*" makes it a no-op there.
	domRestricted := !isFullCronSet(domSet, 1, 31)
	dowRestricted := !isFullCronSet(dowSet, 0, 6)

	for t.Before(limit) {
		if !monSet[int(t.Month())] {
			// Skip to next month
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, t.Location())
			continue
		}
		dayMatch := domSet[t.Day()] && dowSet[int(t.Weekday())]
		if domRestricted && dowRestricted {
			dayMatch = domSet[t.Day()] || dowSet[int(t.Weekday())]
		}
		if !dayMatch {
			prev := t
			next := t.AddDate(0, 0, 1)
			next = time.Date(next.Year(), next.Month(), next.Day(), 0, 0, 0, 0, next.Location())
			for !next.After(prev) {
				next = next.Add(time.Hour)
			}
			t = next
			continue
		}
		if !hourSet[t.Hour()] {
			// Advance past the current hour, guarding against DST fall-back where
			// time.Date maps the repeated local hour back to the earlier offset
			// (which would otherwise spin forever at next <= prev).
			prev := t
			next := t.Add(time.Hour)
			next = time.Date(next.Year(), next.Month(), next.Day(), next.Hour(), 0, 0, 0, next.Location())
			for !next.After(prev) {
				next = next.Add(time.Hour)
			}
			t = next
			continue
		}
		if !minuteSet[t.Minute()] {
			t = t.Add(time.Minute)
			continue
		}
		return t, nil
	}
	return time.Time{}, fmt.Errorf("no next run found within 4 years")
}

// isFullCronSet reports whether every value in [min, max] is allowed — i.e.
// the parsed cron field was "*" (unrestricted). Used for the Vixie day-field
// OR rule: OR applies only when BOTH dom and dow are restricted.
func isFullCronSet(set map[int]bool, min, max int) bool {
	for v := min; v <= max; v++ {
		if !set[v] {
			return false
		}
	}
	return true
}

// parseCronField parses a single cron field and returns a set of allowed values
func parseCronField(field string, min, max int) (map[int]bool, error) {
	result := make(map[int]bool)
	parts := strings.Split(field, ",")
	for _, part := range parts {
		if err := parseCronPart(part, min, max, result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func parseCronPart(part string, min, max int, result map[int]bool) error {
	// Handle step: */n or range/n
	step := 1
	if idx := strings.Index(part, "/"); idx >= 0 {
		s, err := strconv.Atoi(part[idx+1:])
		if err != nil || s <= 0 {
			return fmt.Errorf("invalid step in %q", part)
		}
		step = s
		part = part[:idx]
	}

	if part == "*" {
		for i := min; i <= max; i += step {
			result[i] = true
		}
		return nil
	}

	// Range: a-b
	if idx := strings.Index(part, "-"); idx >= 0 {
		a, err := strconv.Atoi(part[:idx])
		if err != nil {
			return fmt.Errorf("invalid range start in %q", part)
		}
		b, err := strconv.Atoi(part[idx+1:])
		if err != nil {
			return fmt.Errorf("invalid range end in %q", part)
		}
		if a < min || b > max || a > b {
			return fmt.Errorf("range %d-%d out of bounds [%d,%d]", a, b, min, max)
		}
		for i := a; i <= b; i += step {
			result[i] = true
		}
		return nil
	}

	// Single value
	v, err := strconv.Atoi(part)
	if err != nil {
		return fmt.Errorf("invalid value %q", part)
	}
	if v < min || v > max {
		return fmt.Errorf("value %d out of bounds [%d,%d]", v, min, max)
	}
	if step > 1 {
		for i := v; i <= max; i += step {
			result[i] = true
		}
	} else {
		result[v] = true
	}
	return nil
}
