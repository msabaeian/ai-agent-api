package storage

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "db", "test.db"), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func newSession(workdir string, browser bool) Session {
	return Session{ID: uuid.NewString(), Provider: "claude", NativeSessionID: uuid.NewString(), Model: "sonnet", Project: "p",
		WorkingDirectory: workdir, PermissionProfile: "readonly", PolicyVersion: "v1", BrowserEnabled: browser}
}

func newJob() Job { return Job{ID: uuid.NewString(), Prompt: "hi", TimeoutSeconds: 60} }

var ctx = context.Background()

func TestMigrationsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.db")
	for i := 0; i < 2; i++ {
		s, err := Open(path, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		v, _ := s.SchemaVersion(ctx)
		if v != 3 {
			t.Fatalf("version %d", v)
		}
		_ = s.Close()
	}
}

func TestCreateClaimFinish(t *testing.T) {
	s := openTest(t)
	sess := newSession("/w1", false)
	acc, err := s.CreateSessionWithJob(ctx, sess, newJob(), nil, 10)
	if err != nil || acc.Status != StatusQueued {
		t.Fatal(err, acc)
	}
	j, se, err := s.ClaimNext(ctx, 1)
	if err != nil || j == nil || j.ID != acc.JobID || se.ID != sess.ID || j.Status != StatusRunning || j.StartedAt == nil {
		t.Fatalf("claim: %v %+v", err, j)
	}
	if j2, _, _ := s.ClaimNext(ctx, 1); j2 != nil {
		t.Fatal("double claim")
	}
	in := int64(5)
	ok, err := s.FinishJob(ctx, j.ID, Finish{Status: StatusCompleted, Answer: "yes", InputTokens: &in})
	if err != nil || !ok {
		t.Fatal(err)
	}
	// Terminal states cannot be overwritten.
	if ok, _ := s.FinishJob(ctx, j.ID, Finish{Status: StatusFailed}); ok {
		t.Fatal("terminal overwritten")
	}
	got, _ := s.GetJob(ctx, j.ID)
	if got.Status != StatusCompleted || got.Result != "yes" || *got.InputTokens != 5 || got.OutputTokens != nil || got.FinishedAt == nil {
		t.Fatalf("job %+v", got)
	}
}

func TestSessionFIFOAndSingleActiveJob(t *testing.T) {
	s := openTest(t)
	sess := newSession("/w", false)
	a, _ := s.CreateSessionWithJob(ctx, sess, newJob(), nil, 10)
	b, _ := s.AddJob(ctx, sess.ID, newJob(), nil, 10)
	j, _, _ := s.ClaimNext(ctx, 1)
	if j.ID != a.JobID {
		t.Fatal("not FIFO")
	}
	if j2, _, _ := s.ClaimNext(ctx, 1); j2 != nil {
		t.Fatal("second job of the same session claimed while first is running")
	}
	_, _ = s.FinishJob(ctx, j.ID, Finish{Status: StatusCompleted})
	j, _, _ = s.ClaimNext(ctx, 1)
	if j == nil || j.ID != b.JobID || j.Sequence != 2 {
		t.Fatalf("second: %+v", j)
	}
}

func TestWorkspaceAndBrowserLocksSkipBlockedGroups(t *testing.T) {
	s := openTest(t)
	s1 := newSession("/shared", false)
	s2 := newSession("/shared", false)
	s3 := newSession("/other", true)
	s4 := newSession("/third", true)
	s5 := newSession("/fourth", false)
	for _, se := range []Session{s1, s2, s3, s4, s5} {
		if _, err := s.CreateSessionWithJob(ctx, se, newJob(), nil, 10); err != nil {
			t.Fatal(err)
		}
	}
	var claimed []string
	for {
		j, se, _ := s.ClaimNext(ctx, 1)
		if j == nil {
			break
		}
		claimed = append(claimed, se.ID)
	}
	// s1 (workspace /shared), s3 (browser slot), s5; s2 and s4 are skipped.
	if len(claimed) != 3 || claimed[0] != s1.ID || claimed[1] != s3.ID || claimed[2] != s5.ID {
		t.Fatalf("claimed %v", claimed)
	}
}

