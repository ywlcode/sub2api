// Package promptcache estimates prompt-prefix reuse for observation only.
// It stores keyed fingerprints and counters, never prompts or model responses.
package promptcache

import (
	"bytes"
	"container/list"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"time"
)

// DefaultMaxRetainedPoints bounds the fingerprints held by all active attempts on one engine.
const DefaultMaxRetainedPoints = 65536

// Billing evidence is intentionally much shorter lived than diagnostic
// fingerprints. Upstream prompt caches may expire after only a few idle
// minutes, so a long local TTL must never create a billing discount.
const billingEvidenceMaxAge = 5 * time.Minute

type Options struct {
	TraceFullHits                                               bool // Primary-only, bounded diagnostics; never consulted by Compare.
	TTL                                                         time.Duration
	MinPrefixTokens, PrefixTokensStep, MaxEntries, MaxBodyBytes int
	MaxRetainedPoints                                           int // In-flight input and output fingerprints.
}

func (o Options) Defaults() Options {
	if o.TTL <= 0 {
		o.TTL = time.Hour
	}
	if o.MinPrefixTokens <= 0 {
		o.MinPrefixTokens = 1024
	}
	if o.PrefixTokensStep <= 0 {
		o.PrefixTokensStep = 128
	}
	if o.MaxEntries <= 0 {
		o.MaxEntries = 1000000
	}
	if o.MaxBodyBytes <= 0 {
		o.MaxBodyBytes = 8 << 20
	}
	if o.MaxRetainedPoints <= 0 {
		o.MaxRetainedPoints = DefaultMaxRetainedPoints
	}
	return o
}

type Scope struct {
	Tenant, Platform, Model string
	UserID                  int64
	BillingLookupEnabled    bool
	AccountID               int64
	Protocol                string
	RoutingFingerprint      string
}

const billingContentNamespaceVersion = "prompt-cache-max-content-v1"

const (
	ProtocolResponses       = "responses"
	ProtocolChatCompletions = "chat_completions"
	ProtocolMessages        = "messages"
)

type Encode func(string) ([]uint, error)

type point struct {
	hash      [32]byte
	tokens    int
	anchor    bool
	tailPlain bool   // True only if no uncountable block can follow this exact checkpoint.
	record    uint16 // 1-based canonical part, shared by its token checkpoints.
}
type entry struct {
	key              [32]byte
	expires, written time.Time
	inputTokens      int
	origin           traceOrigin       // Process-local; old/restored entries deliberately have no origin.
	latest           *datedMeasurement // Not restored from legacy peaks in S2PCV4.
}

type Engine struct {
	prefixCache
	shared, warm        prefixCache
	anchors, opaqueSeen prefixCache
	mu                  sync.Mutex
	options             Options
	secret              [32]byte
	instanceID          string
	retainedPoints      int
	stateRevision       uint64
	trace               *traceHistory
}

type prefixCache struct {
	entries                        map[[32]byte]*list.Element
	lru                            *list.List
	limit                          int
	evictions                      uint64
	liveEvictions, expiredReclaims uint64
}

func newPrefixCache(limit int) prefixCache {
	return prefixCache{entries: make(map[[32]byte]*list.Element), lru: list.New(), limit: limit}
}

const maxAttemptPoints = 16384

func New(options Options) (*Engine, error) {
	opts := options.Defaults()
	accountLimit := max(1, opts.MaxEntries/4)
	anchorLimit := min(100000, opts.MaxEntries/10)
	e := &Engine{options: opts, prefixCache: newPrefixCache(accountLimit), shared: newPrefixCache(opts.MaxEntries - accountLimit - anchorLimit), warm: newPrefixCache(min(10000, max(16, opts.MaxEntries))), anchors: newPrefixCache(anchorLimit), opaqueSeen: newPrefixCache(min(10000, opts.MaxEntries))}
	if opts.TraceFullHits {
		e.trace = newTraceHistory()
	}
	if _, err := rand.Read(e.secret[:]); err != nil {
		return nil, err
	}
	instance := sha256.Sum256(e.secret[:])
	e.instanceID = hex.EncodeToString(instance[:8])
	return e, nil
}

