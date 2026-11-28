package promptcache

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash"
	"unsafe"
)

// A block is one nonempty controls/tools/system/instructions record, or one
// history item. Output uses the same history domain as input and messages.
// Raw means canonical decoded JSON before normalizeContent, not wire bytes.
const (
	traceWindow          = 8 // at each end
	traceCommitBlocks    = 1024
	traceCommitBytes     = 2 << 20
	traceSampleBytes     = 2 << 20
	traceRawNodes        = 8192
	traceNestedWindow    = 4
	traceNestedNodes     = 48
	traceMaxExamples     = 4
	traceTextPrefixLimit = 256
)

var traceTextSteps = [...]int{1, 4, 16, 64, traceTextPrefixLimit}

// Private, process-keyed commitments. Only the scoped tags in TraceBlock
// can leave this package. A zero commitment is treated as unavailable.
type shapeID [16]byte

type shapeBlock struct {
	raw, normalized, before, after shapeID
	text                           [len(traceTextSteps)]shapeID
	rawBytes, normalizedBytes      int
	typ, role                      string // constants from the allowlists only
	kinds                          shapeKinds
}

type traceShape struct {
	blocks                             []shapeBlock
	base, end                          shapeID
	count                              int
	captured, truncated, middleUnknown bool
}

// The owner already accounts for its inline traceShape. Every other retained
// byte is in this backing array; the block labels refer to static literals.
func (s traceShape) retainedBytes() int {
	return cap(s.blocks) * int(unsafe.Sizeof(shapeBlock{}))
}

func (s traceShape) index(slot int) int {
	if slot >= traceWindow && s.count > 2*traceWindow {
		return s.count - len(s.blocks) + slot
	}
	return slot
}

func (s traceShape) block(i int) *shapeBlock {
	if i < 0 || i >= s.count {
		return nil
	}
	if s.count > 2*traceWindow && i >= traceWindow {
		if i < s.count-traceWindow {
			return nil
		}
		i -= s.count - len(s.blocks)
	}
	return &s.blocks[i]
}

type shapeCapture struct {
	shape                    traceShape
	mac                      hash.Hash
	commitBytes, sampleBytes int
	rawBytes, rawNodes       int
}

func newShapeCapture(e *Engine) *shapeCapture {
	key := e.digest([]byte("promptcache/trace-shape/v1/" + e.instanceID))
	c := &shapeCapture{mac: hmac.New(sha256.New, key[:]), commitBytes: traceCommitBytes,
		sampleBytes: traceSampleBytes, rawBytes: traceSampleBytes, rawNodes: traceRawNodes}
	c.shape.captured = true
	c.shape.base = c.digest('S', nil)
	c.shape.end = c.shape.base
	return c
}

func (c *shapeCapture) digest(domain byte, data []byte) (id shapeID) {
	c.mac.Reset()
	_, _ = c.mac.Write([]byte{domain})
	_, _ = c.mac.Write(data)
	var sum [sha256.Size]byte
	copy(id[:], c.mac.Sum(sum[:0]))
	return id
}

func shapeDomain(field string) byte {
	switch field {
	case "controls":
		return 'C'
	case "tools":
		return 'T'
	case "system":
		return 'Y'
	case "instructions":
		return 'I'
	default: // messages, input, completed output
		return 'H'
	}
}

