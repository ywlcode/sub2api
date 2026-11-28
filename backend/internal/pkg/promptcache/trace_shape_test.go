package promptcache

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"
)

func shapeTestEngine(t *testing.T) *Engine {
	t.Helper()
	e, err := New(Options{TraceFullHits: true, MinPrefixTokens: 8, PrefixTokensStep: 64, MaxEntries: 400})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func shapeInput(t *testing.T, e *Engine, body string) traceShape {
	t.Helper()
	var s traceShape
	if _, _, _, _, _, _, reason := e.promptPartsTrace([]byte(body), "", &s); reason != "" || !s.captured {
		t.Fatalf("capture input: %q, captured=%v", reason, s.captured)
	}
	return s
}

func shapeSource(t *testing.T, e *Engine, body, output string) *Attempt {
	t.Helper()
	a := e.Begin(testScope(), []byte(body), byteEncoder, time.Now())
	t.Cleanup(a.Release)
	if a.SkipReason != "" || !a.traceSlot || !a.ObserveOutput([]byte(output)) || !a.traceOutput.captured {
		t.Fatalf("capture source output: skip=%q slot=%v", a.SkipReason, a.traceSlot)
	}
	return a
}

func shapeBody(items ...string) string { return `{"input":[` + strings.Join(items, ",") + `]}` }

func TestTraceShapePromptParity(t *testing.T) {
	e := shapeTestEngine(t)
	type result struct {
		parts                              []string
		protocol, layout, identity, reason string
		opaque                             int
		hashes                             [][32]byte
	}
	parse := func(body, hint string, s *traceShape) result {
		p, proto, layout, key, opaque, hashes, reason := e.promptPartsTrace([]byte(body), hint, s)
		return result{p, proto, layout, key, reason, opaque, hashes}
	}
	for _, tc := range []struct{ name, hint, body, reason string }{
		{"responses", ProtocolResponses, `{"prompt_cache_key":"k","reasoning":{"effort":"low"},"tools":[{"name":"f","parameters":{"properties":{"encrypted_content":{"type":"string"}}}}],"instructions":"i","input":[{"type":"message","role":"user","id":"a","status":"completed","content":[{"type":"input_text","text":"u","logprobs":[]}]},{"type":"compaction","encrypted_content":"x","number":9007199254740993}]}`, ""},
		{"anthropic", ProtocolMessages, `{"system":[{"type":"text","text":"s"}],"messages":[{"role":"assistant","content":[{"type":"thinking","signature":"abc"},{"type":"tool_use","name":"f","input":{"a":true}}]}]}`, ""},
		{"chat", ProtocolChatCompletions, `{"messages":[{"role":"assistant","tool_calls":[{"function":{"name":"f","arguments":"{}"}}]},{"role":"tool","content":"ok"}]}`, ""},
		{"scalar", "", `{"input":"text"}`, ""},
		{"empty", "", `{"input":[]}`, ""},
		{"invalid-json", "", "{", "invalid_json"},
		{"opaque-error", "", `{"input":[{"type":"reasoning","encrypted_content":2}]}`, "invalid_opaque_block"},
		{"media", "", `{"input":[{"content":[{"type":"input_image"}]}]}`, "media_input"},
		{"reference", "", `{"input":[{"type":"item_reference"}]}`, "server_side_reference"},
		{"protocol", ProtocolMessages, `{"input":"x"}`, "protocol_mismatch"},
		{"server-context", "", `{"conversation":"x","input":"x"}`, "server_side_context"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := traceShape{captured: true, count: 123}
			off, on := parse(tc.body, tc.hint, nil), parse(tc.body, tc.hint, &s)
			if !reflect.DeepEqual(off, on) || on.reason != tc.reason {
				t.Fatalf("prediction input changed: disabled=%+v enabled=%+v", off, on)
			}
			if (tc.reason == "") != s.captured || tc.reason != "" && s.retainedBytes() != 0 {
				t.Fatal("failed parse published a shape")
			}
			if tc.name == "responses" {
				h := e.digest([]byte("x"))
				want := []string{
					"{\"reasoning\":{\"effort\":\"low\"}}\n", "\"tools\"\n",
					"[{\"name\":\"f\",\"parameters\":{\"properties\":{\"encrypted_content\":{\"type\":\"string\"}}}}]\n",
					"\"instructions\"\n", "\"i\"\n", "\"input\"\n",
					"{\"content\":[{\"text\":\"u\",\"type\":\"text\"}],\"role\":\"user\"}\n",
					fmt.Sprintf("{\"encrypted_content\":{\"shadow_opaque_hmac\":\"%x\"},\"number\":9007199254740993,\"type\":\"compaction\"}\n", h),
				}
				if !slices.Equal(on.parts, want) || on.opaque != 1 || !slices.Equal(on.hashes, [][32]byte{h}) ||
					on.identity != `"k"` || s.count != 5 || slices.Contains(s.block(1).kinds.labels(), "opaque") {
					t.Fatalf("canonical fixture or preamble changed: %+v", on)
				}
			}
		})
	}
}

