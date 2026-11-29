package service

import (
	"errors"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/promptcache"
	"github.com/tidwall/gjson"
)

// A worker owns all expensive operations and its engine reservation. The request
// hands it immutable wire data and one buffered terminal notice; it never joins
// it, including on failover, supersession, early completion or disconnect.
type shadowWireScope struct{ protocol, session, conversation string }

var (
	errShadowWireTooLarge = errors.New("shadow wire too large")
	errShadowEncoderPanic = errors.New("shadow encoder panicked")
)

func shadowOversizeWire() ([]byte, error) { return nil, errShadowWireTooLarge }

type shadowReceipt struct {
	usage               OpenAIUsage
	id, model           string
	available, complete bool
	excludeHistory      bool
}

func shadowReceiptFor(r *OpenAIForwardResult, err error) shadowReceipt {
	if r == nil {
		return shadowReceipt{}
	}
	receipt := shadowReceipt{}
	switch r.UpstreamTerminalEvent {
	case "", "response.completed", "response.done", "json", "[DONE]", "message_stop", "chat.completion":
		receipt.complete = err == nil && !r.ClientDisconnect && !r.ObservedUsageOnError && r.SucceededForScheduling()
	}
	if !r.UsageUnavailable {
		receipt.available, receipt.usage, receipt.id, receipt.model = true, r.Usage, r.RequestID, r.UpstreamResponseModel
		receipt.excludeHistory = !cacheBillingTextResult(r, r.Usage)
		// A missing cache-read count alone leaves the total input usable
		// as a prefix anchor. Conflicting terminal receipts do not.
		if d := r.CacheBilling; d != nil && d.FallbackReason != "upstream_cache_unknown" && !cacheBillingReceiptUnambiguous(d.FallbackReason) {
			receipt.excludeHistory = true
		}
	}
	return receipt
}

type shadowEnd struct {
	sample  *promptCacheShadowSample // nil discards a superseded generation
	receipt shadowReceipt
}

type shadowLookupJob struct {
	state        *promptCacheShadowState
	end          chan shadowEnd
	ready, done  chan struct{}
	result       *promptcache.Attempt // published by closing ready
	forBilling   bool
	billingSkip  string
	predict      func(int) promptcache.ObservedEstimate // immutable once ready is closed
	outputMu     sync.Mutex                             // never held for parsing, hashing, engine access or I/O
	output       shadowOutput
	closedOutput bool
}

type shadowOutput struct {
	text string
	raw  []byte
}

func (o shadowOutput) size() int { return len(o.text) + len(o.raw) }
func (o shadowOutput) observe(p *promptcache.Attempt) {
	var root gjson.Result
	if o.raw != nil {
		root = gjson.ParseBytes(o.raw)
	} else {
		root = gjson.Parse(o.text)
	}
	output := root.Get("output")
	switch root.Get("type").String() {
	case "response.completed", "response.done":
		output = root.Get("response.output")
	default:
		if root.Get("response.status").String() == "completed" {
			output = root.Get("response.output")
		}
	}
	if output.IsArray() {
		p.ObserveOutput([]byte(output.Raw))
	}
}

// All byte-form call sites pass owned, immutable HTTP bodies/SSE data or WS
// frames. The string form can retain a terminal SSE line without re-encoding it.
// At most one terminal payload per admitted CPU slot can be retained globally.
func (a *promptCacheShadowAttempt) offerShadowOutput(o shadowOutput) {
	if o.size() == 0 || o.size() > a.engine.MaxBodyBytes() {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	j := a.job
	if a.finished || j == nil {
		return
	}
	j.outputMu.Lock()
	defer j.outputMu.Unlock()
	if j.closedOutput {
		return
	}
	if j.output.size() == 0 {
		select {
		case j.state.outputSlots <- struct{}{}:
		default:
			return
		}
	}
	j.output = o
}

func (j *shadowLookupJob) takeOutput() shadowOutput {
	j.outputMu.Lock()
	defer j.outputMu.Unlock()
	j.closedOutput = true
	o := j.output
	j.output = shadowOutput{}
	return o
}

// Never let CPU-bound diagnostics occupy every Go execution slot. On a
// single-P process only the upstream counters are recorded.
func shadowComputeSlots(configured, procs int) int {
	if configured <= 0 {
		configured = 8
	}
	return min(configured, max(0, procs-1))
}

func (s *promptCacheShadowState) admitJob() (*shadowLookupJob, string) {
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	if s.closed.Load() {
		return nil, "observer_closed"
	}
	if cap(s.workers) == 0 {
		return nil, "observer_no_cpu_headroom"
	}
	select {
	case s.workers <- struct{}{}:
	default:
		return nil, "observer_busy"
	}
	select {
	case s.liveJobs <- struct{}{}:
	default:
		<-s.workers
		return nil, "observer_inflight_limit"
	}
	s.jobs.Add(1)
	return &shadowLookupJob{state: s, end: make(chan shadowEnd, 1), ready: make(chan struct{}), done: make(chan struct{})}, ""
}

func (a *promptCacheShadowAttempt) capturePrepared(transport, view string, wire shadowWireScope, load func() ([]byte, error)) {
	a.capturePreparedAt(transport, view, wire, load, time.Now())
}

func (a *promptCacheShadowAttempt) capturePreparedAt(transport, view string, wire shadowWireScope, load func() ([]byte, error), sent time.Time) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.finished {
		return
	}
	if a.job != nil {
		a.job.end <- shadowEnd{}
	}
	a.transport, a.bodyView = transport, view
	a.captures++
	a.nativeCacheKnown, a.nativeCacheTokens = false, 0
	j, reason := a.state.admitJob()
	a.job, a.attempt = j, nil
	if j == nil {
		a.attempt = &promptcache.Attempt{Decision: "skipped", SkipReason: reason}
		return
	}
	j.forBilling = a.billing != nil
	go j.run(a.engine, a.scope, wire, load, sent)
}