// All batches before history are single preamble records. History is the
// final batch, so both windows are known up front, even before normalization.
func (c *shapeCapture) before(field string, items []any, sanitize bool) int {
	s := &c.shape
	start := s.count
	s.count += len(items)
	n := min(s.count, 2*traceWindow)
	if n != len(s.blocks) {
		blocks := make([]shapeBlock, n)
		copy(blocks, s.blocks)
		s.blocks = blocks
	}
	s.truncated = s.truncated || s.count > n
	for slot := start; slot < n; slot++ {
		block := &s.blocks[slot]
		value := items[s.index(slot)-start]
		switch field {
		case "controls":
			block.typ, block.kinds = "controls", kindControls
		case "tools":
			block.typ, block.kinds = "tools", kindTools
		default:
			block.typ, block.role, _ = shapeHeader(value)
			left := traceNestedNodes
			block.kinds = contentKinds(value, &left)
			switch field {
			case "system":
				block.kinds |= kindSystem
			case "instructions":
				block.kinds |= kindInstructions
			}
			if block.role == "assistant" {
				c.assistantPieces(block, value)
			}
		}
		if block.kinds&kindUnknown != 0 {
			s.truncated, s.middleUnknown = true, true
		}
		if !sanitize {
			continue // after() has these exact canonical bytes already.
		}
		// Avoid a second marshal of an unbounded subtree (including a large
		// schema, a single huge string, or data deeper than normalizeContent).
		if c.allowRaw(value, 0) {
			if raw, err := canonicalJSON(value); err == nil {
				block.rawBytes = len(raw)
				block.raw = c.digest(shapeDomain(field), raw)
				continue
			}
		}
		s.truncated = true
	}
	return start
}

// Charge unescaped bytes and nodes before the additional canonicalization.
// JSON escaping can expand a byte by at most six. Serialization/HMAC work
// over all raw samples is thus bounded even if MaxBodyBytes is raised.
func (c *shapeCapture) allowRaw(value any, depth int) bool {
	if c.rawNodes == 0 || depth > 64 {
		return false
	}
	c.rawNodes--
	cost := 1
	switch v := value.(type) {
	case string:
		cost = len(v) + 2
	case json.Number:
		cost = len(v)
	case []any:
		if len(v) > c.rawNodes {
			return false
		}
		for _, item := range v {
			if !c.allowRaw(item, depth+1) {
				return false
			}
		}
	case map[string]any:
		if len(v) > c.rawNodes {
			return false
		}
		for key, item := range v {
			if len(key)+3 > c.rawBytes {
				return false
			}
			c.rawBytes -= len(key) + 3
			if !c.allowRaw(item, depth+1) {
				return false
			}
		}
	}
	if cost > c.rawBytes {
		return false
	}
	c.rawBytes -= cost
	return true
}

// Hash the canonical bytes the parser already produced. Retain a before/after
// checkpoint at each sampled block, so one matching HMAC can prove an entire
// hidden prefix, even across the source input/output boundary. After the work
// cap, still fingerprint the tail independently within its own byte budget.
func (c *shapeCapture) after(i int, field string, data []byte, sanitize bool) {
	s := &c.shape
	b := s.block(i)
	if b != nil {
		b.before = s.end
		b.normalizedBytes = len(data)
		if !sanitize {
			b.rawBytes = len(data)
		}
	}
	chain := s.end != (shapeID{}) && i < traceCommitBlocks && len(data) <= c.commitBytes
	if !chain {
		s.truncated = true
		s.end = shapeID{}
		if b == nil || len(data) > c.sampleBytes {
			return
		}
		c.sampleBytes -= len(data)
	}
	id := c.digest(shapeDomain(field), data)
	if chain {
		c.commitBytes -= len(data)
		var pair [2 * len(id)]byte
		copy(pair[:], s.end[:])
		copy(pair[len(id):], id[:])
		s.end = c.digest('P', pair[:])
	}
	if b != nil {
		b.normalized, b.after = id, s.end
		if !sanitize {
			b.raw = id
		}
	}
}

type shapeKinds uint16

const (
	kindControls shapeKinds = 1 << iota
	kindTools
	kindInstructions
	kindSystem
	kindDeveloper
	kindUser
	kindAssistant
	kindToolCall
	kindToolResult
	kindReasoning
	kindCompaction
	kindOpaque
	kindText
	kindOther
	kindUnknown
)

func (k shapeKinds) labels() []string {
	names := [...]string{"controls", "tools", "instructions", "system", "developer", "user", "assistant",
		"tool_call", "tool_result", "reasoning", "compaction", "opaque", "text", "other", "unknown"}
	result := make([]string, 0)
	for i, name := range names {
		if k&(1<<i) != 0 {
			result = append(result, name)
		}
	}
	return result
}

