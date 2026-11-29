package promptcache

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func observedBody(items ...any) []byte {
	b, err := json.Marshal(map[string]any{"input": items})
	if err != nil {
		panic(err)
	}
	return b
}
func userTurn(s string) any   { return map[string]string{"role": "user", "content": s} }
func opaqueTurn(s string) any { return map[string]string{"type": "reasoning", "encrypted_content": s} }

func TestObservedLatestLongerBoundaryAndFrozenLookup(t *testing.T) {
	e := testEngine(t)
	s := testScope()
	now := time.Now()
	root := userTurn(strings.Repeat("base ", 15))
	middle := opaqueTurn("first")
	tail := opaqueTurn("next")
	begin := func(second int, records ...any) *Attempt {
		return e.Begin(s, observedBody(records...), byteEncoder, now.Add(time.Duration(second)*time.Second))
	}
	commit := func(sec, n int, records ...any) {
		a := begin(sec, records...)
		if !a.CommitUsage(n, 0, now.Add(time.Duration(sec)*time.Second+100*time.Millisecond)) {
			t.Fatal("commit", a.SkipReason)
		}
	}
	commit(0, 5000, root)
	commit(1, 2048, root, middle)
	old := begin(2, root, middle, tail)
	defer old.Release()
	if got := old.CompareObserved(4000); !got.Known || got.Tokens != 2048 || got.AnchorKind != "direct_input" || got.Status != "anchor_hit" || got.RatioOnlyTokens >= 4000 {
		t.Fatal(got)
	}
	if legacy, _ := old.Compare(4000); legacy != 4000 {
		t.Fatal("changed old control", legacy)
	}
	commit(3, 1536, root, middle)
	if got := old.CompareObserved(4000); got.Tokens != 2048 {
		t.Fatal("read after submission", got)
	}
	a := begin(4, root, middle, tail)
	defer a.Release()
	if got := a.CompareObserved(4000); got.Tokens != 1536 {
		t.Fatal("kept older larger value", got)
	}
	full := begin(5, root, middle)
	defer full.Release()
	if got := full.CompareObserved(2000); !got.FullRecordMatched || !got.Known || got.Tokens != 2000 || got.Status != "exact_full" {
		t.Fatal(got)
	}
}

func TestObservedDirectPreferredToOutputAndThresholdStepback(t *testing.T) {
	e := testEngine(t)
	s := testScope()
	now := time.Now()
	root := userTurn(strings.Repeat("history ", 12))
	answer := map[string]string{"role": "assistant", "content": "test answer"}
	output, _ := json.Marshal([]any{answer})
	seed := func(sec, n, outN int) {
		a := e.Begin(s, observedBody(root), byteEncoder, now.Add(time.Duration(sec)*time.Second))
		if !a.ObserveOutput(output) || !a.CommitUsage(n, outN, now.Add(time.Duration(sec)*time.Second+time.Millisecond)) {
			t.Fatal("seed")
		}
	}
	next := func(sec int) *Attempt {
		return e.Begin(s, observedBody(root, answer, opaqueTurn("different")), byteEncoder, now.Add(time.Duration(sec)*time.Second))
	}
	seed(0, 1024, 500)
	a := next(1)
	defer a.Release()
	for _, k := range []struct {
		input, want int
		kind        string
	}{{1525, 1524, "input_plus_output"}, {1524, 1024, "direct_input"}, {1523, 1024, "direct_input"}} {
		got := a.CompareObserved(k.input)
		if !got.Known || got.Tokens != k.want || got.AnchorKind != k.kind {
			t.Fatal(k, got)
		}
	}
	direct := e.Begin(s, observedBody(root, answer), byteEncoder, now.Add(2*time.Second))
	direct.CommitUsage(1300, 0, now.Add(2*time.Second+time.Millisecond))
	seed(3, 1024, 5000)
	a = next(4)
	defer a.Release()
	if got := a.CompareObserved(3000); got.Tokens != 1300 || got.AnchorKind != "direct_input" {
		t.Fatal("output replaced direct", got)
	}
}