func TestTraceShapeOutputRelations(t *testing.T) {
	e := shapeTestEngine(t)
	const user = `{"role":"user","content":"question"}`
	const assistant = `{"type":"message","role":"assistant","id":"generated","status":"completed","content":[{"type":"output_text","text":"answer","annotations":[]}]}`
	const replay = `{"role":"assistant","content":[{"type":"input_text","text":"answer"}]}`
	const next = `{"role":"user","content":"next"}`
	a := shapeSource(t, e, shapeBody(user), "["+assistant+"]")
	for _, tc := range []struct {
		name, body, input, output string
		known, raw, matched       int
		section                   string
	}{
		{"equal", shapeBody(user, assistant), "extended", "equal", 2, 2, 1, ""},
		{"normalized-replay", shapeBody(user, replay), "extended", "equal", 2, 1, 1, ""},
		{"appended", shapeBody(user, replay, next), "extended", "appended", 2, 1, 1, "append"},
		{"replaced", shapeBody(user, `{"role":"assistant","content":"different"}`), "extended", "replaced", 1, 1, 0, "output"},
		{"omitted-end", shapeBody(user), "equal", "omitted", 1, 1, 0, "output"},
		{"omitted-next-turn", shapeBody(user, next), "extended", "omitted", 1, 1, 0, "output"},
		{"different-input", shapeBody(next, assistant), "changed", "unknown", 0, 0, 0, "input"},
		{"shortened-input", shapeBody(), "shortened", "unknown", 0, 0, 0, "input"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cur := shapeInput(t, e, tc.body)
			d := compareTraceShapes(a.traceInput, a.traceOutput, cur, e, a.sharedNamespace)
			if d.SourceInputBlocks != 1 || d.SourceOutputBlocks != 1 || d.CurrentBlocks != cur.count ||
				d.InputRelation != tc.input || d.OutputRelation != tc.output || d.KnownPrefixBlocks != tc.known ||
				d.RawPrefixBlocks != tc.raw || d.MatchedOutputBlocks != tc.matched || d.Truncated || d.MiddleUnknown {
				t.Fatalf("wrong boundary or relation: %+v", d)
			}
			if (d.FirstDivergence == nil) != (tc.section == "") ||
				d.FirstDivergence != nil && (d.FirstDivergence.Index != tc.known || d.FirstDivergence.Section != tc.section) {
				t.Fatalf("first divergence: %+v", d.FirstDivergence)
			}
			if tc.name == "normalized-replay" {
				if d.FirstRawDivergence == nil || d.FirstRawDivergence.Index != 1 || len(d.Blocks) < 2 {
					t.Fatal("lost normalization-only difference")
				}
				old, now := d.Blocks[0], d.Blocks[1]
				if old.Side != "source_output" || now.Side != "current" || old.RawTag == now.RawTag || old.NormalizedTag != now.NormalizedTag ||
					old.RawBytes <= old.NormalizedBytes || old.NormalizedBytes != now.NormalizedBytes || old.Type != "message" || old.Role != "assistant" {
					t.Fatalf("pre/post metadata: %+v", d.Blocks)
				}
			}
			if tc.name == "appended" && (!slices.Contains(d.PrefixKinds, "assistant") || !slices.Equal(d.NewKinds, []string{"user", "text"})) {
				t.Fatalf("incorrect prefix/suffix kinds: %+v", d)
			}
		})
	}
	cur := shapeInput(t, e, shapeBody(user, next))
	d := compareTraceShapes(a.traceInput, traceShape{}, cur, e, a.sharedNamespace)
	if d.OutputRelation != "unavailable" || d.InputRelation != "extended" || d.KnownPrefixBlocks != 1 || d.SourceOutputBlocks != 0 {
		t.Fatalf("missing observation counted as omitted output: %+v", d)
	}
	d = compareTraceShapes(traceShape{}, a.traceOutput, cur, e, a.sharedNamespace)
	if d.InputRelation != "unavailable" || len(d.Blocks) != 0 || d.FirstDivergence != nil {
		t.Fatal("uncaptured source interpreted as an empty input")
	}
}