func (e *Engine) InstanceID() string { return e.instanceID }
func (e *Engine) Options() Options   { return e.options }
func (e *Engine) MaxBodyBytes() int  { return e.options.MaxBodyBytes }
func (e *Engine) CacheCapacities() (account, shared, warm int) {
	return e.limit, e.shared.limit, e.warm.limit
}

// RoutingFingerprint hashes actual outbound routing headers. Raw session or
// conversation identifiers are not retained by the cache or written to logs.
func (e *Engine) RoutingFingerprint(session, conversation string) string {
	if session == "" && conversation == "" {
		return ""
	}
	raw, _ := json.Marshal([]string{session, conversation})
	digest := e.digest(raw)
	return hex.EncodeToString(digest[:])
}

// Attempt retains prompt fingerprints and the lookup result as of submission.
// Concurrent requests cannot claim their own future cache writes as hits.
type Attempt struct {
	traceAttempt
	observedMatch
	billingMatch                                                observedMatch
	engine                                                      *Engine
	points                                                      []point
	accountNamespace, sharedNamespace, warmNamespace            [32]byte
	billingNamespace                                            [32]byte
	EstimatedInputTokens                                        int
	CacheableInputTokens                                        int
	MatchedPrefixTokens                                         int
	SharedPrefixTokens                                          int
	MatchedInputTokens                                          int
	billingMatchedPrefixTokens, billingMatchedInputTokens       int
	OpaqueBlocks                                                int
	OutputIndexed                                               bool
	recordHash, outputHash                                      [32]byte
	CacheAge                                                    time.Duration
	Decision, SkipReason, Protocol, Layout                      string
	PrefixFingerprint                                           string
	RoutingFingerprint                                          string
	AccountEvictions, SharedEvictions, WarmStateEvictions       uint64
	Expired                                                     bool
	AccountLiveEvictions, AccountExpiredReclaims                uint64
	AnchorStatus                                                string
	AnchorEvictions, AnchorLiveEvictions, AnchorExpiredReclaims uint64
	OpaqueHistoryEvictions                                      uint64
	MeasuredAnchorAge                                           time.Duration
	OpaqueKnownBlocks, OpaqueOutputKnownBlocks                  int
	opaqueKeys, outputOpaqueKeys                                [][32]byte
	ComputedIn                                                  time.Duration
	once                                                        sync.Once
	releaseOnce                                                 sync.Once
	reserved                                                    int
}

// reservePointsLocked charges both the attempt and its engine, or returns the skip reason.
func (a *Attempt) reservePointsLocked(n int) string {
	if n > maxAttemptPoints-a.reserved {
		return "fingerprint_limit"
	}
	e := a.engine
	if n > e.options.MaxRetainedPoints-e.retainedPoints {
		return "observer_budget"
	}
	a.reserved += n
	e.retainedPoints += n
	return ""
}

// Begin runs before submission and includes writes completed during encoding.
func (e *Engine) Begin(scope Scope, body []byte, encode Encode, now time.Time) *Attempt {
	return e.begin(scope, body, encode, now, false)
}

// BeginAtSubmission uses sent as the lookup cutoff when observing a request
// after it was sent. A later refresh or eviction may hide an older entry.
func (e *Engine) BeginAtSubmission(scope Scope, body []byte, encode Encode, sent time.Time) *Attempt {
	return e.begin(scope, body, encode, sent, true)
}