// Always return a literal from a finite vocabulary, never a decoded string.
type shapeLabel struct {
	name  string
	kinds shapeKinds
}

var shapeTypes = [...]shapeLabel{
	{"message", 0}, {"text", kindText}, {"input_text", kindText}, {"output_text", kindText},
	{"summary_text", kindText}, {"refusal", kindText}, {"reasoning", kindReasoning},
	{"thinking", kindReasoning}, {"redacted_thinking", kindReasoning}, {"compaction", kindCompaction},
	{"function_call", kindToolCall}, {"function_call_output", kindToolResult},
	{"custom_tool_call", kindToolCall}, {"custom_tool_call_output", kindToolResult},
	{"tool_use", kindToolCall}, {"tool_result", kindToolResult}, {"server_tool_use", kindToolCall},
}

var shapeRoles = [...]shapeLabel{
	{"user", kindUser}, {"assistant", kindAssistant}, {"developer", kindDeveloper}, {"system", kindSystem},
	{"tool", kindToolResult}, {"function", kindToolResult},
}

func safeShapeLabel(value any, allowed []shapeLabel) shapeLabel {
	if s, ok := value.(string); ok {
		for _, label := range allowed {
			if s == label.name {
				return label
			}
		}
	}
	return shapeLabel{"other", kindOther}
}

func shapeHeader(value any) (typ, role string, kinds shapeKinds) {
	switch v := value.(type) {
	case string:
		return "string", "", kindText
	case []any:
		return "array", "", 0
	case map[string]any:
		typ = "object"
		if raw, ok := v["type"]; ok {
			label := safeShapeLabel(raw, shapeTypes[:])
			typ, kinds = label.name, label.kinds
		}
		if raw, ok := v["role"]; ok {
			label := safeShapeLabel(raw, shapeRoles[:])
			role, kinds = label.name, kinds|label.kinds
		}
		return typ, role, kinds
	default:
		return "other", "", kindOther
	}
}

// Follow protocol content containers. Arbitrary tool arguments, user-defined
// schema/property names, and strings that happen to look like JSON are data.
func contentKinds(value any, left *int) shapeKinds {
	if *left == 0 {
		return kindUnknown
	}
	*left--
	typ, _, kinds := shapeHeader(value)
	switch v := value.(type) {
	case []any:
		n := min(len(v), 2*traceNestedWindow)
		for slot := 0; slot < n; slot++ {
			i := slot
			if slot >= traceNestedWindow && len(v) > n {
				i += len(v) - n
			}
			kinds |= contentKinds(v[i], left)
		}
		if len(v) > n {
			kinds |= kindUnknown
		}
	case map[string]any:
		cipher, _ := v["encrypted_content"].(string)
		signature, _ := v["signature"].(string)
		data, _ := v["data"].(string)
		if cipher != "" || signature != "" && (typ == "thinking" || typ == "redacted_thinking") || data != "" && typ == "redacted_thinking" {
			kinds |= kindOpaque
		}
		calls, _ := v["tool_calls"].([]any)
		call, _ := v["function_call"].(map[string]any)
		if len(calls) > 0 || len(call) > 0 {
			kinds |= kindToolCall
		}
		if child := v["content"]; child != nil {
			kinds |= contentKinds(child, left)
		}
		if child := v["output"]; kinds&kindToolResult != 0 && child != nil {
			kinds |= contentKinds(child, left)
		}
		if child := v["summary"]; kinds&kindReasoning != 0 && child != nil {
			kinds |= contentKinds(child, left)
		}
	}
	if kinds == 0 {
		return kindOther
	}
	return kinds
}

// Commit fixed byte checkpoints of leading assistant text only. Text may be
// split over adjacent content pieces. Stop at the first non-text piece; these
// witnesses never establish a token count or equality of the complete block.
func (c *shapeCapture) assistantPieces(block *shapeBlock, value any) {
	msg, ok := value.(map[string]any)
	if !ok {
		return
	}
	var buf [traceTextPrefixLimit]byte
	n := 0
	for i, piece := range promptItems(msg["content"], true) {
		if i == 2*traceNestedWindow || n == len(buf) {
			break
		}
		text, ok := piece.(string)
		if part, object := piece.(map[string]any); object {
			switch part["type"] {
			case "text", "input_text", "output_text":
				text, ok = part["text"].(string)
			}
		}
		if !ok {
			break
		}
		n += copy(buf[n:], text)
	}
	for i, size := range traceTextSteps {
		if size > n {
			break
		}
		block.text[i] = c.digest('A', buf[:size])
	}
}