func TestObservedExpiredTraversalAndSnapshotUnknown(t *testing.T) {
	e, err := New(Options{TTL: time.Second, MinPrefixTokens: 16, PrefixTokensStep: 8, MaxEntries: 2000})
	if err != nil {
		t.Fatal(err)
	}
	s := testScope()
	now := time.Now()
	root := userTurn(strings.Repeat("stable", 16))
	begin := func(eng *Engine, ms int, rest ...any) *Attempt {
		return eng.Begin(s, observedBody(append([]any{root}, rest...)...), byteEncoder, now.Add(time.Duration(ms)*time.Millisecond))
	}
	begin(e, 0).CommitUsage(8192, 0, now.Add(5*time.Millisecond))
	path := filepath.Join(t.TempDir(), "cache.bin")
	if err := e.Save(path, now.Add(10*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	restarted, _ := New(e.options)
	if err := restarted.Load(path, now.Add(15*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	a := begin(restarted, 20, opaqueTurn("changed"))
	defer a.Release()
	if got := a.CompareObserved(9000); got.Known || got.Status != "unmatched_tail_opaque" || got.CandidateCount != 0 {
		t.Fatal("invented a measurement from old snapshot", got)
	}
	exact := begin(restarted, 30)
	defer exact.Release()
	if got := exact.CompareObserved(9000); !got.FullRecordMatched || got.Tokens != 9000 {
		t.Fatal("lost restored structural evidence", got)
	}
	begin(e, 2100, opaqueTurn("first")).CommitUsage(2048, 0, now.Add(2200*time.Millisecond))
	b := begin(e, 2300, opaqueTurn("second"))
	defer b.Release()
	if v, _ := b.Compare(9000); v != 8192 {
		t.Fatal("legacy control changed", v)
	}
	if got := b.CompareObserved(9000); got.Known || got.Status != "unmatched_tail_opaque" || got.CandidateCount != 0 {
		t.Fatal("revived an expired measurement", got)
	}
}

func TestObservedTailAndFullProof(t *testing.T) {
	e := testEngine(t)
	s := testScope()
	now := time.Now()
	body := func(v, sig string) []byte {
		return observedBody(map[string]any{"role": "assistant", "content": []any{map[string]string{"type": "text", "text": strings.Repeat("x", 96) + v}, map[string]string{"type": "thinking", "thinking": "fixture", "signature": sig}}})
	}
	e.Begin(s, body("A", "old"), byteEncoder, now).CommitUsage(4096, 0, now.Add(time.Millisecond))
	a := e.Begin(s, body("B", "new"), byteEncoder, now.Add(time.Second))
	defer a.Release()
	if got := a.CompareObserved(4000); got.Known || got.TailPlain || got.MatchedLocalTokens < 50 || got.Status != "unmatched_tail_opaque" {
		t.Fatal("cipher after ordinary checkpoint", got)
	}
	b1 := observedBody(opaqueTurn("fixed"), userTurn(strings.Repeat("z", 96)+"A"))
	b2 := observedBody(opaqueTurn("fixed"), userTurn(strings.Repeat("z", 96)+"B"))
	e.Begin(s, b1, byteEncoder, now.Add(2*time.Second)).CommitUsage(1800, 0, now.Add(2100*time.Millisecond))
	b := e.Begin(s, b2, byteEncoder, now.Add(3*time.Second))
	defer b.Release()
	if got := b.CompareObserved(1900); !got.Known || !got.TailPlain || got.Tokens == 0 || got.Tokens >= 1900 || got.Status != "plain_ratio" {
		t.Fatal("opaque entirely before plain suffix", got)
	}
	a2 := &Attempt{engine: e, EstimatedInputTokens: 136, MatchedPrefixTokens: 136, observedMatch: observedMatch{rawLocal: 136, rawTailPlain: true}}
	if got := a2.CompareObserved(2048); got.Known || got.Status != "record_end_unproven" {
		t.Fatal("ordinary checkpoint alone proved full", got)
	}
	a2.fullRecord = true
	if got := a2.CompareObserved(15); got.Tokens != 0 || !got.Known || got.Status != "below_min" {
		t.Fatal(got)
	}
}

func TestObservedCompatibleCandidateFrontier(t *testing.T) {
	a := &Attempt{EstimatedInputTokens: 200}
	var all []frozenAnchor
	now := time.Now()
	// Non-monotonic token counts across boundaries, plus incompatible local and shared readings on the same boundary.
	for n, vs := range [][3]int{{50, 35, -45}, {-60, 40, 33}, {70, 90, -80}, {100, 95, -85}, {125, 115, -105}, {150, 140, 130}, {180, 170, 160}} {
		p := point{tokens: 20 + n*10, record: uint16(n + 1), anchor: true}
		var b boundarySources
		for i, v := range vs {
			b[i] = &datedMeasurement{value: anchorMeasurement(v), at: now}
		}
		a.addObservedBoundary(p, b)
		for _, direct := range []bool{false, true} {
			for _, src := range []anchorSource{sourceProtected, sourceShared, sourceAccount} {
				m := b[src].value
				if (m > 0) == direct {
					all = append(all, frozenAnchor{measurement: m, record: p.record, source: src})
				}
			}
		}
	}
	for input := 32; input < 200; input++ {
		var want frozenAnchor
		for _, v := range all {
			if v.measurement.tokens() < input {
				want = v
			}
		}
		got := a.CompareObserved(input)
		if want.record == 0 {
			if got.Known {
				t.Fatal(input, got)
			}
			continue
		}
		if !got.Known || got.Tokens != want.measurement.tokens() || got.AnchorRecord != int(want.record) || got.AnchorStore != want.source.name() {
			t.Fatal(input, want, got)
		}
	}
}

func TestObservedMeasurementOrdering(t *testing.T) {
	now := time.Now()
	earlier := &datedMeasurement{value: 1200, at: now}
	later := &datedMeasurement{value: 1000, at: now.Add(time.Second)}
	out := &datedMeasurement{value: -9000, at: now.Add(2 * time.Second)}
	if later.updated(earlier) != later || earlier.updated(later) != later || later.updated(out) != later || out.updated(later) != later || later.updated(nil) != later {
		t.Fatal("measurement priority/time changed")
	}
}

func TestObservedOldInputWithCutOrEditedOutput(t *testing.T) {
	e := testEngine(t)
	now, s := time.Now(), testScope()
	root := userTurn(strings.Repeat("prior input ", 15))
	answer := strings.Repeat("long answer ", 300)
	assistant := func(v string) any { return map[string]string{"role": "assistant", "content": v} }
	output, _ := json.Marshal([]any{assistant(answer)})
	a := e.Begin(s, observedBody(root), byteEncoder, now)
	if !a.ObserveOutput(output) || !a.CommitUsage(1024, 16200, now.Add(time.Millisecond)) {
		t.Fatal("seed")
	}
	for _, text := range []string{answer[:128], "edited", answer} {
		b := e.Begin(s, observedBody(root, assistant(text), userTurn("new")), byteEncoder, now.Add(time.Second))
		got := b.CompareObserved(2048)
		b.Release()
		if !got.Known || got.FullRecordMatched || got.Tokens != 1024 || got.AnchorKind != "direct_input" {
			t.Fatal(got)
		}
	}
}

func TestObservedFinalRecordAndTokenCheckpointEvictSeparately(t *testing.T) {
	e, err := New(Options{MinPrefixTokens: 1, PrefixTokensStep: 1, MaxEntries: 2000})
	if err != nil {
		t.Fatal(err)
	}
	now, scope, body := time.Now(), testScope(), testBody(strings.Repeat("x", 96))
	a := e.Begin(scope, body, byteEncoder, now)
	a.CommitUsage(1024, 0, now.Add(time.Millisecond))
	keys := []struct {
		c   *prefixCache
		key [32]byte
	}{
		{&e.prefixCache, e.key(a.accountNamespace, a.recordHash)},
		{&e.shared, e.key(a.sharedNamespace, a.recordHash)},
		{&e.anchors, e.key(a.sharedNamespace, a.recordHash)},
	}
	for i, k := range keys {
		el := k.c.entries[k.key]
		if el == nil {
			t.Fatal("missing record", i)
		}
		k.c.lru.Remove(el)
		delete(k.c.entries, k.key)
		if i == 1 {
			// A protected-only complete record also proves the canonical input.
			got := e.Begin(scope, body, byteEncoder, now.Add(time.Second))
			v := got.CompareObserved(1024)
			got.Release()
			if !v.FullRecordMatched || v.Tokens != 1024 {
				t.Fatal(v)
			}
		}
	}
	b := e.Begin(scope, body, byteEncoder, now.Add(2*time.Second))
	defer b.Release()
	v := b.CompareObserved(1024)
	if v.FullRecordMatched || v.Known || v.Status != "record_end_unproven" || v.MatchedLocalTokens != b.EstimatedInputTokens {
		t.Fatalf("token-only match must not give 100%%: %+v, total=%d", v, b.EstimatedInputTokens)
	}
}