func TestTraceShapePartialAssistantToolAndCiphertext(t *testing.T) {
	e := shapeTestEngine(t)
	const user = `{"role":"user","content":"q"}`
	const call = `{"type":"function_call","call_id":"private-call","arguments":"private-args"}`
	const partial = `{"role":"assistant","content":[{"type":"output_text","text":"01234567"},{"type":"output_text","text":"89abcdefOLD"}]}`
	const changed = `{"role":"assistant","content":[{"type":"text","text":"0123456789abcdefNEW"}]}`
	const result = `{"role":"user","content":[{"type":"tool_result","content":[{"type":"text","text":"private result"}]}]}`
	a := shapeSource(t, e, shapeBody(user), "["+call+","+partial+"]")
	cur := shapeInput(t, e, shapeBody(user, call, changed, result))
	d := compareTraceShapes(a.traceInput, a.traceOutput, cur, e, a.sharedNamespace)
	if d.OutputRelation != "partial" || d.MatchedOutputBlocks != 1 || d.KnownPrefixBlocks != 2 ||
		d.FirstDivergence == nil || d.FirstDivergence.AssistantPrefixBytesAtLeast != 16 ||
		!slices.Contains(d.PrefixKinds, "tool_call") || !slices.Contains(d.NewKinds, "tool_result") || !slices.Contains(d.NewKinds, "assistant") {
		t.Fatalf("incomplete block or nested tool counted wrongly: %+v", d)
	}
	cur = shapeInput(t, e, shapeBody(user, call))
	if d := compareTraceShapes(a.traceInput, a.traceOutput, cur, e, a.sharedNamespace); d.OutputRelation != "partial" || d.MatchedOutputBlocks != 1 {
		t.Fatalf("missing final output block: %+v", d)
	}
	const opaque = `{"role":"assistant","content":[{"type":"thinking","signature":"private-cipher"},{"type":"tool_use","name":"private-name","input":{"text":"private-args"}}]}`
	cur = shapeInput(t, e, shapeBody(user, opaque))
	old := shapeSource(t, e, shapeBody(user), "["+opaque+"]")
	d = compareTraceShapes(old.traceInput, old.traceOutput, cur, e, old.sharedNamespace)
	if d.OutputRelation != "equal" || !slices.Contains(d.PrefixKinds, "opaque") || !slices.Contains(d.PrefixKinds, "reasoning") || !slices.Contains(d.PrefixKinds, "tool_call") {
		t.Fatalf("nested output kinds: %+v", d)
	}
	changedCipher := strings.Replace(opaque, "private-cipher", "changed-cipher", 1)
	cur = shapeInput(t, e, shapeBody(user, changedCipher))
	d = compareTraceShapes(old.traceInput, old.traceOutput, cur, e, old.sharedNamespace)
	if d.OutputRelation != "replaced" || d.FirstDivergence == nil || d.FirstDivergence.Section != "output" ||
		!slices.Contains(d.NewKinds, "opaque") || d.Blocks[0].NormalizedTag == d.Blocks[1].NormalizedTag {
		t.Fatalf("different ciphertext reused: %+v", d)
	}
	const prefixed = `{"role":"assistant","content":[{"type":"thinking","signature":"x"},{"type":"text","text":"0123456789abcdef"}]}`
	cur = shapeInput(t, e, shapeBody(user, call, prefixed))
	d = compareTraceShapes(a.traceInput, a.traceOutput, cur, e, a.sharedNamespace)
	if d.FirstDivergence == nil || d.FirstDivergence.AssistantPrefixBytesAtLeast != 0 {
		t.Fatal("text after a non-text piece claimed as a leading prefix")
	}
	pieces := make([]string, 3*traceNestedWindow)
	for i := range pieces {
		pieces[i] = `{"type":"text","text":"x"}`
	}
	pieces[len(pieces)-1] = `{"type":"redacted_thinking","data":"private-tail"}`
	cur = shapeInput(t, e, shapeBody(`{"role":"assistant","content":[`+strings.Join(pieces, ",")+`]}`))
	d = compareTraceShapes(cur, traceShape{}, cur, e, a.sharedNamespace)
	if !d.Truncated || !d.MiddleUnknown || d.InputRelation != "equal" || !slices.Contains(d.PrefixKinds, "unknown") ||
		!slices.Contains(d.PrefixKinds, "opaque") {
		t.Fatalf("missing nested tail evidence or truncation: %+v", d)
	}
}

