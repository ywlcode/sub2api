package promptcache

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func billingTestEngine(t *testing.T) *Engine {
	t.Helper()
	e, err := New(Options{TTL: time.Hour, MinPrefixTokens: 16, PrefixTokensStep: 8, MaxEntries: 4096})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func billingTestScope(model string) Scope {
	return Scope{Tenant: "user:41", UserID: 41, Platform: "openai", Model: model, AccountID: 1001,
		Protocol: ProtocolResponses, RoutingFingerprint: "outbound-route-a", BillingLookupEnabled: true}
}

func billingTestBody(t *testing.T, cacheKey string, items ...any) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{"prompt_cache_key": cacheKey, "input": items})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func pairedByteEncoder(text string) ([]uint, error) {
	ids := make([]uint, 0, (len(text)+1)/2)
	for i := 0; i < len(text); i += 2 {
		end := min(i+2, len(text))
		id := uint(text[i]) << 8
		if end-i == 2 {
			id |= uint(text[i+1])
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func constantIDEncoder(text string) ([]uint, error) {
	ids := make([]uint, len(text))
	for i := range ids {
		ids[i] = 7
	}
	return ids, nil
}

func flattenedTokens(t *testing.T, e *Engine, scope Scope, body []byte, encode Encode) []uint {
	t.Helper()
	parts, _, _, _, _, _, _, reason := e.promptPartsWithOpaqueCounts(body, scope.Protocol, nil)
	if reason != "" {
		t.Fatal(reason)
	}
	var ids []uint
	for _, part := range parts {
		next, err := encode(part)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, next...)
	}
	return ids
}

func billingPrediction(t *testing.T, a *Attempt, input int) ObservedEstimate {
	t.Helper()
	predict := a.FrozenBillingPrediction()
	if predict == nil {
		t.Fatal("billing prediction unavailable")
	}
	return predict(input)
}

func matchedBoundary(a *Attempt, hash [32]byte) int {
	for _, p := range a.points {
		if p.anchor && p.hash == hash {
			return p.tokens
		}
	}
	return 0
}

func TestBillingContentScopeCrossesModelAndAccountUsingCurrentTokens(t *testing.T) {
	e := billingTestEngine(t)
	now := time.Now()
	prior := billingTestBody(t, "cache-a", map[string]any{"role": "user", "content": strings.Repeat("same prompt ", 80)})
	oldScope := billingTestScope("model-a")
	source := e.BeginAtSubmission(oldScope, prior, byteEncoder, now)
	if source.SkipReason != "" || !source.CommitUsage(source.EstimatedInputTokens, 0, now) {
		t.Fatalf("source request did not commit: %+v", source)
	}
	if source.CommitUsage(source.EstimatedInputTokens, 0, now.Add(time.Second)) {
		t.Fatal("duplicate completion refreshed the billing index")
	}
	priorHash := source.recordHash

	newScope := billingTestScope("model-b")
	newScope.AccountID = 202
	continued := billingTestBody(t, "cache-a",
		map[string]any{"role": "user", "content": strings.Repeat("same prompt ", 80)},
		map[string]any{"role": "user", "content": "continue with new context"})
	query := e.BeginAtSubmission(newScope, continued, pairedByteEncoder, now.Add(time.Second))
	defer query.Release()
	boundary := matchedBoundary(query, priorHash)
	if boundary == 0 || boundary >= query.EstimatedInputTokens {
		t.Fatalf("did not find the prior content boundary in the current tokenizer: boundary=%d input=%d", boundary, query.EstimatedInputTokens)
	}
	got := billingPrediction(t, query, query.EstimatedInputTokens)
	if !got.Known || got.Tokens != boundary || got.Status != "anchor_hit" {
		t.Fatalf("cross-model/account prediction=%+v, want current-token boundary %d", got, boundary)
	}
	if boundary*2 == source.EstimatedInputTokens {
		t.Fatalf("fixture failed to distinguish tokenizer counts: source=%d current=%d", source.EstimatedInputTokens, boundary)
	}
}

func TestBillingContentDoesNotEquateSameIDsAcrossDifferentTokenizers(t *testing.T) {
	e := billingTestEngine(t)
	now := time.Now()
	sourceScope := billingTestScope("tokenizer-a")
	targetScope := billingTestScope("tokenizer-b")
	sourceBody := billingTestBody(t, "cache-a", map[string]any{"role": "user", "content": "source content"})
	targetBody := billingTestBody(t, "cache-a", map[string]any{"role": "user", "content": "target content"})
	sourceIDs := flattenedTokens(t, e, sourceScope, sourceBody, constantIDEncoder)
	targetIDs := flattenedTokens(t, e, targetScope, targetBody, constantIDEncoder)
	if !reflect.DeepEqual(sourceIDs, targetIDs) {
		t.Fatalf("fixture should reproduce identical IDs from distinct tokenizer vocabularies: %v != %v", sourceIDs, targetIDs)
	}

	source := e.BeginAtSubmission(sourceScope, sourceBody, constantIDEncoder, now)
	if !source.CommitUsage(source.EstimatedInputTokens, 0, now) {
		t.Fatal("source commit failed")
	}
	target := e.BeginAtSubmission(targetScope, targetBody, constantIDEncoder, now.Add(time.Second))
	defer target.Release()
	if prediction := billingPrediction(t, target, target.EstimatedInputTokens); prediction.Tokens != 0 {
		t.Fatalf("identical token IDs from different tokenizers were mistaken for the same text: %+v", prediction)
	}
}

func TestBillingContentScopeKeepsOnlyRequiredDimensions(t *testing.T) {
	e := billingTestEngine(t)
	now := time.Now()
	body := billingTestBody(t, "cache-a", map[string]any{"role": "user", "content": strings.Repeat("context ", 80)})
	sourceScope := billingTestScope("model-a")
	source := e.BeginAtSubmission(sourceScope, body, byteEncoder, now)
	if !source.CommitUsage(source.EstimatedInputTokens, 0, now) {
		t.Fatal("source commit failed")
	}
	cases := []struct {
		name   string
		mutate func(*Scope, *[]byte)
		want   bool
	}{
		{name: "model and account", want: true, mutate: func(s *Scope, _ *[]byte) { s.Model = "model-b"; s.AccountID++ }},
		{name: "user", want: false, mutate: func(s *Scope, _ *[]byte) { s.UserID++; s.Tenant = "user:42" }},
		{name: "platform", want: false, mutate: func(s *Scope, _ *[]byte) { s.Platform = "anthropic" }},
		{name: "prompt cache key", want: false, mutate: func(_ *Scope, b *[]byte) {
			*b = billingTestBody(t, "cache-b", map[string]any{"role": "user", "content": strings.Repeat("context ", 80)})
		}},
		{name: "route", want: false, mutate: func(s *Scope, _ *[]byte) { s.RoutingFingerprint = "outbound-route-b" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scope, request := sourceScope, append([]byte(nil), body...)
			tc.mutate(&scope, &request)
			attempt := e.BeginAtSubmission(scope, request, byteEncoder, now.Add(time.Second))
			defer attempt.Release()
			prediction := billingPrediction(t, attempt, attempt.EstimatedInputTokens)
			matched := prediction.Known && prediction.Tokens > 0
			if matched != tc.want {
				t.Fatalf("matched=%t prediction=%+v want=%t", matched, prediction, tc.want)
			}
		})
	}
}

func TestBillingContentScopeIgnoresProtocolButDoesNotTranslateLayouts(t *testing.T) {
	e := billingTestEngine(t)
	now := time.Now()
	message := map[string]any{"role": "user", "content": strings.Repeat("same normalized record ", 50)}
	body := func(field string, item any) []byte {
		raw, err := json.Marshal(map[string]any{"prompt_cache_key": "cache-a", field: []any{item}})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	chatScope := billingTestScope("model-a")
	chatScope.Protocol = ProtocolChatCompletions
	chatBody := body("messages", message)
	source := e.BeginAtSubmission(chatScope, chatBody, byteEncoder, now)
	if !source.CommitUsage(source.EstimatedInputTokens, 0, now) {
		t.Fatal("source commit failed")
	}

	messagesScope := chatScope
	messagesScope.Protocol = ProtocolMessages
	messagesScope.Model = "model-b"
	messagesScope.AccountID++
	sameRecords := e.BeginAtSubmission(messagesScope, chatBody, pairedByteEncoder, now.Add(time.Second))
	defer sameRecords.Release()
	if prediction := billingPrediction(t, sameRecords, sameRecords.EstimatedInputTokens); !prediction.Known || !prediction.FullRecordMatched || prediction.Tokens != sameRecords.EstimatedInputTokens {
		t.Fatalf("identical normalized records did not cross protocol/model: %+v", prediction)
	}

	responseScope := messagesScope
	responseScope.Protocol = ProtocolResponses
	responseBody := body("input", message)
	differentLayout := e.BeginAtSubmission(responseScope, responseBody, pairedByteEncoder, now.Add(time.Second))
	defer differentLayout.Release()
	if prediction := billingPrediction(t, differentLayout, differentLayout.EstimatedInputTokens); prediction.Tokens != 0 {
		t.Fatalf("different wire layout was translated into a content hit: %+v", prediction)
	}
}

func TestBillingContentOutputContinuationUsesCurrentTokenizerBoundary(t *testing.T) {
	e := billingTestEngine(t)
	now := time.Now()
	input := billingTestBody(t, "cache-a", map[string]any{"role": "user", "content": strings.Repeat("question ", 50)})
	source := e.BeginAtSubmission(billingTestScope("model-a"), input, byteEncoder, now)
	if !source.ObserveOutput([]byte(`[{"type":"message","role":"assistant","id":"source-id","status":"completed","content":"answer text"}]`)) {
		t.Fatal("output fixture rejected")
	}
	if !source.CommitUsage(source.EstimatedInputTokens, 12, now) {
		t.Fatal("source commit failed")
	}

	continued := billingTestBody(t, "cache-a",
		map[string]any{"role": "user", "content": strings.Repeat("question ", 50)},
		map[string]any{"role": "assistant", "content": "answer text"},
		map[string]any{"role": "user", "content": "next turn"})
	scope := billingTestScope("model-b")
	scope.AccountID++
	query := e.BeginAtSubmission(scope, continued, pairedByteEncoder, now.Add(time.Second))
	defer query.Release()
	boundary := matchedBoundary(query, source.outputHash)
	if boundary == 0 || boundary >= query.EstimatedInputTokens {
		t.Fatalf("output chain did not identify the current-token continuation boundary: %d/%d", boundary, query.EstimatedInputTokens)
	}
	prediction := billingPrediction(t, query, query.EstimatedInputTokens)
	if !prediction.Known || prediction.Tokens != boundary {
		t.Fatalf("output continuation prediction=%+v, want boundary %d", prediction, boundary)
	}
}

func TestBillingContentSnapshotMigrationFreshnessAndRollback(t *testing.T) {
	e := billingTestEngine(t)
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	oldScope := billingTestScope("model-a")
	oldScope.UserID = 0 // Reproduce a V4 writer before the content namespace existed.
	prior := billingTestBody(t, "cache-a", map[string]any{"role": "user", "content": strings.Repeat("old snapshot context ", 90)})
	old := e.BeginAtSubmission(oldScope, prior, byteEncoder, t0)
	if !old.CommitUsage(old.EstimatedInputTokens, 0, t0) {
		t.Fatal("legacy source commit failed")
	}

	path := filepath.Join(t.TempDir(), "cache.bin")
	if err := e.Save(path, t0); err != nil {
		t.Fatal(err)
	}
	serialized, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(serialized[:8]) != stateMagic || bytes.Contains(serialized, []byte("old snapshot context")) {
		t.Fatal("content index changed the legacy snapshot format or persisted plaintext")
	}

	load := func(snapshot string, at time.Time) *Engine {
		t.Helper()
		restored := billingTestEngine(t)
		if err := restored.Load(snapshot, at); err != nil {
			t.Fatal(err)
		}
		return restored
	}
	upgrade := load(path, t0.Add(4*time.Minute))
	newScope := billingTestScope("model-a") // Exact old key remains a temporary fallback.
	continued := billingTestBody(t, "cache-a",
		map[string]any{"role": "user", "content": strings.Repeat("old snapshot context ", 90)},
		map[string]any{"role": "user", "content": "first post-upgrade request"})
	first := upgrade.BeginAtSubmission(newScope, continued, byteEncoder, t0.Add(4*time.Minute))
	if prediction := billingPrediction(t, first, first.EstimatedInputTokens); !prediction.Known || prediction.Tokens <= 0 {
		t.Fatalf("old V4 snapshot did not serve its fresh exact-scope fallback: %+v", prediction)
	}
	if !first.CommitUsage(first.EstimatedInputTokens, 0, t0.Add(4*time.Minute)) {
		t.Fatal("first upgraded request did not build the new index")
	}
	firstHash := first.recordHash
	newPath := filepath.Join(t.TempDir(), "upgraded-cache.bin")
	if err := upgrade.Save(newPath, t0.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}

	crossModel := billingTestScope("model-b")
	crossModel.AccountID++
	secondBody := billingTestBody(t, "cache-a",
		map[string]any{"role": "user", "content": strings.Repeat("old snapshot context ", 90)},
		map[string]any{"role": "user", "content": "first post-upgrade request"},
		map[string]any{"role": "user", "content": "follow-up"})
	restarted := load(newPath, t0.Add(4*time.Minute+500*time.Millisecond))
	second := restarted.BeginAtSubmission(crossModel, secondBody, pairedByteEncoder, t0.Add(4*time.Minute+time.Second))
	defer second.Release()
	boundary := matchedBoundary(second, firstHash)
	prediction := billingPrediction(t, second, second.EstimatedInputTokens)
	if boundary == 0 || !prediction.Known || prediction.Tokens != boundary {
		t.Fatalf("new completion did not gradually seed cross-model lookup: boundary=%d prediction=%+v", boundary, prediction)
	}

	tooOld := load(path, t0.Add(5*time.Minute+time.Nanosecond))
	expired := tooOld.BeginAtSubmission(newScope, continued, byteEncoder, t0.Add(5*time.Minute+time.Nanosecond))
	defer expired.Release()
	if prediction := billingPrediction(t, expired, expired.EstimatedInputTokens); prediction.Tokens != 0 {
		t.Fatalf("restoring a snapshot renewed expired billing evidence: %+v", prediction)
	}

	// An old V4 reader accepts the unchanged envelope and sees only its old
	// account/model/protocol/layout namespaces; the new billing keys cannot
	// become diagnostic hits or be mistaken for token-prefix fingerprints.
	rollback := load(newPath, t0.Add(4*time.Minute+2*time.Second))
	rollbackScope := newScope
	rollbackScope.UserID = 0
	rollbackQuery := rollback.BeginAtSubmission(rollbackScope, continued, byteEncoder, t0.Add(4*time.Minute+2*time.Second))
	defer rollbackQuery.Release()
	if rollbackQuery.MatchedPrefixTokens == 0 {
		t.Fatal("the unchanged V4 snapshot no longer serves the legacy exact-scope lookup after rollback")
	}
	legacyCrossModel := rollback.BeginAtSubmission(crossModel, secondBody, pairedByteEncoder, t0.Add(4*time.Minute+2*time.Second))
	defer legacyCrossModel.Release()
	if legacyCrossModel.MatchedPrefixTokens != 0 || legacyCrossModel.SharedPrefixTokens != 0 {
		t.Fatalf("new billing index leaked into old diagnostic namespaces: %+v", legacyCrossModel)
	}
}

func TestBillingContentEvidenceExactlyFiveMinutesAndNoFutureCompletion(t *testing.T) {
	e := billingTestEngine(t)
	t0 := time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC)
	scope := billingTestScope("model-a")
	body := billingTestBody(t, "cache-a", map[string]any{"role": "user", "content": strings.Repeat("boundary ", 60)})
	seed := e.BeginAtSubmission(scope, body, byteEncoder, t0)
	if !seed.CommitUsage(seed.EstimatedInputTokens, 0, t0) {
		t.Fatal("source commit failed")
	}

	atBoundary := e.BeginAtSubmission(scope, body, byteEncoder, t0.Add(5*time.Minute))
	if prediction := billingPrediction(t, atBoundary, atBoundary.EstimatedInputTokens); !prediction.Known || prediction.Tokens != atBoundary.EstimatedInputTokens {
		t.Fatalf("evidence at exactly five minutes should remain eligible: %+v", prediction)
	}
	atBoundary.Release()
	afterBoundary := e.BeginAtSubmission(scope, body, byteEncoder, t0.Add(5*time.Minute+time.Nanosecond))
	if prediction := billingPrediction(t, afterBoundary, afterBoundary.EstimatedInputTokens); prediction.Tokens != 0 {
		t.Fatalf("evidence older than five minutes was eligible: %+v", prediction)
	}
	afterBoundary.Release()

	future := e.BeginAtSubmission(scope, body, byteEncoder, t0.Add(10*time.Minute))
	if !future.CommitUsage(future.EstimatedInputTokens, 0, t0.Add(10*time.Minute+time.Second)) {
		t.Fatal("future fixture commit failed")
	}
	concurrent := e.BeginAtSubmission(scope, body, byteEncoder, t0.Add(10*time.Minute+500*time.Millisecond))
	defer concurrent.Release()
	if prediction := billingPrediction(t, concurrent, concurrent.EstimatedInputTokens); prediction.Tokens != 0 {
		t.Fatalf("later completion became a hit for an earlier submission: %+v", prediction)
	}
}