func (e *Engine) begin(scope Scope, body []byte, encode Encode, now time.Time, alreadySent bool) *Attempt {
	start := time.Now()
	a := &Attempt{engine: e, Decision: "skipped"}
	defer func() { a.ComputedIn = time.Since(start) }()
	if len(body) > e.options.MaxBodyBytes {
		a.SkipReason = "body_limit"
		return a
	}
	shape := a.beginTrace()
	defer func() {
		if a.SkipReason != "" {
			a.points, a.opaqueKeys = nil, nil
			a.releaseTraceSlot()
		}
	}()
	parts, opaqueThrough, protocol, layout, identity, opaque, opaqueHashes, reason := e.promptPartsWithOpaqueCounts(body, scope.Protocol, shape)
	a.Protocol, a.Layout = protocol, layout
	a.OpaqueBlocks = opaque
	if reason != "" {
		a.SkipReason = reason
		return a
	}
	// Account-local routing identities are intentionally absent from the shared
	// candidate: it answers whether upstream account switching explains a miss.
	base, _ := json.Marshal([]any{scope.Tenant, scope.Platform, scope.Model, protocol, layout})
	a.sharedNamespace = e.digest(base)
	for _, hash := range opaqueHashes {
		a.opaqueKeys = append(a.opaqueKeys, e.opaqueKey(a.sharedNamespace, hash))
	}
	account, _ := json.Marshal([]any{hex.EncodeToString(a.sharedNamespace[:]), scope.AccountID, identity, scope.RoutingFingerprint})
	a.accountNamespace = e.digest(account)
	// Max billing deliberately uses a smaller identity than diagnostics. The
	// domain tag also keeps these content anchors invisible to older diagnostic
	// lookups while letting them remain in the existing V4 snapshot cache.
	if scope.UserID > 0 {
		billing, _ := json.Marshal([]any{billingContentNamespaceVersion, scope.UserID, scope.Platform, identity, scope.RoutingFingerprint})
		a.billingNamespace = e.digest(billing)
	}
	a.RoutingFingerprint = scope.RoutingFingerprint
	warm, _ := json.Marshal([]any{scope.Tenant, scope.Platform, scope.Model})
	a.warmNamespace = e.digest(warm)
	h := hmac.New(sha256.New, e.secret[:])
	var token [8]byte
	for index, part := range parts {
		// Inside a record, only the preceding *completed* records can prove
		// all opaque blocks are behind a token checkpoint.
		plainStep := opaque == 0 || index > 0 && int(opaqueThrough[index-1]) == opaque
		plainEnd := opaque == 0 || int(opaqueThrough[index]) == opaque
		ids, err := encode(part)
		if err != nil {
			a.SkipReason = "tokenizer_error"
			return a
		}
		for _, id := range ids {
			binary.LittleEndian.PutUint64(token[:], uint64(id))
			_, _ = h.Write(token[:])
			a.EstimatedInputTokens++
			n := a.EstimatedInputTokens
			if n >= e.options.MinPrefixTokens && (n-e.options.MinPrefixTokens)%e.options.PrefixTokensStep == 0 {
				if len(a.points) >= maxAttemptPoints {
					a.SkipReason = "fingerprint_limit"
					return a
				}
				var hash [32]byte
				copy(hash[:], h.Sum(nil))
				a.points = append(a.points, point{hash: hash, tokens: n, record: uint16(index + 1), tailPlain: plainStep})
			}
		}
		a.recordHash = e.recordDigest(a.recordHash, []byte(part))
		if a.EstimatedInputTokens > 0 {
			if len(a.points) >= maxAttemptPoints {
				a.SkipReason = "fingerprint_limit"
				return a
			}
			a.points = append(a.points, point{hash: a.recordHash, tokens: a.EstimatedInputTokens, anchor: true, record: uint16(index + 1), tailPlain: plainEnd})
		}
	}
	a.CacheableInputTokens = a.EstimatedInputTokens
	if a.EstimatedInputTokens == 0 {
		a.SkipReason = "empty_input"
		return a
	}
	var full [32]byte
	copy(full[:], h.Sum(nil))
	a.PrefixFingerprint = hex.EncodeToString(full[:8])
	e.mu.Lock()
	defer e.mu.Unlock()
	if reason := a.reservePointsLocked(len(a.points) + len(a.opaqueKeys)); reason != "" {
		a.SkipReason = reason
		return a
	}
	if !alreadySent {
		now = now.Add(time.Since(start))
	}
	if a.traceID != 0 {
		a.traceLookupAt = now
	}
	_, seen := e.warm.lookup(a.warmNamespace, now)
	a.AccountEvictions, a.SharedEvictions, a.WarmStateEvictions = e.evictions, e.shared.evictions, e.warm.evictions
	a.AccountLiveEvictions, a.AccountExpiredReclaims = e.liveEvictions, e.expiredReclaims
	a.AnchorEvictions, a.AnchorLiveEvictions, a.AnchorExpiredReclaims = e.anchors.evictions, e.anchors.liveEvictions, e.anchors.expiredReclaims
	a.OpaqueHistoryEvictions = e.opaqueSeen.evictions
	a.AnchorStatus = "not_found"
	for _, key := range a.opaqueKeys {
		if item, ok := e.opaqueSeen.lookup(key, now); ok {
			a.OpaqueKnownBlocks++
			if item.inputTokens == 2 {
				a.OpaqueOutputKnownBlocks++
			}
		}
	}
	a.Decision = "cold"
	if seen {
		a.Decision = "miss"
	}
	for i := len(a.points) - 1; i >= 0; i-- {
		key := e.key(a.accountNamespace, a.points[i].hash)
		if item, ok := e.lookup(key, now); ok {
			if a.points[i].anchor && a.points[i].tokens < e.options.MinPrefixTokens && item.inputTokens < e.options.MinPrefixTokens {
				continue
			}
			a.MatchedPrefixTokens = a.points[i].tokens
			a.rememberObservedRaw(a.points[i])
			a.rememberLocalMatch(a.points[i], item, "account")
			if freshBillingEvidence(item.written, now) {
				a.billingMatch.rememberObservedRaw(a.points[i])
				a.billingMatchedPrefixTokens = a.points[i].tokens
			}
			a.CacheAge = now.Sub(item.written)
			a.Decision = "hit"
			break
		}
		if elem := e.entries[key]; elem != nil {
			item, ok := elem.Value.(entry)
			if ok && !now.Before(item.expires) {
				a.Expired = true
			}
		}
	}
	for i := len(a.points) - 1; i >= 0; i-- {
		if item, ok := e.shared.lookup(e.key(a.sharedNamespace, a.points[i].hash), now); ok {
			if a.points[i].anchor && a.points[i].tokens < e.options.MinPrefixTokens && item.inputTokens < e.options.MinPrefixTokens {
				continue
			}
			a.SharedPrefixTokens = a.points[i].tokens
			a.rememberObservedRaw(a.points[i])
			if a.SharedPrefixTokens > a.MatchedPrefixTokens {
				a.rememberLocalMatch(a.points[i], item, "shared")
			}
			break
		}
	}
	// Record boundaries carry historical measured input totals. These anchors
	// remain useful when opaque blocks have no locally countable plaintext.
	for _, p := range a.points {
		if !p.anchor {
			continue
		}
		key := e.key(a.sharedNamespace, p.hash)
		var boundary boundarySources
		item, protected := e.anchors.lookup(key, now)
		if protected {
			boundary.add(item.latest, sourceProtected, e.options.MinPrefixTokens)
			a.rememberObservedRaw(p)
			if p.hash == a.recordHash {
				a.fullRecord = true
			}
		}
		if protected && item.inputTokens >= e.options.MinPrefixTokens {
			if item.inputTokens > a.MatchedInputTokens {
				a.MatchedInputTokens, a.MeasuredAnchorAge = item.inputTokens, now.Sub(item.written)
				a.rememberMeasuredMatch(p, item, "protected")
			}
		} else if elem := e.anchors.entries[key]; elem != nil {
			item, _ := elem.Value.(entry)
			if !now.Before(item.expires) {
				a.AnchorStatus = "expired"
			}
		}
		for _, candidate := range []struct {
			cache *prefixCache
			ns    [32]byte
			name  string
		}{{&e.prefixCache, a.accountNamespace, "account"}, {&e.shared, a.sharedNamespace, "shared"}} {
			if item, ok := candidate.cache.lookup(e.key(candidate.ns, p.hash), now); ok {
				// Presence of the complete record chain is independent of its
				// historical peak or whether any measurement has been restored.
				if p.hash == a.recordHash {
					a.fullRecord = true
				}
				source := sourceShared
				if candidate.cache == &e.prefixCache {
					source = sourceAccount
				}
				boundary.add(item.latest, source, e.options.MinPrefixTokens)
				if candidate.cache == &e.prefixCache && freshBillingEvidence(item.written, now) {
					if p.hash == a.recordHash {
						a.billingMatch.fullRecord = true
					}
					if item.latest != nil && item.latest.value > 0 && freshBillingEvidence(item.latest.at, now) {
						var billingBoundary boundarySources
						billingBoundary.add(item.latest, sourceAccount, e.options.MinPrefixTokens)
						a.billingMatch.addObservedBoundary(p, billingBoundary)
						a.billingMatchedInputTokens = max(a.billingMatchedInputTokens, int(item.latest.value))
					}
				}
				if item.inputTokens < e.options.MinPrefixTokens {
					continue
				}
				if item.inputTokens > a.MatchedInputTokens {
					a.MatchedInputTokens, a.MeasuredAnchorAge = item.inputTokens, now.Sub(item.written)
					a.rememberMeasuredMatch(p, item, candidate.name)
				}
			}
		}
		if alreadySent {
			// Out-of-order commits can leave an eligible entry carrying a
			// measurement from a completion after submission.
			for source, m := range boundary {
				if m != nil && m.at.After(now) {
					boundary[source] = nil
				}
			}
		}
		a.addObservedBoundary(p, boundary)
	}
	// The compatibility index above reads old token-ID fingerprints only under
	// their original account/model/protocol/layout scope. This new index is
	// content-derived and intentionally has no such isolation fields. Its
	// boundary token count always comes from this request's encoder, never from
	// the writer's tokenizer.
	if scope.BillingLookupEnabled && a.billingNamespace != ([32]byte{}) {
		for _, p := range a.points {
			if !p.anchor || p.tokens < e.options.MinPrefixTokens {
				continue
			}
			key := e.key(a.billingNamespace, p.hash)
			item, ok := e.shared.lookup(key, now)
			if !ok || !freshBillingEvidence(item.written, now) {
				continue
			}
			a.billingMatch.rememberObservedRaw(p)
			a.billingMatchedPrefixTokens = max(a.billingMatchedPrefixTokens, p.tokens)
			if p.hash == a.recordHash {
				a.billingMatch.fullRecord = true
				continue
			}
			var contentBoundary boundarySources
			contentBoundary.add(&datedMeasurement{value: anchorMeasurement(p.tokens), at: item.written}, sourceShared, e.options.MinPrefixTokens)
			a.billingMatch.addObservedBoundary(p, contentBoundary)
			a.billingMatchedInputTokens = max(a.billingMatchedInputTokens, p.tokens)
		}
	}
	if a.MatchedInputTokens > 0 {
		a.AnchorStatus = "hit"
		a.Decision = "hit"
	}
	if a.SharedPrefixTokens > 0 {
		a.Decision = "hit"
	}
	if a.OpaqueBlocks > 0 && max(a.MatchedPrefixTokens, a.SharedPrefixTokens) < a.EstimatedInputTokens && a.MatchedInputTokens == 0 {
		// A matching plaintext fragment cannot quantify an opaque continuation.
		a.Decision = "cold"
		if seen {
			a.Decision = "miss"
		}
	}
	return a
}

