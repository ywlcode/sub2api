package promptcache

import (
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestShadowBeginAtSubmissionSeesOnlyPriorCommits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := tracer(t)
		scope := testScope()
		body := observedBody(userTurn("repeated prefix"), opaqueTurn("shared ciphertext"))
		const inputTokens = 2048

		resume := make(chan struct{})
		beginPaused := func(submitted time.Time) <-chan *Attempt {
			encoding := make(chan struct{})
			result := make(chan *Attempt, 1)
			go func() {
				pause := sync.OnceFunc(func() {
					close(encoding)
					<-resume
				})
				result <- e.BeginAtSubmission(scope, body, func(s string) ([]uint, error) {
					pause()
					return byteEncoder(s)
				}, submitted)
			}()
			<-encoding
			return result
		}

		firstSubmission := time.Now()
		writer := e.BeginAtSubmission(scope, body, byteEncoder, firstSubmission)
		time.Sleep(time.Second) // The background worker starts after submission.
		first := beginPaused(firstSubmission)
		time.Sleep(time.Second)
		written := time.Now()
		committed := writer.CommitUsage(inputTokens, 0, written)
		time.Sleep(time.Second)
		secondSubmission := time.Now()
		second := beginPaused(secondSubmission)
		time.Sleep(time.Second)
		close(resume)

		before, after := <-first, <-second
		defer before.Release()
		defer after.Release()
		if !committed {
			t.Fatalf("writer failed to commit: %s", writer.SkipReason)
		}
		if got := before.CompareObserved(inputTokens); before.Decision != "cold" || before.MatchedPrefixTokens != 0 ||
			before.SharedPrefixTokens != 0 || before.MatchedInputTokens != 0 || before.OpaqueKnownBlocks != 0 || got.Status != "cold_or_miss" {
			t.Errorf("commit after submission: decision=%s account=%d shared=%d measured=%d opaque=%d observed=%s",
				before.Decision, before.MatchedPrefixTokens, before.SharedPrefixTokens, before.MatchedInputTokens, before.OpaqueKnownBlocks, got.Status)
		}
		if got := after.CompareObserved(inputTokens); got.Status != "exact_full" || after.MatchedPrefixTokens != after.EstimatedInputTokens ||
			after.SharedPrefixTokens != after.EstimatedInputTokens || after.MatchedInputTokens != inputTokens || after.OpaqueKnownBlocks != 1 {
			t.Errorf("commit before submission: account=%d shared=%d measured=%d opaque=%d observed=%s",
				after.MatchedPrefixTokens, after.SharedPrefixTokens, after.MatchedInputTokens, after.OpaqueKnownBlocks, got.Status)
		}
		if trace := after.FullHitTrace(inputTokens); trace == nil || trace.LookupAt != secondSubmission.UTC().Format(time.RFC3339Nano) ||
			after.CacheAge != secondSubmission.Sub(written) {
			t.Errorf("expected lookup at %v and age %v, got trace=%+v age=%v", secondSubmission, secondSubmission.Sub(written), trace, after.CacheAge)
		}
	})
}

func TestShadowBeginAtSubmissionExcludesFutureMeasurementAfterOutOfOrderCommits(t *testing.T) {
	e := testEngine(t)
	scope := testScope()
	submitted := time.Now()
	root := userTurn("shared measured prefix")
	body := observedBody(root)
	earlier := e.BeginAtSubmission(scope, body, byteEncoder, submitted.Add(-2*time.Second))
	later := e.BeginAtSubmission(scope, body, byteEncoder, submitted)
	const earlierTokens, laterTokens = 256, 2048
	// The earlier completion reaches the cache last. Its entry can still carry
	// the later completion's measurement for this record boundary.
	if !later.CommitUsage(laterTokens, 0, submitted.Add(time.Second)) ||
		!earlier.CommitUsage(earlierTokens, 0, submitted.Add(-time.Second)) {
		t.Fatal("failed to record the two completions")
	}
	a := e.BeginAtSubmission(scope, observedBody(root, opaqueTurn("unseen tail")), byteEncoder, submitted)
	defer a.Release()
	if got := a.CompareObserved(laterTokens + 1); a.SkipReason != "" || got.Tokens > earlierTokens {
		t.Fatalf("only the earlier %d tokens were eligible at submission: skip=%q observed=%+v", earlierTokens, a.SkipReason, got)
	}
}
