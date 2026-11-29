package promptcache

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestPromptPartsWithOpaqueCounts(t *testing.T) {
	e := shapeTestEngine(t)
	body := []byte(`{
		"input":[{"role":"user","content":"before"},
			{"signature":"repeat","type":"redacted_thinking","nested":{"encrypted_content":"nested"},"data":"payload"},
			{"role":"assistant","content":[{"type":"output_text","annotations":[{"encrypted_content":"discarded"}],"text":"after"}]},
			{"type":"compaction","encrypted_content":"repeat"}],
		"instructions":[{"type":"thinking","signature":"first"},{"encrypted_content":"second"}],
		"tools":[{"properties":{"encrypted_content":{"type":"string"}}}],
		"reasoning":{"encrypted_content":"control"},"prompt_cache_key":"k"}`)
	marker := func(s string) string { return fmt.Sprintf(`{"shadow_opaque_hmac":"%x"}`, e.digest([]byte(s))) }
	want := []struct {
		record string
		count  uint16
	}{
		{`{"reasoning":{"encrypted_content":"control"}}`, 0},
		{`"tools"`, 0},
		{`[{"properties":{"encrypted_content":{"type":"string"}}}]`, 0},
		{`"instructions"`, 0},
		{fmt.Sprintf(`[{"signature":%s,"type":"thinking"},{"encrypted_content":%s}]`, marker("first"), marker("second")), 2},
		{`"input"`, 2},
		{`{"content":"before","role":"user"}`, 2},
		{fmt.Sprintf(`{"data":%s,"nested":{"encrypted_content":%s},"signature":%s,"type":"redacted_thinking"}`, marker("payload"), marker("nested"), marker("repeat")), 5},
		{`{"content":[{"text":"after","type":"text"}],"role":"assistant"}`, 5},
		{fmt.Sprintf(`{"encrypted_content":%s,"type":"compaction"}`, marker("repeat")), 6},
	}
	var shape traceShape
	parts, counts, protocol, layout, identity, opaque, hashes, reason := e.promptPartsWithOpaqueCounts(body, "", &shape)
	if reason != "" || protocol != ProtocolResponses || layout != "records_v3_responses" || identity != `"k"` || opaque != 6 || len(hashes) != opaque {
		t.Fatalf("reason=%q protocol=%q layout=%q identity=%q opaque=%d hashes=%d", reason, protocol, layout, identity, opaque, len(hashes))
	}
	if len(parts) != len(want) || len(counts) != len(want) {
		t.Fatalf("got %d parts and %d counts, want %d of each", len(parts), len(counts), len(want))
	}
	for i, w := range want {
		if parts[i] != w.record+"\n" || counts[i] != w.count {
			t.Errorf("part %d = (%q, %d), want (%q, %d)", i, parts[i], counts[i], w.record+"\n", w.count)
		}
	}
	for i, s := range []string{"first", "second", "payload", "nested", "repeat", "repeat"} {
		if hashes[i] != e.digest([]byte(s)) {
			t.Errorf("opaque hash %d does not match %q", i, s)
		}
	}
	if !shape.captured || shape.count != 7 || shape.block(2).raw == shape.block(2).normalized {
		t.Fatal("missing pre-normalization shape for the instructions record")
	}
}