func TestTraceShapePrivateStringsAndScopedTags(t *testing.T) {
	e := shapeTestEngine(t)
	const old = `{"type":"private-type","role":"private-role","private-key":{"type":"private-nested-type"},"content":"private-answer"}`
	const changed = `{"type":["private-array"],"role":{"private-role-key":1},"private-key":"private-change","content":"private-answer"}`
	source := shapeInput(t, e, shapeBody(old))
	cur := shapeInput(t, e, shapeBody(changed))
	if strings.Contains(fmt.Sprintf("%+v %+v", source, cur), "private-") {
		t.Fatal("raw string survived in retained shape")
	}
	delta := func(input traceShape, scope [32]byte) TraceDelta {
		return compareTraceShapes(source, traceShape{}, input, e, scope)
	}
	a, b := e.digest([]byte("tenant-a")), e.digest([]byte("tenant-b"))
	d := delta(cur, a)
	if d.FirstDivergence == nil || d.InputRelation != "changed" || len(d.Blocks) != 2 || !slices.Contains(d.NewKinds, "other") {
		t.Fatalf("unknown type not captured safely: %+v", d)
	}
	for _, block := range d.Blocks {
		if block.Type != "other" || block.Role != "other" || block.RawBytes == 0 || block.RawBytes != block.NormalizedBytes ||
			len(block.RawTag) != 24 || block.RawTag != block.NormalizedTag {
			t.Fatalf("unexpected safe metadata: %+v", block)
		}
		if _, err := hex.DecodeString(block.RawTag); err != nil {
			t.Fatal(err)
		}
	}
	serialized, err := json.Marshal(d)
	if err != nil || bytes.Contains(serialized, []byte("private-")) ||
		bytes.Contains(serialized, []byte(hex.EncodeToString(source.block(0).raw[:]))) {
		t.Fatal("log contains private text or an unscoped commitment")
	}
	if delta(source, a).Blocks[0].RawTag != d.Blocks[0].RawTag || delta(source, b).Blocks[0].RawTag == d.Blocks[0].RawTag ||
		d.Blocks[0].RawTag == d.Blocks[1].RawTag {
		t.Fatal("tags must identify equal bytes only within the supplied namespace")
	}
	noScope, _ := json.Marshal(delta(cur, [32]byte{}))
	if bytes.Contains(noScope, []byte(`_tag"`)) {
		t.Fatal("unscoped block tag escaped")
	}
}

