package promptcache

import (
	"encoding/hex"
	"time"
	"unsafe"
)

// An origin identifies a specific writer inside the observer process. It travels
// with the winning value, including across TTL refreshes, but never changes it.
// Zero represents an untracked/restored value; it is never guessed from usage.
type traceOrigin uint64

func (o traceOrigin) output() traceOrigin {
	if o == 0 {
		return 0
	}
	return o | 1
}
func (o traceOrigin) id() uint64 { return uint64(o >> 1) }

const (
	maxTraceSources    = 8192
	maxTraceBytes      = 24 << 20
	maxTraceInflight   = 256
	maxTraceHistoryAge = 2 * time.Hour
)

type traceMatch struct {
	written      time.Time
	hash         [32]byte
	origin       traceOrigin
	record       uint16
	recordEnd    bool
	local, value int
	store        string
}

type traceAttempt struct {
	traceLookupAt           time.Time
	traceID                 uint64
	captureTrace, traceSlot bool
	traceInput, traceOutput traceShape
	traceRaw, traceMeasured traceMatch
}

type traceSource struct {
	input, output                                traceShape
	id                                           uint64
	committed                                    time.Time
	inTokens, outTokens, estimated, opaque, size int
	captured, outputIndexed                      bool
}

type traceHistory struct {
	next            uint64
	inflight, bytes int
	byID            map[uint64]*traceSource
	order           [maxTraceSources]uint64
	oldest          int
}

func newTraceHistory() *traceHistory { return &traceHistory{byID: make(map[uint64]*traceSource)} }

func (a *Attempt) beginTrace() *traceShape {
	e := a.engine
	if e.trace == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	h := e.trace
	h.next++
	a.traceID = h.next
	if h.inflight >= maxTraceInflight {
		return nil
	}
	h.inflight++
	a.captureTrace, a.traceSlot = true, true
	return &a.traceInput
}

func (a *Attempt) releaseTraceLocked() {
	if a.traceSlot {
		a.engine.trace.inflight--
		a.traceSlot = false
	}
	a.traceInput, a.traceOutput = traceShape{}, traceShape{}
}
func (a *Attempt) releaseTraceSlot() {
	if !a.captureTrace {
		return
	}
	a.engine.mu.Lock()
	defer a.engine.mu.Unlock()
	a.releaseTraceLocked()
}

func (a *Attempt) inputOrigin() traceOrigin { return traceOrigin(a.traceID << 1) }

// ObservationID is unique only together with the logged process instance.
func (a *Attempt) ObservationID() uint64 {
	if a == nil {
		return 0
	}
	return a.traceID
}

func matchTrace(p point, item entry, store string) traceMatch {
	return traceMatch{written: item.written, hash: p.hash, origin: item.origin, record: p.record, recordEnd: p.anchor, local: p.tokens, value: item.inputTokens, store: store}
}
func (a *Attempt) rememberLocalMatch(p point, item entry, store string) {
	if a.traceID != 0 {
		a.traceRaw = matchTrace(p, item, store)
	}
}
func (a *Attempt) rememberMeasuredMatch(p point, item entry, store string) {
	if a.traceID != 0 {
		a.traceMeasured = matchTrace(p, item, store)
	}
}

// Called under the engine lock, on a committed request only. A stalled stream
// cannot pin the source of every prefix; the downstream attempt keeps only
// the immutable origin ID until its own observed usage arrives.
func (a *Attempt) saveTraceSource(input, output int, at time.Time) {
	if a.traceID == 0 {
		return
	}
	h := a.engine.trace
	s := &traceSource{id: a.traceID, committed: at, input: a.traceInput, output: a.traceOutput, inTokens: input, outTokens: output,
		estimated: a.EstimatedInputTokens, opaque: a.OpaqueBlocks, captured: a.traceSlot, outputIndexed: a.OutputIndexed}
	s.size = int(unsafe.Sizeof(*s)) + 128 + s.input.retainedBytes() + s.output.retainedBytes()
	// Include map/allocator overhead as well as backing allocations in the size
	// budget. The separate count limit also bounds map buckets/allocator slack.
	for len(h.byID) > 0 {
		old := h.byID[h.order[h.oldest]]
		if len(h.byID) < len(h.order) && h.bytes+s.size <= maxTraceBytes && at.Sub(old.committed) < maxTraceHistoryAge {
			break
		}
		h.oldest = (h.oldest + 1) % len(h.order)
		delete(h.byID, old.id)
		h.bytes -= old.size
	}
	if s.size > maxTraceBytes {
		return
	}
	h.order[(h.oldest+len(h.byID))%len(h.order)] = s.id
	h.byID[s.id] = s
	h.bytes += s.size
}