func TestPromptOpaqueCountsLayouts(t *testing.T) {
	e := testEngine(t)
	for _, tc := range []struct {
		name, hint, body string
		parts            int
		counts           []uint16
	}{
		{"messages", ProtocolMessages, `{"messages":[{"content":[{"type":"thinking","signature":"a"},{"type":"redacted_thinking","data":"b"}]},"next"],"system":[{"encrypted_content":"s"}]}`, 6, []uint16{0, 0, 1, 1, 3, 3}},
		{"chat", ProtocolChatCompletions, `{"system":{"encrypted_content":"ignored"},"messages":["first",{"encrypted_content":"x"},"last"]}`, 5, []uint16{0, 0, 0, 1, 1}},
		{"single-object", "", `{"input":{"type":"reasoning","encrypted_content":"x"}}`, 3, []uint16{0, 0, 1}},
		{"plain", "", `{"text":{"encrypted_content":"schema"},"tools":[{"encrypted_content":"schema"}],"input":[{"signature":"plain","data":"plain","encrypted_content":null},{"type":"thinking","signature":""},{"shadow_opaque_hmac":"literal"}]}`, 7, nil},
		{"empty", "", `{"input":[]}`, 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parts, counts, _, _, _, opaque, hashes, reason := e.promptPartsWithOpaqueCounts([]byte(tc.body), tc.hint, nil)
			if reason != "" || len(parts) != tc.parts || !slices.Equal(counts, tc.counts) || (counts == nil) != (tc.counts == nil) {
				t.Fatalf("reason=%q parts=%d counts=%v, want %d and %v", reason, len(parts), counts, tc.parts, tc.counts)
			}
			if opaque != len(hashes) || counts == nil && opaque != 0 || counts != nil && int(counts[len(counts)-1]) != opaque {
				t.Fatalf("inconsistent total %d, hashes=%d counts=%v", opaque, len(hashes), counts)
			}
		})
	}
}

func TestPromptOpaqueCountsOutputReplay(t *testing.T) {
	e := shapeTestEngine(t)
	const user = `{"role":"user","content":"question"}`
	const reasoning = `{"type":"reasoning","encrypted_content":"r"}`
	const output = `{"type":"message","id":"generated","role":"assistant","content":[{"type":"redacted_thinking","signature":"s","data":"d"},{"type":"output_text","text":"a","annotations":[]}]}`
	const replay = `{"role":"assistant","content":[{"data":"d","signature":"s","type":"redacted_thinking"},{"type":"input_text","text":"a"}]}`
	a := shapeSource(t, e, shapeBody(user), "["+output+","+reasoning+"]")
	var shape traceShape
	parts, counts, _, _, _, _, hashes, reason := e.promptPartsWithOpaqueCounts([]byte(shapeBody(user, replay, reasoning)), "", &shape)
	if reason != "" || !slices.Equal(counts, []uint16{0, 0, 0, 2, 3}) || len(hashes) != len(a.outputOpaqueKeys) {
		t.Fatalf("replay reason=%q counts=%v hashes=%d output keys=%d", reason, counts, len(hashes), len(a.outputOpaqueKeys))
	}
	var recordHash [32]byte
	for _, part := range parts {
		recordHash = e.recordDigest(recordHash, []byte(part))
	}
	if recordHash != a.outputHash || shape.end != a.traceOutput.end || shape.block(1).raw == a.traceOutput.block(0).raw {
		t.Fatal("output and replay should share normalized fingerprints and have distinct raw message shapes")
	}
	for i, h := range hashes {
		if a.outputOpaqueKeys[i] != e.opaqueKey(a.sharedNamespace, h) {
			t.Errorf("opaque output key %d differs from replay", i)
		}
	}
}

func TestPromptOpaqueCountsSplitDepth(t *testing.T) {
	e := testEngine(t)
	boundary := strings.Repeat("[", 63) + `{"encrypted_content":"x"}` + strings.Repeat("]", 63)
	var shape traceShape
	_, counts, _, _, _, _, _, reason := e.promptPartsWithOpaqueCounts([]byte(shapeBody(boundary)), "", &shape)
	if reason != "" || !slices.Equal(counts, []uint16{0, 0, 1}) {
		t.Fatalf("depth 64: reason=%q counts=%v", reason, counts)
	}
	_, _, _, _, _, _, _, reason = e.promptPartsWithOpaqueCounts([]byte(shapeBody("["+boundary+"]")), "", &shape)
	if reason != "prompt_depth_limit" || shape.captured {
		t.Fatalf("depth 65: reason=%q captured=%v", reason, shape.captured)
	}
}
