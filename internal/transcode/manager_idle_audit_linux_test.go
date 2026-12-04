//go:build linux

package transcode

import (
	"testing"
	"time"
)

func TestManagerThrottleSkipsRecentlyAuditedCompletedJobs(t *testing.T) {
	m := newJobLockingManager(t)
	job := addJobLockingOutput(t, m, 1, false)
	if _, _, err := m.cache.FinalizePlanJob(job.record.ID, job.record.Spec.Plan); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	job.finished = true
	job.running = false
	job.ready = true
	job.record.State = "completed"
	m.mu.Unlock()

	m.maintainJobsWithThrottle(true, true)
	m.mu.Lock()
	firstAudit := job.lastAuditAt
	m.mu.Unlock()
	if firstAudit.IsZero() {
		t.Fatal("completed job did not record lastAuditAt after clean audit")
	}

	time.Sleep(15 * time.Millisecond)
	m.maintainJobsWithThrottle(true, true)
	m.mu.Lock()
	secondAudit := job.lastAuditAt
	m.mu.Unlock()
	if !secondAudit.Equal(firstAudit) {
		t.Fatalf("throttled maintenance re-audited settled completed job: first=%v second=%v", firstAudit, secondAudit)
	}

	// Expire the throttle window and confirm the completed job is audited again.
	m.mu.Lock()
	job.lastAuditAt = time.Now().Add(-completedCacheAuditInterval - time.Second)
	m.mu.Unlock()
	m.maintainJobsWithThrottle(true, true)
	m.mu.Lock()
	thirdAudit := job.lastAuditAt
	m.mu.Unlock()
	if !thirdAudit.After(firstAudit) {
		t.Fatalf("expired completed job was not re-audited: first=%v third=%v", firstAudit, thirdAudit)
	}
}