func freshBillingEvidence(at, now time.Time) bool {
	if at.IsZero() || at.After(now) {
		return false
	}
	return now.Sub(at) <= billingEvidenceMaxAge
}

// Commit only follows a successful, metered completion. The observer never
// writes user balances, billing tokens, responses, or upstream cache counters.
func (a *Attempt) Commit(now time.Time) (committed bool) {
	return a.CommitUsage(0, 0, now)
}

// CommitUsage uses historical total input/output usage only; the upstream
// cached-token counter is deliberately not accepted by this API.
func (a *Attempt) CommitUsage(inputTokens, outputTokens int, now time.Time) (committed bool) {
	if a == nil || a.SkipReason != "" {
		return false
	}
	defer a.Release()
	a.once.Do(func() {
		e := a.engine
		e.mu.Lock()
		defer e.mu.Unlock()
		e.stateRevision++
		a.saveTraceSource(inputTokens, outputTokens, now)
		inputOrigin := a.inputOrigin()
		var direct *datedMeasurement
		if inputTokens > 0 {
			direct = &datedMeasurement{value: anchorMeasurement(inputTokens), at: now}
		}
		// Warmth describes the user's logical model cache, independent of an
		// upstream account, routing key or evictable prefix.
		e.warm.put(a.warmNamespace, now, 0)
		for _, p := range a.points {
			measured := 0
			var observation *datedMeasurement
			if p.anchor && p.hash == a.recordHash {
				measured = max(0, inputTokens)
				observation = direct
			}
			if p.anchor {
				key := e.key(a.sharedNamespace, p.hash)
				anchorMeasured, origin := measured, inputOrigin
				if item, ok := e.anchors.lookup(key, now); ok {
					if item.inputTokens >= anchorMeasured {
						anchorMeasured, origin = item.inputTokens, item.origin
					}
				}
				// Successful continued use renews the measured prefix, matching
				// the ordinary index TTL. Failed requests cannot renew it.
				if anchorMeasured >= e.options.MinPrefixTokens {
					e.anchors.putObservation(key, now, e.options.TTL, anchorMeasured, origin, observation)
				}
			}
			e.putObservation(e.key(a.accountNamespace, p.hash), now, e.options.TTL, measured, inputOrigin, observation)
			e.shared.putObservation(e.key(a.sharedNamespace, p.hash), now, e.options.TTL, measured, inputOrigin, observation)
		}
		if a.billingNamespace != ([32]byte{}) && inputTokens > 0 {
			// Persist presence and completion time only. A later request must
			// re-tokenize the matched canonical content with its own model's
			// encoder; this counter is intentionally zero and never a billing
			// measurement.
			for _, p := range a.points {
				if p.anchor {
					e.shared.putObservation(e.key(a.billingNamespace, p.hash), now, e.options.TTL, 0, 0, nil)
				}
			}
			if a.OutputIndexed {
				e.shared.putObservation(e.key(a.billingNamespace, a.outputHash), now, e.options.TTL, 0, 0, nil)
			}
		}
		if a.OutputIndexed && inputTokens > 0 && outputTokens >= 0 && outputTokens <= int(^uint(0)>>1)-inputTokens {
			output := &datedMeasurement{value: -anchorMeasurement(inputTokens + outputTokens), at: now}
			for _, candidate := range []struct {
				cache *prefixCache
				ns    [32]byte
			}{{&e.prefixCache, a.accountNamespace}, {&e.shared, a.sharedNamespace}} {
				candidate.cache.putObservation(e.key(candidate.ns, a.outputHash), now, e.options.TTL, inputTokens+outputTokens, inputOrigin.output(), output)
			}
			if inputTokens+outputTokens >= e.options.MinPrefixTokens {
				e.anchors.putObservation(e.key(a.sharedNamespace, a.outputHash), now, e.options.TTL, inputTokens+outputTokens, inputOrigin.output(), output)
			}
		}
		for _, key := range a.opaqueKeys {
			e.opaqueSeen.putMeasured(key, now, e.options.TTL, 1)
		}
		for _, key := range a.outputOpaqueKeys {
			e.opaqueSeen.putMeasured(key, now, e.options.TTL, 2)
		}
		committed = true
	})
	return committed
}

