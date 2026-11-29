package promptcache

import (
	"math/bits"
	"time"
)

// One immutable measurement is shared by all stores written by a completion.
// Entries need only one extra pointer. Legacy restored peaks have no source.
type anchorMeasurement int

type datedMeasurement struct {
	value anchorMeasurement // positive: direct input, negative: input + output
	at    time.Time
}

func (m anchorMeasurement) tokens() int {
	if m < 0 {
		return -int(m)
	}
	return int(m)
}

func (m *datedMeasurement) updated(current *datedMeasurement) *datedMeasurement {
	if m == nil {
		return current
	}
	if current == nil || current.value < 0 && m.value > 0 {
		return m
	}
	if current.value > 0 && m.value < 0 || !current.at.Before(m.at) {
		return current
	}
	return m
}

type anchorSource uint8

const (
	sourceAccount anchorSource = iota // within a kind, prefer the account and route
	sourceShared
	sourceProtected
)

func (s anchorSource) name() string {
	switch s {
	case sourceAccount:
		return "account"
	case sourceShared:
		return "shared"
	default:
		return "protected"
	}
}

type boundarySources [3]*datedMeasurement

func (b *boundarySources) add(m *datedMeasurement, s anchorSource, minimum int) {
	if m != nil && m.value.tokens() >= minimum {
		b[s] = m
	}
}

type frozenAnchor struct {
	measurement anchorMeasurement
	local       int
	record      uint16
	source      anchorSource
}

type observedMatch struct {
	fullRecord, rawTailPlain bool
	rawLocal                 int
	anchors                  []frozenAnchor // ascending position. Last is the preferred usable evidence.
}

func (a *Attempt) rememberObservedRaw(p point) { a.observedMatch.rememberObservedRaw(p) }

func (a *observedMatch) rememberObservedRaw(p point) {
	if p.tokens > a.rawLocal {
		a.rawLocal, a.rawTailPlain = p.tokens, p.tailPlain
	} else if p.tokens == a.rawLocal && p.tailPlain {
		a.rawTailPlain = true
	}
}

func (a *Attempt) addObservedBoundary(p point, b boundarySources) {
	a.observedMatch.addObservedBoundary(p, b)
}

func (a *observedMatch) addObservedBoundary(p point, b boundarySources) {
	if b == (boundarySources{}) {
		return
	}
	// Process the least preferred first: a later/stronger candidate with an
	// equal or smaller value is compatible for every input the old one could
	// satisfy. Discard only these dominated entries, never an arbitrary fifth
	// fallback. The total is bounded by three times the request record limit.
	order := [...]anchorSource{sourceProtected, sourceShared, sourceAccount}
	if b[sourceProtected] != nil && b[sourceShared] != nil && b[sourceProtected].at.After(b[sourceShared].at) {
		order[0], order[1] = order[1], order[0]
	}
	for _, direct := range [...]bool{false, true} {
		for _, i := range order {
			if b[i] == nil {
				continue
			}
			m := b[i].value
			if (m > 0) != direct {
				continue
			}
			for len(a.anchors) > 0 && a.anchors[len(a.anchors)-1].measurement.tokens() >= m.tokens() {
				a.anchors = a.anchors[:len(a.anchors)-1]
			}
			a.anchors = append(a.anchors, frozenAnchor{measurement: m, local: p.tokens, record: p.record, source: i})
		}
	}
}

// ObservedEstimate is a prefix prediction independent of prices and upstream
// cache reads. Unknown is distinct from a measured numeric miss.
type ObservedEstimate struct {
	Tokens, RatioOnlyTokens, CandidateCount             int
	Known, FullRecordMatched, CandidateTruncated        bool
	Status                                              string
	AnchorKind, AnchorStore                             string
	AnchorRecord, AnchorLocalTokens, MatchedLocalTokens int
	TailPlain                                           bool
}

// FrozenBillingPrediction shares only the immutable send-time matches. It
// owns no reservation, output state, or once/lock from the live attempt.
func (a *Attempt) FrozenBillingPrediction() func(int) ObservedEstimate {
	if a == nil || a.SkipReason != "" {
		return nil
	}
	view := Attempt{observedMatch: a.billingMatch, engine: a.engine,
		EstimatedInputTokens: a.EstimatedInputTokens, MatchedPrefixTokens: a.billingMatchedPrefixTokens,
		MatchedInputTokens: a.billingMatchedInputTokens, OpaqueBlocks: a.OpaqueBlocks}
	return view.CompareObserved
}

func prefixRatio(input, matched, estimated int) int {
	hi, lo := bits.Mul64(uint64(input), uint64(matched))
	q, _ := bits.Div64(hi, lo, uint64(estimated))
	return int(q)
}

func (a *Attempt) CompareObserved(input int) ObservedEstimate {
	if a == nil || a.SkipReason != "" || input <= 0 || a.EstimatedInputTokens <= 0 {
		return ObservedEstimate{Status: "invalid_input"}
	}
	legacy, legacyRaw := a.Compare(input)
	v := ObservedEstimate{RatioOnlyTokens: legacy, FullRecordMatched: a.fullRecord, CandidateCount: len(a.anchors), MatchedLocalTokens: a.rawLocal, TailPlain: a.rawTailPlain}
	if legacy == input && legacyRaw < a.EstimatedInputTokens {
		v.RatioOnlyTokens = prefixRatio(input, legacyRaw, a.EstimatedInputTokens)
	}
	if a.engine != nil && input < a.engine.options.MinPrefixTokens {
		v.Known, v.Status = true, "below_min"
		return v
	}
	if a.fullRecord {
		v.Known, v.Tokens, v.Status = true, input, "exact_full"
		return v
	}
	for i := len(a.anchors) - 1; i >= 0; i-- {
		c := a.anchors[i]
		if n := c.measurement.tokens(); n > 0 && n < input {
			v.Known, v.Tokens, v.Status = true, n, "anchor_hit"
			v.AnchorKind = "direct_input"
			if c.measurement < 0 {
				v.AnchorKind = "input_plus_output"
			}
			v.AnchorStore, v.AnchorRecord, v.AnchorLocalTokens = c.source.name(), int(c.record), c.local
			return v
		}
	}
	switch {
	case a.rawLocal >= a.EstimatedInputTokens:
		v.Status = "record_end_unproven"
	case a.rawLocal > 0 && a.rawTailPlain:
		v.Known, v.Tokens, v.Status = true, prefixRatio(input, a.rawLocal, a.EstimatedInputTokens), "plain_ratio"
	case a.rawLocal > 0:
		v.Status = "unmatched_tail_opaque"
	case len(a.anchors) > 0:
		v.Status = "no_compatible_anchor"
	default:
		v.Known, v.Status = true, "cold_or_miss"
	}
	return v
}