// TraceDelta compares source input followed by captured source output to the
// current input. Prefix counters are proven lower bounds in whole blocks.
// NewKinds describes the current suffix starting at a localized difference.
// Unknown indicates missing evidence. All indexes are absolute, zero-based.
type TraceDelta struct {
	SourceInputBlocks   int              `json:"source_input_blocks"`
	SourceOutputBlocks  int              `json:"source_output_blocks"`
	CurrentBlocks       int              `json:"current_blocks"`
	KnownPrefixBlocks   int              `json:"known_prefix_blocks"`
	RawPrefixBlocks     int              `json:"raw_prefix_blocks"`
	MatchedOutputBlocks int              `json:"matched_output_blocks"`
	InputRelation       string           `json:"input_relation"`
	OutputRelation      string           `json:"output_relation"`
	PrefixKinds         []string         `json:"prefix_kinds"`
	NewKinds            []string         `json:"new_kinds"`
	Truncated           bool             `json:"truncated"`
	MiddleUnknown       bool             `json:"middle_unknown"`
	FirstDivergence     *TraceDivergence `json:"first_divergence,omitempty"`
	FirstRawDivergence  *TraceDivergence `json:"first_raw_divergence,omitempty"`
	Blocks              []TraceBlock     `json:"blocks,omitempty"`
}

type TraceDivergence struct {
	Index                       int      `json:"index"`
	Section                     string   `json:"section"`
	SourceKinds                 []string `json:"source_kinds"`
	CurrentKinds                []string `json:"current_kinds"`
	AssistantPrefixBytesAtLeast int      `json:"assistant_prefix_bytes_at_least,omitempty"`
}

// TraceBlock identifies a selected record inside the supplied tenant namespace.
// Both lengths count canonical JSON bytes, excluding record delimiters.
type TraceBlock struct {
	Side            string `json:"side"`
	Index           int    `json:"index"`
	Type            string `json:"type"`
	Role            string `json:"role,omitempty"`
	RawBytes        int    `json:"raw_bytes,omitempty"`
	NormalizedBytes int    `json:"normalized_bytes,omitempty"`
	RawTag          string `json:"raw_tag,omitempty"`
	NormalizedTag   string `json:"normalized_tag,omitempty"`
}

type shapeHistory struct{ input, output traceShape }

func (h shapeHistory) block(i int) *shapeBlock {
	if i < h.input.count {
		return h.input.block(i)
	}
	return h.output.block(i - h.input.count)
}

// checkpoint(n) commits to all n preceding blocks, including the discarded
// middle. The output's chain starts at the captured input's final commitment.
func (s traceShape) checkpoint(n int) shapeID {
	switch n {
	case 0:
		return s.base
	case s.count:
		return s.end
	}
	if b := s.block(n); b != nil {
		return b.before
	}
	if b := s.block(n - 1); b != nil {
		return b.after
	}
	return shapeID{}
}

func (h shapeHistory) checkpoint(n int) shapeID {
	if n <= h.input.count {
		return h.input.checkpoint(n)
	}
	if h.output.base != h.input.end {
		return shapeID{}
	}
	return h.output.checkpoint(n - h.input.count)
}

// Different exact lengths disprove equality even when a large block exceeded
// the digest budget. Equal lengths alone never extend a known prefix.
func compareShapeBlock(a, b *shapeBlock, raw bool) (equal, known bool) {
	if a == nil || b == nil {
		return false, false
	}
	x, y, nx, ny := a.normalized, b.normalized, a.normalizedBytes, b.normalizedBytes
	if raw {
		x, y, nx, ny = a.raw, b.raw, a.rawBytes, b.rawBytes
	}
	if nx != 0 && ny != 0 && nx != ny {
		return false, true
	}
	if x == (shapeID{}) || y == (shapeID{}) {
		return false, false
	}
	return x == y, true
}