// Release frees the bounded in-flight fingerprint reservation on every terminal
// path, including failures/retries; immutable diagnostic counters stay readable.
func (a *Attempt) Release() {
	if a == nil || a.engine == nil {
		return
	}
	a.releaseOnce.Do(func() {
		e := a.engine
		e.mu.Lock()
		defer e.mu.Unlock()
		a.releaseTraceLocked()
		e.retainedPoints -= a.reserved
		a.reserved = 0
		a.points = nil
		a.opaqueKeys, a.outputOpaqueKeys = nil, nil
	})
}

// Opaque identities are diagnostic only, scoped to the same logical user and
// model as the measured anchors. They never infer the length of ciphertext.
func (e *Engine) opaqueKey(namespace, hash [32]byte) [32]byte {
	var raw [65]byte
	raw[0] = 4
	copy(raw[1:33], namespace[:])
	copy(raw[33:], hash[:])
	return e.digest(raw[:])
}

func (e *Engine) AnchorCapacities() (anchors, opaque int) { return e.anchors.limit, e.opaqueSeen.limit }

func (e *Engine) digest(data []byte) (out [32]byte) {
	h := hmac.New(sha256.New, e.secret[:])
	_, _ = h.Write(data)
	copy(out[:], h.Sum(nil))
	return
}
func (e *Engine) key(namespace, hash [32]byte) [32]byte {
	var raw [64]byte
	copy(raw[:32], namespace[:])
	copy(raw[32:], hash[:])
	return e.digest(raw[:])
}
func (e *prefixCache) lookup(key [32]byte, now time.Time) (entry, bool) {
	if elem := e.entries[key]; elem != nil {
		item, ok := elem.Value.(entry)
		if ok && !item.written.After(now) && (item.expires.IsZero() || now.Before(item.expires)) {
			e.lru.MoveToFront(elem)
			return item, true
		}
	}
	return entry{}, false
}
func (e *Engine) put(key [32]byte, now time.Time) {
	e.prefixCache.put(key, now, e.options.TTL)
}
func (e *prefixCache) put(key [32]byte, now time.Time, ttl time.Duration) {
	e.putMeasured(key, now, ttl, 0)
}
func (e *prefixCache) putMeasured(key [32]byte, now time.Time, ttl time.Duration, measured int) {
	e.putOrigin(key, now, ttl, measured, 0)
}

