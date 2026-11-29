package promptcache

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func bodyWithCacheKey(t *testing.T, text, cacheKey string) []byte {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(testBody(text), &body); err != nil {
		t.Fatal(err)
	}
	body["prompt_cache_key"] = cacheKey
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestShadowBillingPredictionRequiresFreshAccountAndCacheKeyEvidence(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mutate     func(*Scope) time.Duration
		wantTokens int
	}{
		{name: "same account route and key", wantTokens: 2048},
		{name: "different account", mutate: func(s *Scope) time.Duration { s.AccountID++; return 0 }},
		{name: "different route", mutate: func(s *Scope) time.Duration { s.RoutingFingerprint = "other-route"; return 0 }},
		{name: "different cache key", mutate: func(s *Scope) time.Duration { return 0 }, wantTokens: 0},
		{name: "stale despite diagnostic TTL", mutate: func(*Scope) time.Duration { return 6 * time.Minute }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, err := New(Options{TTL: time.Hour, MinPrefixTokens: 16, PrefixTokensStep: 8, MaxEntries: 2000})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			body := bodyWithCacheKey(t, strings.Repeat("shared prompt ", 50), "cache-A")
			scope := testScope()
			seed := e.Begin(scope, body, byteEncoder, now)
			if !seed.CommitUsage(2048, 0, now) {
				t.Fatal("seed commit failed")
			}

			queryScope := scope
			age := time.Duration(0)
			queryBody := body
			if tc.mutate != nil {
				age = tc.mutate(&queryScope)
				if tc.name == "different cache key" {
					queryBody = bodyWithCacheKey(t, strings.Repeat("shared prompt ", 50), "cache-B")
				}
			}
			attempt := e.Begin(queryScope, queryBody, byteEncoder, now.Add(age))
			defer attempt.Release()
			if diagnostic := attempt.CompareObserved(2048); !diagnostic.FullRecordMatched {
				t.Fatalf("fixture must retain a diagnostic full match: %+v", diagnostic)
			}
			predict := attempt.FrozenBillingPrediction()
			if predict == nil {
				t.Fatal("billing prediction missing")
			}
			got := predict(2048)
			if !got.Known || got.Tokens != tc.wantTokens {
				t.Fatalf("billing prediction=%+v want known %d tokens", got, tc.wantTokens)
			}
		})
	}
}

func TestShadowReviewShortRequestsDoNotOccupyProtectedAnchors(t *testing.T) {
	for _, tc := range []struct{ input, output, want int }{{8, 7, 0}, {16, 0, 2}, {8, 8, 1}} {
		e := anchorEngine(t)
		now := time.Now()
		a := e.Begin(testScope(), testBody(strings.Repeat("context ", 40)), byteEncoder, now)
		if !a.ObserveOutput([]byte(`[{"role":"assistant","content":"answer"}]`)) {
			t.Fatal("output fixture was not indexed")
		}
		a.CommitUsage(tc.input, tc.output, now)
		if len(e.anchors.entries) != tc.want {
			t.Fatalf("input=%d output=%d: protected anchors=%d want=%d", tc.input, tc.output, len(e.anchors.entries), tc.want)
		}
	}
}

func TestShadowReviewOpaquePartialWithoutAnchorIsNotHit(t *testing.T) {
	e := anchorEngine(t)
	now := time.Now()
	body := []byte(`{"instructions":"` + strings.Repeat("common ", 40) + `","input":[{"type":"compaction","encrypted_content":"first"}]}`)
	e.Begin(testScope(), body, byteEncoder, now).CommitUsage(90000, 0, now)
	changed := []byte(strings.Replace(string(body), `"first"`, `"second"`, 1))
	a := e.Begin(testScope(), changed, byteEncoder, now.Add(time.Second))
	defer a.Release()
	got, raw := a.Compare(90000)
	if got != 0 || raw == 0 || a.Decision == "hit" {
		t.Fatalf("partial opaque match mislabelled: predicted=%d raw=%d decision=%s", got, raw, a.Decision)
	}
}

func TestShadowReviewPredictionRespectsConfiguredMinimum(t *testing.T) {
	e := anchorEngine(t)
	now := time.Now()
	body := testBody(strings.Repeat("schema ", 80))
	e.Begin(testScope(), body, byteEncoder, now).CommitUsage(32, 0, now)
	a := e.Begin(testScope(), body, byteEncoder, now.Add(time.Second))
	defer a.Release()
	if got, raw := a.Compare(15); got != 0 || raw == 0 {
		t.Fatalf("below configured minimum: predicted=%d raw=%d", got, raw)
	}
	if got, _ := a.Compare(16); got != 16 {
		t.Fatalf("minimum boundary should allow reuse: %d", got)
	}
}

func TestShadowReviewSnapshotToleratesSmallClockRollback(t *testing.T) {
	for _, offset := range []time.Duration{time.Millisecond, time.Minute, 2 * time.Minute} {
		e := anchorEngine(t)
		now := time.Now()
		written := now.Add(offset)
		body := testBody(strings.Repeat("persistent ", 40))
		e.Begin(testScope(), body, byteEncoder, written).CommitUsage(2048, 0, written)
		path := filepath.Join(t.TempDir(), "cache.bin")
		if err := e.Save(path, now); err != nil {
			t.Fatal(err)
		}
		next := anchorEngine(t)
		err := next.Load(path, now)
		if offset > time.Minute {
			if err == nil {
				t.Fatal("accepted a far-future entry")
			}
			continue
		}
		if err != nil {
			t.Fatalf("rollback=%s: %v", offset, err)
		}
		for _, cache := range []*prefixCache{&next.prefixCache, &next.shared, &next.anchors, &next.warm} {
			for _, elem := range cache.entries {
				item, ok := elem.Value.(entry)
				if !ok {
					t.Fatal("invalid restored entry type")
				}
				if item.written.After(now) || !item.expires.IsZero() && item.expires.After(now.Add(next.options.TTL)) {
					t.Fatal("restoration retained future age or extended TTL")
				}
			}
		}
	}
}