func (a *promptCacheShadowAttempt) predictBilling(input int) (*int, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	j := a.job
	if j == nil {
		if a.attempt != nil && a.attempt.SkipReason != "" {
			return nil, a.attempt.SkipReason
		}
		return nil, "wire_body_unavailable"
	}
	select {
	case <-j.ready:
		if j.billingSkip != "" {
			return nil, j.billingSkip
		}
		if j.predict == nil {
			return nil, "simulation_unavailable"
		}
		p := j.predict(input)
		if !p.Known || p.Tokens < 0 || p.Tokens > input {
			return nil, "simulation_unknown"
		}
		return &p.Tokens, ""
	default:
		return nil, "prediction_pending"
	}
}

func shadowEncode(model, text string) ([]uint, error) {
	codec, err := openAIInputTokensCodecForModel(model)
	if err != nil {
		return nil, err
	}
	var ids []uint
	// Fixed UTF-8-safe chunks bound single-token BPE work and temporary allocations.
	for len(text) > 0 {
		end := min(len(text), 8192)
		for end < len(text) && !utf8.RuneStart(text[end]) {
			end--
		}
		part, _, err := codec.Encode(text[:end])
		if err != nil {
			return nil, err
		}
		ids = append(ids, part...)
		text = text[end:]
	}
	return ids, nil
}

func (s *promptCacheShadowState) encodeRecord(model, text string) (ids []uint, err error) {
	// An encoder panic must take the normal error path inside the engine to
	// release the primary's trace reservation as well as our compute slot.
	defer func() {
		if recover() != nil {
			ids, err = nil, errShadowEncoderPanic
		}
	}()
	return s.encode(model, text)
}

func (j *shadowLookupJob) calculate(engine *promptcache.Engine, scope promptcache.Scope, wire shadowWireScope, load func() ([]byte, error), sent time.Time) (p *promptcache.Attempt, model string) {
	// The request goroutine's recovery middleware cannot catch a broken replay
	// reader or encoder on this goroutine. Diagnostics must fail independently.
	defer func() {
		if recover() != nil {
			p = &promptcache.Attempt{Decision: "skipped", SkipReason: "observer_compute_error"}
			model = "unknown"
		}
	}()
	body, err := load()
	if errors.Is(err, errShadowWireTooLarge) {
		return &promptcache.Attempt{Decision: "skipped", SkipReason: "body_limit"}, "unknown"
	}
	if err != nil {
		return &promptcache.Attempt{Decision: "skipped", SkipReason: "wire_body_read_error"}, "unknown"
	}
	if len(body) > engine.MaxBodyBytes() {
		return &promptcache.Attempt{Decision: "skipped", SkipReason: "body_limit"}, "unknown"
	}
	scope.Model = gjson.GetBytes(body, "model").String()
	model = scope.Model
	if model == "" {
		model = "unknown"
	}
	scope.Protocol = wire.protocol
	scope.RoutingFingerprint = engine.RoutingFingerprint(wire.session, wire.conversation)
	if j.forBilling && (openAIGroupAntiDistillationRequestHasMedia(body) || openAIGroupAntiDistillationRequestHasOpaqueHistory(body)) {
		return &promptcache.Attempt{Decision: "skipped", SkipReason: "ineligible_request"}, model
	}
	return engine.BeginAtSubmission(scope, body, func(text string) ([]uint, error) { return j.state.encodeRecord(scope.Model, text) }, sent), model
}

func (j *shadowLookupJob) run(engine *promptcache.Engine, scope promptcache.Scope, wire shadowWireScope, load func() ([]byte, error), sent time.Time) {
	s := j.state
	defer s.jobs.Done()
	defer func() { <-s.liveJobs; close(j.done) }()
	p, model := j.calculate(engine, scope, wire, load, sent)
	load = nil // the independent replay/owned wire must not survive a long generation
	j.result = p
	if j.forBilling && j.billingSkip == "" {
		j.billingSkip = p.SkipReason
		j.predict = p.FrozenBillingPrediction()
	}
	close(j.ready)
	<-s.workers // do not occupy a compute slot while the upstream is generating
	defer p.Release()
	var end shadowEnd
	select {
	case end = <-j.end:
	case <-s.stopJobs:
		// Drain receipts already handed off before the final persistent snapshot.
		select {
		case end = <-j.end:
		default:
		}
	}
	o := j.takeOutput()
	if o.size() > 0 {
		defer func() { <-s.outputSlots }()
	}
	if end.sample == nil {
		return
	}
	s.workers <- struct{}{} // only the bounded background job may wait
	defer func() { <-s.workers }()
	defer func() {
		if recover() != nil {
			logger.L().Warn("prompt_cache.shadow_finalize_error")
		}
	}()
	if p.SkipReason == "" && o.size() > 0 {
		o.observe(p)
	}
	end.sample.attempt, end.sample.model = p, model
	end.sample.record(end.receipt)
}

func (a *promptCacheShadowAttempt) finish(result *OpenAIForwardResult, err error) {
	if a == nil {
		return
	}
	a.attachBilling(result)
	a.mu.Lock()
	if a.finished {
		a.mu.Unlock()
		return
	}
	a.finished = true
	sample := a.promptCacheShadowSample
	j := a.job
	receipt := shadowReceiptFor(result, err)
	if j != nil {
		j.end <- shadowEnd{sample: &sample, receipt: receipt}
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()
	// A rejected/non-captured request has no engine reservation or prompt to
	// process. Preserve its real-usage diagnostic via the nonblocking log sink.
	sample.record(receipt)
}