// FullHitDiagnostic describes the actual winning lookup, not a similar request
// found retrospectively by time or matching counts. Shape data is process-local
// and independent of the on-disk prefix index and upstream responses.
type FullHitDiagnostic struct {
	LookupAt                   string      `json:"lookup_at"`
	EntryWrittenAt             string      `json:"entry_last_written_at,omitempty"`
	Version                    int         `json:"version"`
	Basis                      string      `json:"basis"`
	SourceStatus               string      `json:"source_status"`
	ShapeStatus                string      `json:"shape_status"`
	SourceKind                 string      `json:"source_kind,omitempty"`
	SourceObservationID        uint64      `json:"source_observation_id,omitempty"`
	SourceCommittedAt          string      `json:"source_committed_at,omitempty"`
	SourceInputTokens          int         `json:"source_input_tokens"`
	SourceOutputTokens         int         `json:"source_output_tokens"`
	SourceEstimatedInputTokens int         `json:"source_estimated_input_tokens"`
	SourceOpaqueBlocks         int         `json:"source_opaque_blocks"`
	SourceOutputIndexed        bool        `json:"source_output_indexed"`
	SourceAnchorValue          int         `json:"source_anchor_value"`
	MatchedRecord              int         `json:"matched_record"`
	MatchedLocalTokens         int         `json:"matched_local_tokens"`
	MatchBoundary              string      `json:"match_boundary,omitempty"`
	MatchStore                 string      `json:"match_store,omitempty"`
	MatchFingerprint           string      `json:"match_fingerprint,omitempty"`
	Delta                      *TraceDelta `json:"delta,omitempty"`
}

// FullHitTrace must be requested before committing/releasing the current turn.
// The emitted object owns only bounded immutable summaries, not live cache state.
func (a *Attempt) FullHitTrace(input int) *FullHitDiagnostic {
	if a == nil || a.traceID == 0 || a.SkipReason != "" || input <= 0 {
		return nil
	}
	predicted, raw := a.Compare(input)
	if predicted != input {
		return nil
	}
	d := &FullHitDiagnostic{LookupAt: a.traceLookupAt.UTC().Format(time.RFC3339Nano), Version: 1, SourceStatus: "no_anchor", ShapeStatus: "unavailable"}
	win := a.traceMeasured
	if raw >= a.EstimatedInputTokens {
		d.Basis = "all_local_tokens_matched"
		win = a.traceRaw
	} else {
		d.Basis = "partial_anchor_cap"
	}
	if win.store == "" {
		return d
	}
	d.EntryWrittenAt = win.written.UTC().Format(time.RFC3339Nano)
	d.MatchStore = win.store
	d.MatchedLocalTokens = win.local
	d.MatchedRecord = int(win.record)
	d.SourceAnchorValue = win.value
	d.MatchBoundary = "token_step"
	if win.recordEnd {
		d.MatchBoundary = "record_end"
	}
	e := a.engine
	ns := a.sharedNamespace
	if win.store == "account" {
		ns = a.accountNamespace
	}
	key := e.key(ns, win.hash)
	d.MatchFingerprint = hex.EncodeToString(key[:12])
	if win.origin == 0 {
		d.SourceStatus = "origin_unavailable"
		return d
	}
	d.SourceObservationID = win.origin.id()
	d.SourceKind = "input"
	if win.origin&1 != 0 {
		d.SourceKind = "input_output"
	}
	e.mu.Lock()
	s := e.trace.byID[win.origin.id()]
	current, captured := a.traceInput, a.traceSlot
	e.mu.Unlock()
	if s == nil {
		d.SourceStatus = "history_evicted"
		return d
	}
	d.SourceStatus = "available"
	d.SourceCommittedAt = s.committed.UTC().Format(time.RFC3339Nano)
	d.SourceInputTokens, d.SourceOutputTokens = s.inTokens, s.outTokens
	d.SourceEstimatedInputTokens, d.SourceOpaqueBlocks, d.SourceOutputIndexed = s.estimated, s.opaque, s.outputIndexed
	switch {
	case !captured:
		d.ShapeStatus = "current_not_captured"
	case !s.captured:
		d.ShapeStatus = "source_not_captured"
	default:
		d.ShapeStatus = "compared"
		delta := compareTraceShapes(s.input, s.output, current, e, a.sharedNamespace)
		d.Delta = &delta
	}
	return d
}