func kindsAt(b *shapeBlock, exists bool) shapeKinds {
	if b != nil {
		return b.kinds
	}
	if exists {
		return kindUnknown
	}
	return 0
}

func (s traceShape) rangeKinds(start, end int) shapeKinds {
	var kinds shapeKinds
	seen := 0
	for slot := range s.blocks {
		if i := s.index(slot); start <= i && i < end {
			kinds |= s.blocks[slot].kinds
			seen++
		}
	}
	if seen < end-start {
		kinds |= kindUnknown
	}
	return kinds
}

func (h shapeHistory) divergence(i int, current traceShape) *TraceDivergence {
	total := h.input.count + h.output.count
	old, now := h.block(i), current.block(i)
	d := &TraceDivergence{Index: i, Section: "append", SourceKinds: kindsAt(old, i < total).labels(),
		CurrentKinds: kindsAt(now, i < current.count).labels()}
	if i < h.input.count {
		d.Section = "input"
	} else if i < total {
		d.Section = "output"
	}
	if old != nil && now != nil {
		for step, size := range traceTextSteps {
			if old.text[step] == (shapeID{}) || old.text[step] != now.text[step] {
				break
			}
			d.AssistantPrefixBytesAtLeast = size
		}
	}
	return d
}

type shapeEvidence struct {
	prefix      int // [0, prefix) is known equal.
	differentBy int // at least one difference in [0, differentBy), if nonzero.
	first       *TraceDivergence
}

func (m *shapeEvidence) difference(n int) {
	if m.differentBy == 0 || n < m.differentBy {
		m.differentBy = n
	}
}

func (h shapeHistory) compare(current traceShape, raw bool) shapeEvidence {
	total := h.input.count + h.output.count
	overlap := min(total, current.count)
	var m shapeEvidence
	for slot := range current.blocks {
		i := current.index(slot)
		if i < overlap {
			if equal, known := compareShapeBlock(h.block(i), &current.blocks[slot], raw); known && !equal {
				m.difference(i + 1)
			}
		}
		if raw {
			continue // raw records outside the two windows were never marshaled.
		}
		for _, n := range [...]int{i, i + 1} {
			if n == 0 || n > overlap {
				continue
			}
			a, b := h.checkpoint(n), current.checkpoint(n)
			if a == (shapeID{}) || b == (shapeID{}) {
				continue
			}
			if a == b {
				m.prefix = max(m.prefix, n)
			} else {
				m.difference(n)
			}
		}
	}
	for m.prefix < overlap {
		equal, known := compareShapeBlock(h.block(m.prefix), current.block(m.prefix), raw)
		if !known {
			return m
		}
		if !equal {
			m.first = h.divergence(m.prefix, current)
			return m
		}
		m.prefix++
	}
	if total != current.count {
		m.first = h.divergence(overlap, current)
	}
	return m
}

func (h shapeHistory) outputRelation(current traceShape, m shapeEvidence) string {
	if !h.output.captured || h.output.count == 0 {
		return "unavailable"
	}
	start, end := h.input.count, h.input.count+h.output.count
	switch {
	case m.prefix < start:
		return "unknown" // input did not establish the historical output boundary.
	case current.count == start:
		return "omitted"
	case m.prefix == end:
		if current.count == end {
			return "equal"
		}
		return "appended"
	case m.first == nil && m.differentBy == 0:
		return "unknown"
	case m.prefix > start:
		return "partial" // at least one full output block survived, then a change/end.
	case m.first == nil:
		return "unknown" // some difference is proved, its location is not.
	}
	// A fresh user turn or tool result at the old assistant/call boundary
	// omits that output there. This says nothing about later occurrences.
	old, now := h.output.block(0), current.block(start)
	if old != nil && now != nil && old.kinds&(kindAssistant|kindToolCall|kindReasoning|kindCompaction) != 0 &&
		(now.role == "user" || now.kinds&kindToolResult != 0 && now.kinds&kindAssistant == 0) {
		return "omitted"
	}
	return "replaced"
}

