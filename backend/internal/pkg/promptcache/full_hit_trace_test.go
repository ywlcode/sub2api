package promptcache

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func tracer(t *testing.T) *Engine {
	t.Helper()
	e, err := New(Options{MinPrefixTokens: 8, PrefixTokensStep: 8, MaxEntries: 4000, TTL: 3 * time.Hour, TraceFullHits: true})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

const traceBase = `{"input":[{"role":"user","content":"research-sample private first turn"}]}`
const traceMore = `{"input":[{"role":"user","content":"research-sample private first turn"},{"role":"user","content":"private new turn"}]}`

func TestFullHitTraceTracksValueOriginAcrossRefreshAndConcurrency(t *testing.T) {
	e := tracer(t)
	t0 := time.Now()
	begin := func(s string, sec int) *Attempt {
		return e.Begin(testScope(), []byte(s), byteEncoder, t0.Add(time.Duration(sec)*time.Second))
	}
	first := begin(traceBase, 0)
	first.CommitUsage(70000, 18, t0)
	eq := begin(traceBase, 1)
	eq.CommitUsage(70000, 99, t0.Add(time.Second))
	lo := begin(traceBase, 2)
	lo.CommitUsage(40000, 200, t0.Add(2*time.Second))
	now := begin(traceMore, 3)
	defer now.Release()
	// A later larger calibration cannot alter an already-started request.
	hi := begin(traceBase, 4)
	hi.CommitUsage(80000, 44, t0.Add(4*time.Second))
	if now.FullHitTrace(90000) != nil {
		t.Fatal("not a simulated full hit")
	}
	got := now.FullHitTrace(59909)
	if got == nil || got.Basis != "partial_anchor_cap" || got.SourceStatus != "available" || got.ShapeStatus != "compared" || got.Delta == nil ||
		got.SourceObservationID != first.ObservationID() || got.SourceInputTokens != 70000 || got.SourceOutputTokens != 18 || got.SourceEstimatedInputTokens != first.EstimatedInputTokens ||
		got.SourceKind != "input" || got.SourceAnchorValue != 70000 || got.MatchedRecord != 3 || got.MatchBoundary != "record_end" || got.MatchedLocalTokens != first.EstimatedInputTokens || got.MatchFingerprint == "" {
		t.Fatalf("wrong frozen source: %+v", got)
	}
	raw, _ := json.Marshal(got)
	for _, private := range []string{"research-sample", "private new turn", testScope().Tenant} {
		if bytes.Contains(raw, []byte(private)) {
			t.Fatal("content exposed")
		}
	}
	later := begin(traceMore, 5)
	defer later.Release()
	if r := later.FullHitTrace(59909); r == nil || r.SourceObservationID != hi.ObservationID() || r.SourceAnchorValue != 80000 {
		t.Fatalf("new maximum not attributed to its writer: %+v", r)
	}
}

func TestFullHitTraceInputOutputVsIdenticalInput(t *testing.T) {
	e := tracer(t)
	t0 := time.Now()
	s := testScope()
	p := e.Begin(s, []byte(traceBase), byteEncoder, t0)
	if !p.ObserveOutput([]byte(`[{"role":"assistant","content":"private answer"}]`)) {
		t.Fatal("output not indexed")
	}
	p.CommitUsage(1024, 16200, t0)
	q := e.Begin(s, []byte(`{"input":[{"role":"user","content":"research-sample private first turn"},{"role":"assistant","content":"private answer"},{"role":"user","content":"new question"}]}`), byteEncoder, t0.Add(time.Second))
	defer q.Release()
	r := q.FullHitTrace(2048)
	if r == nil || r.Basis != "partial_anchor_cap" || r.SourceKind != "input_output" || r.SourceObservationID != p.ObservationID() || r.SourceAnchorValue != 17224 || r.SourceOutputTokens != 16200 || !r.SourceOutputIndexed || r.MatchedRecord != 4 {
		t.Fatalf("output attribution: %+v", r)
	}
	q2 := e.Begin(s, []byte(traceBase), byteEncoder, t0.Add(2*time.Second))
	defer q2.Release()
	same := q2.FullHitTrace(4096)
	if same == nil || same.Basis != "all_local_tokens_matched" || same.SourceObservationID != p.ObservationID() || same.SourceKind != "input" || same.MatchedLocalTokens != q2.EstimatedInputTokens || same.SourceAnchorValue != 1024 {
		t.Fatalf("complete local basis: %+v", same)
	}
	s.Tenant = "different-tenant"
	other := e.Begin(s, []byte(traceMore), byteEncoder, t0.Add(2*time.Second))
	defer other.Release()
	if other.FullHitTrace(2048) != nil {
		t.Fatal("cross-tenant attribution")
	}
}

func TestFullHitTraceMissingOriginsAreNeverReconstructedFromCounts(t *testing.T) {
	e := tracer(t)
	t0 := time.Now()
	s := testScope()
	p := e.Begin(s, []byte(traceBase), byteEncoder, t0)
	p.CommitUsage(70000, 15, t0)
	path := filepath.Join(t.TempDir(), "cache.bin")
	if err := e.Save(path, t0); err != nil {
		t.Fatal(err)
	}
	restart := tracer(t)
	if err := restart.Load(path, t0.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	// A same-valued replay after restart is not proof that it first wrote the maximum.
	dup := restart.Begin(s, []byte(traceBase), byteEncoder, t0.Add(2*time.Second))
	dup.CommitUsage(70000, 50, t0.Add(2*time.Second))
	q := restart.Begin(s, []byte(traceMore), byteEncoder, t0.Add(3*time.Second))
	defer q.Release()
	r := q.FullHitTrace(51000)
	if r == nil || r.SourceStatus != "origin_unavailable" || r.SourceObservationID != 0 || r.Delta != nil || r.SourceAnchorValue != 70000 || r.MatchedRecord == 0 {
		t.Fatalf("invented restored origin: %+v", r)
	}
	// The prefix outlives the bounded shape history; retain the direct ID and
	// mark missing data instead of selecting a different candidate.
	e.Begin(s, testBody("unrelated"), byteEncoder, t0.Add(125*time.Minute)).CommitUsage(60, 2, t0.Add(125*time.Minute))
	old := e.Begin(s, []byte(traceMore), byteEncoder, t0.Add(126*time.Minute))
	defer old.Release()
	missing := old.FullHitTrace(51000)
	if missing == nil || missing.SourceStatus != "history_evicted" || missing.SourceObservationID != p.ObservationID() || missing.Delta != nil {
		t.Fatalf("missing shape wrongly paired: %+v", missing)
	}
}

func TestFullHitTraceCaptureBudgetDoesNotChangeSimulation(t *testing.T) {
	e := tracer(t)
	s := testScope()
	now := time.Now()
	a := e.Begin(s, []byte(traceBase), byteEncoder, now)
	a.CommitUsage(4000, 1, now)
	var held []*Attempt
	for i := 0; i < maxTraceInflight; i++ {
		held = append(held, e.Begin(s, []byte(traceBase), byteEncoder, now.Add(time.Second)))
	}
	limited := e.Begin(s, []byte(traceMore), byteEncoder, now.Add(time.Second))
	defer limited.Release()
	if limited.captureTrace || limited.ObservationID() == 0 {
		t.Fatal("diagnostic budget not applied")
	}
	if r := limited.FullHitTrace(3100); r == nil || r.SourceStatus != "available" || r.ShapeStatus != "current_not_captured" || r.Delta != nil {
		t.Fatalf("budget altered prediction or fabricated comparison: %+v", r)
	}
	for _, p := range held {
		p.Release()
	}
	limited.CommitUsage(5000, 1, now.Add(2*time.Second))
	next := e.Begin(s, []byte(traceMore), byteEncoder, now.Add(3*time.Second))
	if r := next.FullHitTrace(3000); r == nil || r.SourceObservationID != limited.ObservationID() || r.ShapeStatus != "source_not_captured" || r.Delta != nil {
		t.Fatalf("no shape from limited source: %+v", r)
	}
	next.Release()
	for i := 0; i < maxTraceInflight+2; i++ {
		bad := e.Begin(s, []byte("invalid"), byteEncoder, now)
		if bad.SkipReason == "" {
			t.Fatal("fixture")
		}
	}
	if e.trace.inflight != 0 {
		t.Fatal("trace slots leaked on errors")
	}
	disabled := testEngine(t)
	d := disabled.Begin(s, []byte(traceBase), byteEncoder, now)
	defer d.Release()
	if d.ObservationID() != 0 || d.FullHitTrace(3100) != nil || disabled.trace != nil {
		t.Fatal("trace enabled implicitly")
	}
}

// Same shaped traffic, same encoder, same predictor; enable only diagnostics.
// ReportAllocs counts transient allocations, not resident memory.
func BenchmarkFullHitTrace(b *testing.B) {
	for _, enabled := range []bool{false, true} {
		b.Run(fmt.Sprintf("enabled_%t", enabled), func(b *testing.B) {
			records := make([]map[string]string, 128)
			for i := range records {
				records[i] = map[string]string{"role": "user", "content": strings.Repeat("history ", 64) + fmt.Sprint(i)}
			}
			first, _ := json.Marshal(map[string]any{"input": records})
			second, _ := json.Marshal(map[string]any{"input": append(records, map[string]string{"role": "user", "content": "one more question"})})
			e, err := New(Options{TraceFullHits: enabled})
			if err != nil {
				b.Fatal(err)
			}
			t0 := time.Now()
			e.Begin(testScope(), first, byteEncoder, t0).CommitUsage(80000, 30, t0)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				a := e.Begin(testScope(), second, byteEncoder, time.Now())
				if v, _ := a.Compare(72000); v != 72000 {
					b.Fatal("invalid benchmark fixture")
				}
				d := a.FullHitTrace(72000)
				if enabled != (d != nil) {
					b.Fatal("unexpected trace")
				}
				a.Release()
			}
		})
	}
}