func TestQueueLimit(t *testing.T) {
	s := openTest(t)
	_, _ = s.CreateSessionWithJob(ctx, newSession("/a", false), newJob(), nil, 2)
	_, _ = s.CreateSessionWithJob(ctx, newSession("/b", false), newJob(), nil, 2)
	if _, err := s.CreateSessionWithJob(ctx, newSession("/c", false), newJob(), nil, 2); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("err = %v", err)
	}
}

func TestIdempotency(t *testing.T) {
	s := openTest(t)
	idem := &Idempotency{Key: "k1", Scope: "POST /sessions", RequestHash: "h1", Retention: time.Hour}
	a, err := s.CreateSessionWithJob(ctx, newSession("/a", false), newJob(), idem, 10)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.CreateSessionWithJob(ctx, newSession("/a", false), newJob(), idem, 10)
	if err != nil || !b.Replayed || b.JobID != a.JobID || b.SessionID != a.SessionID {
		t.Fatalf("replay: %+v %v", b, err)
	}
	changed := *idem
	changed.RequestHash = "h2"
	if _, err := s.CreateSessionWithJob(ctx, newSession("/a", false), newJob(), &changed, 10); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("conflict: %v", err)
	}
	// Expired keys are reusable.
	s.SetClock(func() time.Time { return time.Now().Add(2 * time.Hour) })
	c, err := s.CreateSessionWithJob(ctx, newSession("/a", false), newJob(), &changed, 10)
	if err != nil || c.Replayed {
		t.Fatalf("after expiry: %+v %v", c, err)
	}
}

func TestConcurrentClaimsAreExclusive(t *testing.T) {
	s := openTest(t)
	for i := 0; i < 20; i++ {
		_, _ = s.CreateSessionWithJob(ctx, newSession("/w"+uuid.NewString(), false), newJob(), nil, 100)
	}
	var mu sync.Mutex
	seen := map[string]int{}
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				j, _, err := s.ClaimNext(ctx, 1)
				if err != nil {
					t.Error(err)
					return
				}
				if j == nil {
					return
				}
				mu.Lock()
				seen[j.ID]++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(seen) != 20 {
		t.Fatalf("claimed %d distinct jobs", len(seen))
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("job %s claimed %d times", id, n)
		}
	}
}

func TestCancelPaths(t *testing.T) {
	s := openTest(t)
	sess := newSession("/w", false)
	a, _ := s.CreateSessionWithJob(ctx, sess, newJob(), nil, 10)
	b, _ := s.AddJob(ctx, sess.ID, newJob(), nil, 10)
	_, _, _ = s.ClaimNext(ctx, 1) // a running
	out, _ := s.RequestCancel(ctx, b.JobID)
	if out.Status != StatusCancelled || out.Signal {
		t.Fatalf("queued cancel: %+v", out)
	}
	out, _ = s.RequestCancel(ctx, a.JobID)
	if out.Status != StatusCancelling || !out.Signal {
		t.Fatalf("running cancel: %+v", out)
	}
	// Completion committed first wins over the pending cancel.
	ok, _ := s.FinishJob(ctx, a.JobID, Finish{Status: StatusCompleted})
	if !ok {
		t.Fatal("finish from cancelling")
	}
	out, _ = s.RequestCancel(ctx, a.JobID)
	if out.Status != StatusCompleted || out.Signal {
		t.Fatalf("terminal cancel: %+v", out)
	}
	if _, err := s.RequestCancel(ctx, uuid.NewString()); !errors.Is(err, ErrNotFound) {
		t.Fatal("unknown job")
	}
}

func TestRecoverInterruptedBlocksSession(t *testing.T) {
	s := openTest(t)
	sess := newSession("/w", false)
	_, _ = s.CreateSessionWithJob(ctx, sess, newJob(), nil, 10)
	queued, _ := s.AddJob(ctx, sess.ID, newJob(), nil, 10)
	j, _, _ := s.ClaimNext(ctx, 1)
	n, err := s.RecoverInterrupted(ctx)
	if err != nil || n != 1 {
		t.Fatal(n, err)
	}
	got, _ := s.GetJob(ctx, j.ID)
	if got.Status != StatusInterrupted {
		t.Fatal(got.Status)
	}
	se, _ := s.GetSession(ctx, sess.ID)
	if !se.Blocked {
		t.Fatal("session not blocked")
	}
	if j2, _, _ := s.ClaimNext(ctx, 1); j2 != nil {
		t.Fatal("dependent job ran on a blocked session")
	}
	if _, err := s.AddJob(ctx, sess.ID, newJob(), nil, 10); !errors.Is(err, ErrSessionBlocked) {
		t.Fatal("blocked session accepted new job")
	}
	if err := s.ResolveSession(ctx, sess.ID, false, ""); err != nil {
		t.Fatal(err)
	}
	j2, _, _ := s.ClaimNext(ctx, 1)
	if j2 == nil || j2.ID != queued.JobID {
		t.Fatal("queued job did not run after resolution")
	}
}