func (e *prefixCache) putOrigin(key [32]byte, now time.Time, ttl time.Duration, measured int, origin traceOrigin) {
	e.putObservation(key, now, ttl, measured, origin, nil)
}

func (e *prefixCache) putObservation(key [32]byte, now time.Time, ttl time.Duration, measured int, origin traceOrigin, current *datedMeasurement) {
	if e.limit <= 0 {
		return
	}
	item := entry{key: key, written: now, inputTokens: measured, origin: origin, latest: current}
	if ttl > 0 {
		item.expires = now.Add(ttl)
	}
	if elem := e.entries[key]; elem != nil {
		if prior, ok := elem.Value.(entry); ok {
			// A refresh must preserve the writer of the retained positive maximum,
			// including an unknown origin restored from an older snapshot.
			if prior.inputTokens > 0 && prior.inputTokens >= item.inputTokens {
				item.inputTokens, item.origin = prior.inputTokens, prior.origin
			}
		}
		if prior, ok := elem.Value.(entry); ok && (prior.expires.IsZero() || now.Before(prior.expires)) {
			item.latest = prior.latest.updated(current)
		}
		elem.Value = item
		e.lru.MoveToFront(elem)
		return
	}
	for len(e.entries) >= e.limit {
		last := e.lru.Back()
		// This private list only contains entry values inserted below.
		evicted, _ := last.Value.(entry)
		delete(e.entries, evicted.key)
		e.lru.Remove(last)
		e.evictions++
		if !evicted.expires.IsZero() && !now.Before(evicted.expires) {
			e.expiredReclaims++
		} else {
			e.liveEvictions++
		}
	}
	e.entries[key] = e.lru.PushFront(item)
}