func TestTraceShapeWindowsAndAggregateEvidence(t *testing.T) {
	e := shapeTestEngine(t)
	items := make([]string, 4*traceWindow)
	for i := range items {
		items[i] = fmt.Sprintf(`{"role":"user","content":"turn %d"}`, i)
	}
	output := make([]string, 3*traceWindow)
	for i := range output {
		output[i] = fmt.Sprintf(`{"role":"assistant","content":"answer %d"}`, i)
	}
	a := shapeSource(t, e, shapeBody(items...), "["+strings.Join(output, ",")+"]")
	if cap(a.traceInput.blocks) != 2*traceWindow || cap(a.traceOutput.blocks) != 2*traceWindow {
		t.Fatal("overlong shape did not retain exactly two windows")
	}
	combined := append(slices.Clone(items), output...)
	const next = `{"type":"function_call_output","output":"next"}`
	current := shapeInput(t, e, shapeBody(append(combined, next)...))
	d := compareTraceShapes(a.traceInput, a.traceOutput, current, e, a.sharedNamespace)
	if !d.Truncated || !d.MiddleUnknown || d.KnownPrefixBlocks != len(combined) || d.MatchedOutputBlocks != len(output) ||
		d.RawPrefixBlocks != traceWindow || d.FirstRawDivergence != nil || d.OutputRelation != "appended" ||
		d.FirstDivergence == nil || d.FirstDivergence.Index != len(combined) || !slices.Contains(d.NewKinds, "tool_result") ||
		!slices.Contains(d.PrefixKinds, "unknown") {
		t.Fatalf("combined commitment did not prove the normalized prefix: %+v", d)
	}
	// A changed discarded block and identical windows prove a difference,
	// without giving the position or kind of the first change.
	middle := slices.Clone(items)
	middle[2*traceWindow] = next
	current = shapeInput(t, e, shapeBody(middle...))
	d = compareTraceShapes(a.traceInput, traceShape{}, current, e, a.sharedNamespace)
	if d.InputRelation != "changed" || d.KnownPrefixBlocks != traceWindow || !d.MiddleUnknown ||
		d.FirstDivergence != nil || !slices.Equal(d.NewKinds, []string{"unknown"}) {
		t.Fatalf("invented a first divergence in the middle: %+v", d)
	}
	// The checkpoint just before the first retained tail block localizes a
	// difference there, despite the hidden middle.
	last := slices.Clone(items)
	tail := len(last) - traceWindow
	last[tail] = next
	current = shapeInput(t, e, shapeBody(last...))
	d = compareTraceShapes(a.traceInput, traceShape{}, current, e, a.sharedNamespace)
	if d.FirstDivergence == nil || d.FirstDivergence.Index != tail || d.KnownPrefixBlocks != tail || !slices.Contains(d.NewKinds, "tool_result") {
		t.Fatalf("tail difference not localized: %+v", d)
	}
}

