package tasks

import (
	"testing"
	"time"
)

func TestManagerNextDelayClampsWhenScheduleThrottled(t *testing.T) {
	m := &Manager{
		options: ManagerOptions{
			ReconcileInterval: defaultReconcileInterval,
		},
		nextScheduleAttempt: time.Now().Add(minimumScheduleRetry),
		scheduleThrottled:   true,
	}
	delay := m.nextDelay()
	if delay <= 0 || delay > minimumScheduleRetry {
		t.Fatalf("nextDelay() = %v while scheduleThrottled, want (0, %v]", delay, minimumScheduleRetry)
	}
	m.scheduleThrottled = false
	if idleDelay := m.nextDelay(); idleDelay != defaultReconcileInterval {
		t.Fatalf("nextDelay() = %v when idle, want %v", idleDelay, defaultReconcileInterval)
	}
}