func TestNativeConfirmation(t *testing.T) {
	s := openTest(t)
	sess := newSession("/w", false)
	_, _ = s.CreateSessionWithJob(ctx, sess, newJob(), nil, 10)
	got, _ := s.GetSession(ctx, sess.ID)
	if got.NativeState != NativeReserved {
		t.Fatal(got.NativeState)
	}
	_ = s.ConfirmNativeSession(ctx, sess.ID, sess.NativeSessionID)
	got, _ = s.GetSession(ctx, sess.ID)
	if got.NativeState != NativeConfirmed {
		t.Fatal(got.NativeState)
	}
}

func TestBans(t *testing.T) {
	s := openTest(t)
	banned, _ := s.RecordFailure(ctx, "203.0.113.5", 2, time.Hour, "invalid token")
	if banned {
		t.Fatal("banned after one of two")
	}
	if b, _ := s.IsBanned(ctx, "203.0.113.5"); b {
		t.Fatal("banned too early")
	}
	banned, _ = s.RecordFailure(ctx, "203.0.113.5", 2, time.Hour, "invalid token")
	if !banned {
		t.Fatal("not banned")
	}
	if b, _ := s.IsBanned(ctx, "203.0.113.5"); !b {
		t.Fatal("ban not persisted")
	}
	s.SetClock(func() time.Time { return time.Now().Add(2 * time.Hour) })
	if b, _ := s.IsBanned(ctx, "203.0.113.5"); b {
		t.Fatal("ban did not expire")
	}
	list, _ := s.ListBans(ctx)
	if len(list) != 1 {
		t.Fatal(len(list))
	}
	if ok, _ := s.RemoveBan(ctx, "203.0.113.5"); !ok {
		t.Fatal("remove")
	}
	_, _ = s.RecordFailure(ctx, "198.51.100.1", 1, time.Hour, "x")
	if n, _ := s.ClearBans(ctx); n != 1 {
		t.Fatal("clear")
	}
}

func TestBackup(t *testing.T) {
	s := openTest(t)
	_, _ = s.CreateSessionWithJob(ctx, newSession("/w", false), newJob(), nil, 10)
	dest := filepath.Join(t.TempDir(), "backup.db")
	if err := s.Backup(ctx, dest); err != nil {
		t.Fatal(err)
	}
	b, err := Open(dest, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if n, _ := b.QueuedCount(ctx); n != 1 {
		t.Fatal(n)
	}
}

func TestProviderAssignedNativeIDAndEffort(t *testing.T) {
	s := openTest(t)
	var ids []string
	for i := 0; i < 2; i++ {
		sess := newSession("/oc"+string(rune('a'+i)), false)
		sess.Provider, sess.NativeSessionID, sess.Effort = "opencode", "", "high"
		if _, err := s.CreateSessionWithJob(ctx, sess, newJob(), nil, 10); err != nil {
			t.Fatalf("session %d: %v", i, err)
		}
		ids = append(ids, sess.ID)
	}
	got, err := s.GetSession(ctx, ids[0])
	if err != nil || got.NativeSessionID != "" || got.Effort != "high" || got.NativeState != NativeReserved {
		t.Fatalf("%+v %v", got, err)
	}
	if err := s.ConfirmNativeSession(ctx, ids[0], "ses_123"); err != nil {
		t.Fatal(err)
	}
	if err := s.ResolveSession(ctx, ids[0], true, ""); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetSession(ctx, ids[0])
	if got.NativeSessionID != "" || got.NativeState != NativeReserved {
		t.Fatalf("after reset: %+v", got)
	}
}