func compareTraceShapes(sourceInput, sourceOutput, current traceShape, e *Engine, scope [32]byte) TraceDelta {
	h := shapeHistory{sourceInput, sourceOutput}
	d := TraceDelta{SourceInputBlocks: sourceInput.count, SourceOutputBlocks: sourceOutput.count, CurrentBlocks: current.count,
		InputRelation: "unavailable", OutputRelation: "unavailable", PrefixKinds: []string{}, NewKinds: []string{},
		Truncated: sourceInput.truncated || sourceOutput.truncated || current.truncated}
	if !sourceInput.captured || !current.captured || sourceInput.base != current.base {
		return d
	}
	norm, raw := h.compare(current, false), h.compare(current, true)
	d.KnownPrefixBlocks, d.RawPrefixBlocks = norm.prefix, raw.prefix
	d.MatchedOutputBlocks = max(0, norm.prefix-sourceInput.count)
	d.FirstDivergence, d.FirstRawDivergence = norm.first, raw.first
	overlap := min(sourceInput.count+sourceOutput.count, current.count)
	d.MiddleUnknown = sourceInput.middleUnknown || sourceOutput.middleUnknown || current.middleUnknown ||
		max(sourceInput.count, sourceOutput.count, current.count) > 2*traceWindow ||
		norm.first == nil && norm.prefix < overlap || raw.first == nil && raw.prefix < overlap
	d.PrefixKinds = current.rangeKinds(0, norm.prefix).labels()
	if norm.first != nil {
		d.NewKinds = current.rangeKinds(norm.prefix, current.count).labels()
	} else if norm.prefix < overlap {
		d.NewKinds = kindUnknown.labels()
	}
	switch n := min(sourceInput.count, current.count); {
	case norm.prefix < n:
		d.InputRelation = "unknown"
		if norm.differentBy != 0 && norm.differentBy <= n {
			d.InputRelation = "changed"
		}
	case current.count > sourceInput.count:
		d.InputRelation = "extended"
	case current.count < sourceInput.count:
		d.InputRelation = "shortened"
	default:
		d.InputRelation = "equal"
	}
	d.OutputRelation = h.outputRelation(current, norm)
	d.selectBlocks(h, current, e, scope)
	return d
}

// Rekey the private 128-bit commitment in a separate reporting domain. A
// missing namespace must never fall back to a process-wide log fingerprint.
func scopedShapeTag(e *Engine, scope [32]byte, id shapeID) string {
	if e == nil || scope == ([32]byte{}) || id == (shapeID{}) {
		return ""
	}
	var padded [32]byte
	copy(padded[:], id[:])
	copy(padded[len(id):], "trace-block/v1")
	tag := e.key(scope, padded)
	return hex.EncodeToString(tag[:12])
}

func (d *TraceDelta) selectBlocks(h shapeHistory, current traceShape, e *Engine, scope [32]byte) {
	add := func(side string, i int, b *shapeBlock) {
		if b == nil || len(d.Blocks) >= traceMaxExamples {
			return
		}
		for _, sample := range d.Blocks {
			if sample.Side == side && sample.Index == i {
				return
			}
		}
		d.Blocks = append(d.Blocks, TraceBlock{Side: side, Index: i, Type: b.typ, Role: b.role,
			RawBytes: b.rawBytes, NormalizedBytes: b.normalizedBytes,
			RawTag: scopedShapeTag(e, scope, b.raw), NormalizedTag: scopedShapeTag(e, scope, b.normalized)})
	}
	pair := func(i int) {
		side := "source_input"
		if i >= h.input.count {
			side = "source_output"
		}
		add(side, i, h.block(i))
		add("current", i, current.block(i))
	}
	for _, first := range [...]*TraceDivergence{d.FirstDivergence, d.FirstRawDivergence} {
		if first != nil {
			pair(first.Index)
		}
	}
	pair(h.input.count)
	pair(h.input.count - 1)
}