func canonicalJSON(value any) ([]byte, error) { return json.Marshal(value) }
func decodeExactJSON(raw []byte, value any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	return d.Decode(value)
}
func nonempty(raw json.RawMessage) bool {
	v := strings.TrimSpace(string(raw))
	return v != "" && v != "null" && v != "\"\"" && v != "[]" && v != "{}"
}

// Compare expresses the frozen prefix match in upstream input-token units.
// The prefix fraction is independent of upstream cached-token counts. Keep the
// unscaled tokenizer count separately so serialization/tokenizer drift remains
// visible instead of confusing estimated tokens with upstream billing tokens.
func (a *Attempt) Compare(inputTokens int) (predicted, raw int) {
	if a == nil || a.SkipReason != "" || inputTokens <= 0 || a.EstimatedInputTokens <= 0 || a.MatchedPrefixTokens < 0 {
		return 0, 0
	}
	raw = max(a.MatchedPrefixTokens, a.SharedPrefixTokens)
	if a.engine != nil && inputTokens < a.engine.options.MinPrefixTokens {
		return 0, raw
	}
	if raw >= a.EstimatedInputTokens {
		return inputTokens, raw
	}
	// An opaque HMAC is an identity marker, not a token-length estimate. Scaling
	// a short matched plaintext prefix by a total that includes unseen encrypted
	// context would silently count that context as cached. Only measured record
	// anchors can quantify a partial opaque prompt; an exact full-input match
	// above still represents complete local reuse.
	if a.OpaqueBlocks > 0 {
		return min(inputTokens, max(0, a.MatchedInputTokens)), raw
	}
	// Exact floor(input * matched / estimated), without float rounding or int
	// overflow. Since matched < estimated, the quotient is bounded by input and
	// Div64's high-word precondition is satisfied for every positive int input.
	predicted = min(inputTokens, max(prefixRatio(inputTokens, raw, a.EstimatedInputTokens), a.MatchedInputTokens))
	return
}