func TestTraceShapeWorkAndSizeBounds(t *testing.T) {
	e := shapeTestEngine(t)
	items := make([]string, traceCommitBlocks+3*traceWindow)
	for i := range items {
		items[i] = `{"role":"user","content":"repeat"}`
	}
	source := shapeInput(t, e, shapeBody(items...))
	items[traceCommitBlocks+1] = `{"role":"user","content":"edit in omitted middle"}`
	cur := shapeInput(t, e, shapeBody(items...))
	d := compareTraceShapes(source, traceShape{}, cur, e, e.digest([]byte("tenant")))
	if source.end != (shapeID{}) || cur.end != (shapeID{}) || source.block(len(items)-1).normalized == (shapeID{}) ||
		!d.Truncated || !d.MiddleUnknown || d.InputRelation != "unknown" || d.KnownPrefixBlocks != traceWindow || d.FirstDivergence != nil {
		t.Fatalf("uncommitted middle claimed as exact: %+v", d)
	}
	backing := 2 * traceWindow * int(unsafe.Sizeof(shapeBlock{}))
	if source.retainedBytes() != backing || (traceShape{}).retainedBytes() != 0 {
		t.Fatalf("backing capacity accounted as %d instead of %d", source.retainedBytes(), backing)
	}
	t.Logf("max per input/output pair: %d backing bytes, %d bytes including inline structs", 2*backing, 2*(backing+int(unsafe.Sizeof(traceShape{}))))

	// Saturate every bounded list/label and use the largest counters. This
	// upper-bounds the serialization of an actual comparison on this platform.
	labels := (^shapeKinds(0)).labels()
	lim := int(^uint(0) >> 1)
	change := &TraceDivergence{lim, "output", labels, labels, traceTextPrefixLimit}
	worst := TraceDelta{SourceInputBlocks: lim, SourceOutputBlocks: lim, CurrentBlocks: lim, KnownPrefixBlocks: lim,
		RawPrefixBlocks: lim, MatchedOutputBlocks: lim, InputRelation: "unavailable", OutputRelation: "unavailable",
		PrefixKinds: labels, NewKinds: labels, FirstDivergence: change, FirstRawDivergence: change}
	for i := 0; i < traceMaxExamples; i++ {
		worst.Blocks = append(worst.Blocks, TraceBlock{"source_output", lim, "custom_tool_call_output", "assistant", lim, lim,
			strings.Repeat("a", 24), strings.Repeat("b", 24)})
	}
	raw, err := json.Marshal(worst)
	if err != nil || len(raw) >= 3<<10 {
		t.Fatalf("max JSON = %d bytes, err=%v", len(raw), err)
	}
	t.Logf("JSON envelope upper bound: %d bytes", len(raw))

	// A single huge item can exhaust the byte cap independently of the
	// number of records. Its type and original normalized length still fit.
	longText := strings.Repeat("x", traceSampleBytes+1)
	huge := shapeInput(t, e, shapeBody(`{"role":"assistant","content":"`+longText+`"}`))
	d = compareTraceShapes(huge, traceShape{}, huge, e, e.digest([]byte("tenant")))
	if !d.Truncated || d.InputRelation != "unknown" || d.KnownPrefixBlocks != 0 || len(d.Blocks) == 0 ||
		d.Blocks[0].NormalizedBytes <= traceSampleBytes || d.Blocks[0].NormalizedTag != "" || d.Blocks[0].RawTag != "" {
		t.Fatalf("oversized unfingerprinted item claimed as equal: %+v", d)
	}
	longer := shapeInput(t, e, shapeBody(`{"role":"assistant","content":"`+longText+`x"}`))
	d = compareTraceShapes(huge, traceShape{}, longer, e, e.digest([]byte("tenant")))
	if d.InputRelation != "changed" || d.FirstDivergence == nil || d.FirstDivergence.Index != 0 ||
		d.FirstDivergence.AssistantPrefixBytesAtLeast != traceTextPrefixLimit || d.KnownPrefixBlocks != 0 {
		t.Fatalf("different known lengths or bounded text prefix lost: %+v", d)
	}
}

func TestTraceShapeObserveOutputInstallation(t *testing.T) {
	e := shapeTestEngine(t)
	body := []byte(shapeBody(`{"role":"user","content":"question"}`))
	const first = `[{"role":"assistant","content":"first"}]`
	const second = `[{"role":"assistant","content":"second"}]`
	a := e.Begin(testScope(), body, byteEncoder, time.Now())
	defer a.Release()
	if a.ObserveOutput([]byte(`[{"type":"reasoning","encrypted_content":3}]`)) || a.traceOutput.captured {
		t.Fatal("invalid output installed trace metadata")
	}
	if !a.ObserveOutput([]byte(first)) {
		t.Fatal("first valid output rejected")
	}
	captured := a.traceOutput
	if !a.ObserveOutput([]byte(second)) || !reflect.DeepEqual(a.traceOutput, captured) ||
		captured.count != 1 || captured.end == (shapeID{}) || captured.base != a.traceInput.end {
		t.Fatal("duplicate terminal output changed its shape")
	}
	released := e.Begin(testScope(), body, byteEncoder, time.Now())
	released.Release()
	if !released.captureTrace || released.traceSlot || !released.ObserveOutput([]byte(first)) || released.traceOutput.captured {
		t.Fatal("released slot retained output or changed normal output indexing")
	}
	disabled := testEngine(t).Begin(testScope(), body, byteEncoder, time.Now())
	defer disabled.Release()
	if disabled.captureTrace || !disabled.ObserveOutput([]byte(first)) || disabled.traceOutput.captured || disabled.traceOutput.retainedBytes() != 0 {
		t.Fatal("disabled observer retained an output shape")
	}
}
