package service

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/promptcache"
	"github.com/Wei-Shaw/sub2api/internal/site"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

const promptCacheShadowSimulationAlgorithm = "anchor_latest_v1"

type promptCacheShadowState struct {
	once   sync.Once
	engine *promptcache.Engine
	// Diagnostic work must not accumulate behind concurrent model requests.
	workers               chan struct{}
	encode                func(string, string) ([]uint, error)
	liveJobs, outputSlots chan struct{}
	stopJobs              chan struct{}
	jobsMu                sync.Mutex // fences Add against shutdown; never held during computation
	jobs                  sync.WaitGroup
	log                   *promptcache.ObserverLog
	closed                atomic.Bool
	stopState, stateDone  chan struct{}
	stateRestored         bool
	closeOnce             sync.Once
	savedStateRevision    uint64
	stateSaved            bool
	// Emit is replaceable by tests; production uses the independent file worker.
	emit func([]zap.Field)
}

func (s *promptCacheShadowState) get(cfg *config.Config, account *Account) *promptcache.Engine {
	return s.getForPolicy(cfg, account, false)
}

func (s *promptCacheShadowState) getForPolicy(cfg *config.Config, account *Account, maxBilling bool) *promptcache.Engine {
	if cfg == nil || account == nil || account.Platform != PlatformOpenAI || cfg.IsSecondary() || (!cfg.Gateway.PromptCacheShadow.Enabled && !maxBilling) || s.closed.Load() {
		return nil
	}
	settings := cfg.Gateway.PromptCacheShadow
	if !maxBilling && len(settings.AccountIDs) > 0 {
		selected := false
		for _, id := range settings.AccountIDs {
			selected = selected || id == account.ID
		}
		if !selected {
			return nil
		}
	}
	s.initForPolicy(cfg, maxBilling)
	return s.engine
}

func (s *promptCacheShadowState) init(cfg *config.Config) {
	s.initForPolicy(cfg, false)
}

func (s *promptCacheShadowState) initForPolicy(cfg *config.Config, maxBilling bool) {
	if cfg == nil || cfg.IsSecondary() || (!cfg.Gateway.PromptCacheShadow.Enabled && !maxBilling) {
		return
	}
	s.once.Do(func() {
		if s.closed.Load() {
			return
		}
		settings := cfg.Gateway.PromptCacheShadow
		concurrency := shadowComputeSlots(settings.ComputeConcurrency, runtime.GOMAXPROCS(0))
		if s.encode == nil {
			s.encode = shadowEncode
		}
		s.workers = make(chan struct{}, concurrency)
		s.liveJobs = make(chan struct{}, settings.EffectiveMaxInflightRequests())
		s.outputSlots = make(chan struct{}, concurrency)
		s.stopJobs = make(chan struct{})
		var err error
		s.engine, err = promptcache.New(promptcache.Options{
			TTL:               time.Duration(settings.TTLSeconds) * time.Second,
			MinPrefixTokens:   settings.MinPrefixTokens,
			PrefixTokensStep:  settings.PrefixTokensStep,
			MaxRetainedPoints: settings.MaxRetainedPoints,
			MaxEntries:        settings.MaxEntries,
			MaxBodyBytes:      settings.MaxBodyBytes,
			TraceFullHits:     cfg.Site.EffectiveMode() == site.Primary,
		})
		if err != nil {
			logger.L().Warn("prompt_cache.shadow_disabled", zap.String("reason", "random_source_unavailable"))
			return
		}
		if s.emit != nil || !settings.Enabled {
			return
		}
		dir := settings.LogDir
		if dir == "" {
			dataDir := os.Getenv("DATA_DIR")
			if dataDir == "" {
				dataDir = "/app/data"
			}
			dir = filepath.Join(dataDir, "logs", "prompt-cache-shadow")
		}
		s.log, err = promptcache.NewObserverLog(promptcache.LogOptions{
			Dir: dir, InstanceID: s.engine.InstanceID(), Retention: time.Duration(settings.LogRetentionDays) * 24 * time.Hour,
			MaxTotalBytes: int64(settings.LogMaxTotalMB) << 20, QueueSize: settings.LogQueueSize,
			Warn: func(err error) {
				logger.L().Warn("prompt_cache.shadow_log_error", zap.Error(err), zap.Bool(logger.OpsSystemLogSkipField, true))
			},
		})
		if err != nil {
			// Never tie an already available billing prediction to the log
			// filesystem. Do not write shared state without the writer lock.
			logger.L().Warn("prompt_cache.shadow_log_unavailable", zap.String("reason", "log_initialization_failed"), zap.Error(err), zap.Bool(logger.OpsSystemLogSkipField, true))
			return
		}
		s.startState(dir)
	})
}

func (s *promptCacheShadowState) close() {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		s.once.Do(func() {})
		s.jobsMu.Lock()
		if s.stopJobs != nil {
			close(s.stopJobs)
		}
		s.jobsMu.Unlock()
		s.jobs.Wait() // drain submitted completions before the final snapshot and log close
		if s.stopState != nil {
			close(s.stopState)
			<-s.stateDone
		}
		if s.log != nil {
			s.log.Close()
		}
	})
}

func (s *promptCacheShadowState) startState(logDir string) {
	dir := filepath.Join(logDir, "state")
	warn := func(err error) {
		logger.L().Warn("prompt_cache.shadow_state_error", zap.Error(err), zap.Bool(logger.OpsSystemLogSkipField, true))
	}
	root, err := os.OpenRoot(logDir)
	if err != nil {
		warn(err)
		return
	}
	defer func() { _ = root.Close() }()
	if err := root.Mkdir("state", 0700); err != nil && !os.IsExist(err) {
		warn(err)
		return
	}
	info, err := root.Lstat("state")
	if err != nil {
		warn(err)
		return
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		warn(fmt.Errorf("cache state directory is not private"))
		return
	}
	path := filepath.Join(dir, "cache.bin")
	err = s.engine.Load(path, time.Now())
	if err == nil {
		s.stateRestored = true
	} else if !os.IsNotExist(err) {
		warn(err)
	}
	s.stopState, s.stateDone = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(s.stateDone)
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-s.stopState:
				if err := s.saveState(path); err != nil {
					warn(err)
				}
				return
			case <-ticker.C:
				if err := s.saveState(path); err != nil {
					warn(err)
				}
			}
		}
	}()
}

// Only the state worker calls this, including its final shutdown save. Reads
// and disabled channels do not force full snapshot copies and fsyncs.
func (s *promptCacheShadowState) saveState(path string) error {
	revision := s.engine.StateRevision()
	if s.stateSaved && revision == s.savedStateRevision {
		return nil
	}
	if err := s.engine.Save(path, time.Now()); err != nil {
		return err
	}
	s.savedStateRevision, s.stateSaved = revision, true
	return nil
}

type promptCacheShadowContextKey struct{}
type promptCacheShadowAttempt struct {
	mu       sync.Mutex // protects only handoffs; the background worker never takes this lock
	job      *shadowLookupJob
	finished bool
	billing  *cacheBillingAttempt
	promptCacheShadowSample
}

type promptCacheShadowSample struct {
	suppressLog         bool
	policy              string
	state               *promptCacheShadowState
	engine              *promptcache.Engine
	scope               promptcache.Scope
	apiKeyID, groupID   int64
	upstreamChannelID   int64
	model, platform     string
	transport, bodyView string
	attempt             *promptcache.Attempt
	captures            int
	nativeCacheKnown    bool
	nativeCacheTokens   int
}

func (s *OpenAIGatewayService) beginPromptCacheShadow(ctx context.Context, c *gin.Context, account *Account) (context.Context, *promptCacheShadowAttempt) {
	if s == nil {
		return ctx, nil
	}
	prior, _ := ctx.Value(promptCacheShadowContextKey{}).(*promptCacheShadowAttempt)
	if prior != nil && account != nil && prior.state == &s.promptCacheShadow && prior.scope.AccountID == account.ID && account.Platform == PlatformOpenAI {
		prior.mu.Lock()
		live := !prior.finished
		prior.mu.Unlock()
		if live {
			return ctx, nil
		} // A nested converter belongs to the already admitted attempt.
	}
	var channelID, revision int64
	var observe bool
	var mode string
	if s.cfg != nil && !s.cfg.IsSecondary() && account != nil && account.Platform == PlatformOpenAI {
		channelID, observe, mode, revision = s.channelService.promptCachePolicyForRequest(ctx, c, account.ID)
	}
	var key *APIKey
	if mode == PromptCacheBillingModeMaxCache && revision > 0 && c != nil {
		key = getAPIKeyFromContext(c)
	}
	eligible := key != nil && key.ID > 0 && key.UserID > 0
	var e *promptcache.Engine
	if channelID > 0 && (observe || eligible) {
		e = s.promptCacheShadow.getForPolicy(s.cfg, account, eligible)
	}
	if e == nil || channelID == 0 || !eligible && s.promptCacheShadow.emit == nil && s.promptCacheShadow.log == nil {
		// A failover to an unobserved account must not capture through an old
		// request context retained by metering or encrypted-history recovery.
		if prior != nil {
			ctx = context.WithValue(ctx, promptCacheShadowContextKey{}, (*promptCacheShadowAttempt)(nil))
		}
		return ctx, nil
	}
	a := newPromptCacheShadowAttempt(&s.promptCacheShadow, e, c, account)
	a.upstreamChannelID = channelID
	a.suppressLog = !observe || !s.cfg.Gateway.PromptCacheShadow.Enabled || (len(s.cfg.Gateway.PromptCacheShadow.AccountIDs) > 0 && !slices.Contains(s.cfg.Gateway.PromptCacheShadow.AccountIDs, account.ID))
	if eligible {
		// The cross-model index may be warmed by successful observations, but it
		// can affect a request only when this exact channel policy is Max.
		a.scope.BillingLookupEnabled = true
		a.policy = mode
		a.billing = &cacheBillingAttempt{service: s, revision: revision, price: func(ctx context.Context, r *OpenAIForwardResult, d *CacheBillingDecision) string {
			if reason := s.freezeCacheBillingQuote(ctx, c, account, r, d); reason != "" {
				return reason
			}
			return s.stageCacheBillingDiscount(ctx, account, r, d)
		}}
	}
	return context.WithValue(ctx, promptCacheShadowContextKey{}, a), a
}

func newPromptCacheShadowAttempt(state *promptCacheShadowState, e *promptcache.Engine, c *gin.Context, account *Account) *promptCacheShadowAttempt {
	a := &promptCacheShadowAttempt{promptCacheShadowSample: promptCacheShadowSample{state: state, engine: e, apiKeyID: getAPIKeyIDFromContext(c), groupID: getOpenAIGroupIDFromContext(c), platform: account.Platform, model: "unknown", transport: "unknown", bodyView: "unavailable"}}
	a.scope = promptcache.Scope{Tenant: fmt.Sprintf("key:%d/group:%d", a.apiKeyID, a.groupID), Platform: account.Platform, AccountID: account.ID}
	if c != nil {
		if key := getAPIKeyFromContext(c); key != nil && key.UserID > 0 {
			a.scope.Tenant = fmt.Sprintf("user:%d", key.UserID)
			a.scope.UserID = key.UserID
		}
	}
	return a
}

// capturePromptCacheShadow runs at the actual send boundary, after protocol,
// tool, model and identity rewrites. The request body and token ids are discarded
// immediately after fingerprinting; none reach logs or the retained cache.
func capturePromptCacheShadow(ctx context.Context, body []byte, transport string) {
	a, _ := ctx.Value(promptCacheShadowContextKey{}).(*promptCacheShadowAttempt)
	if a == nil {
		return
	}
	a.capture(body, transport, "upstream_wire")
}

// Owned bytes may be read after the network writer returns; borrowed frames must never enter here.
func capturePromptCacheShadowOwnedWire(ctx context.Context, raw []byte, headers http.Header) {
	a, _ := ctx.Value(promptCacheShadowContextKey{}).(*promptCacheShadowAttempt)
	if a != nil {
		a.captureWire(raw, "ws", "upstream_wire", promptcache.ProtocolResponses, headers)
	}
}

func promptCacheShadowObserving(ctx context.Context) bool {
	a, _ := ctx.Value(promptCacheShadowContextKey{}).(*promptCacheShadowAttempt)
	return a != nil
}

func (a *promptCacheShadowAttempt) capture(body []byte, transport, view string) {
	a.captureWire(body, transport, view, "", nil)
}

func (a *promptCacheShadowAttempt) captureWire(body []byte, transport, view, protocol string, headers http.Header) {
	wire := shadowWireScope{protocol, headers.Get("session_id"), headers.Get("conversation_id")}
	if len(body) > a.engine.MaxBodyBytes() {
		a.capturePrepared(transport, view, wire, shadowOversizeWire)
		return
	}
	a.capturePrepared(transport, view, wire, func() ([]byte, error) { return body, nil })
}

func promptCacheShadowWireProtocol(path string) string {
	path = strings.TrimRight(path, "/")
	switch {
	case strings.HasSuffix(path, "/chat/completions"):
		return promptcache.ProtocolChatCompletions
	case strings.HasSuffix(path, "/messages"):
		return promptcache.ProtocolMessages
	case strings.HasSuffix(path, "/responses"), strings.HasSuffix(path, "/responses/compact"):
		return promptcache.ProtocolResponses
	default:
		return ""
	}
}

// Hand off only after the upload. This leaves memory bandwidth for the real
// network write and overlaps calculation with the model. Non-net/http transports
// may not invoke WroteRequest; returning from Do is their fallback signal.
func preparePromptCacheShadowHTTP(request *http.Request) (*http.Request, func()) {
	if request == nil || request.Method != http.MethodPost || request.GetBody == nil {
		return request, func() {}
	}
	a, _ := request.Context().Value(promptCacheShadowContextKey{}).(*promptCacheShadowAttempt)
	if a == nil {
		return request, func() {}
	}
	// Snapshot immutable metadata and the replay factory before handing the
	// request to a transport. Never read the network reader or mutable headers.
	protocol := ""
	if request.URL != nil {
		protocol = promptCacheShadowWireProtocol(request.URL.Path)
	}
	wire := shadowWireScope{protocol, request.Header.Get("session_id"), request.Header.Get("conversation_id")}
	replay, size, limit := request.GetBody, request.ContentLength, int64(a.engine.MaxBodyBytes())+1
	load := shadowOversizeWire
	if size < limit {
		load = func() ([]byte, error) {
			reader, err := replay()
			if err != nil {
				return nil, err
			}
			defer func() { _ = reader.Close() }()
			// Keep the hard read limit even if the replay has a different size.
			if size > 0 {
				var buf bytes.Buffer
				buf.Grow(int(size) + bytes.MinRead)
				_, err = buf.ReadFrom(io.LimitReader(reader, limit))
				return buf.Bytes(), err
			}
			return io.ReadAll(io.LimitReader(reader, limit))
		}
	}
	sent := time.Now()
	start := sync.OnceFunc(func() { a.capturePreparedAt("http", "upstream_wire", wire, load, sent) })
	trace := &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
		if info.Err == nil {
			start()
		}
	}}
	return request.WithContext(httptrace.WithClientTrace(request.Context(), trace)), start
}

func (a *promptCacheShadowSample) record(u shadowReceipt) {
	canCommit := u.complete && u.available && !u.excludeHistory && validCacheBillingBuckets(u.usage) && a.attempt != nil && a.attempt.SkipReason == ""
	if a.suppressLog || a.state.emit == nil && a.state.log == nil {
		if canCommit {
			a.attempt.CommitUsage(u.usage.InputTokens, u.usage.OutputTokens, time.Now())
		}
		return
	}
	settings := a.engine.Options()
	accountCapacity, sharedCapacity, warmCapacity := a.engine.CacheCapacities()
	anchorCapacity, opaqueCapacity := a.engine.AnchorCapacities()
	fields := []zap.Field{
		zap.String("component", "service.prompt_cache_shadow"),
		zap.Bool(logger.OpsSystemLogSkipField, true),
		zap.Int("schema_version", 4),
		zap.String("simulation_algorithm", promptCacheShadowSimulationAlgorithm),
		zap.String("prediction_basis", promptCacheShadowSimulationAlgorithm),
		zap.String("legacy_prediction_basis", "local_prefix_anchors_v3"),
		zap.String("mode", cmp.Or(a.policy, "observe_only")),
		zap.String("lookup_timing", "async_at_submission"),
		zap.Int("compute_slots", cap(a.state.workers)),
		zap.String("instance_id", a.engine.InstanceID()),
		zap.String("state_scope", "process"),
		zap.Bool("state_persistent", a.state.stopState != nil),
		zap.Bool("state_restored", a.state.stateRestored),
		zap.Int64("account_id", a.scope.AccountID),
		zap.Int64("upstream_channel_id", a.upstreamChannelID),
		zap.Int64("api_key_id", a.apiKeyID),
		zap.Int64("group_id", a.groupID),
		zap.String("platform", a.platform),
		zap.String("model", a.model),
		zap.String("transport", a.transport),
		zap.String("body_view", a.bodyView),
		zap.Int("captures", a.captures),
		zap.Int("ttl_seconds", int(settings.TTL/time.Second)),
		zap.Int("min_prefix_tokens", settings.MinPrefixTokens),
		zap.Int("prefix_tokens_step", settings.PrefixTokensStep),
		zap.String("tokenization_mode", "chunked_8192_bytes"),
		zap.String("warm_scope", "user_model"),
		zap.Int("account_prefix_capacity", accountCapacity),
		zap.Int("shared_prefix_capacity", sharedCapacity),
		zap.Int("warm_state_capacity", warmCapacity),
		zap.Int("measured_anchor_capacity", anchorCapacity),
		zap.Int("opaque_history_capacity", opaqueCapacity),
	}
	input, cached := u.usage.InputTokens, u.usage.CacheReadInputTokens
	usageAvailable, complete := u.available, u.complete
	known := usageAvailable && (u.usage.CacheReadKnown || (a.nativeCacheKnown && a.nativeCacheTokens == cached))
	if usageAvailable {
		fields = append(fields, zap.String("request_id", u.id), zap.String("response_model", u.model))
	}
	reason := ""
	switch {
	case a.attempt == nil:
		reason = "wire_body_unavailable"
	case a.attempt.SkipReason != "":
		reason = a.attempt.SkipReason
	case !usageAvailable:
		reason = "upstream_usage_unavailable"
	case !validCacheBillingBuckets(u.usage):
		reason = "invalid_upstream_usage"
	case !known:
		reason = "upstream_cache_unknown"
	case !complete:
		reason = "incomplete_request"
	case u.excludeHistory:
		reason = "ineligible_result"
	}
	fields = append(fields,
		zap.Bool("request_complete", complete),
		zap.Bool("upstream_cache_known", known),
		shadowFieldOrNull(zap.Int("input_tokens", input), usageAvailable),
		shadowFieldOrNull(zap.Int("upstream_cache_read_tokens", cached), known),
	)
	fields = appendPromptCacheShadowComparison(fields, a.attempt, input, cached, known, reason)
	committed := false
	decision := "skipped"
	if a.attempt != nil {
		p := a.attempt
		decision = p.Decision
		// A later trace can reference this instance's observation even if its upstream cache count is unknown.
		if id := p.ObservationID(); id > 0 {
			fields = append(fields, zap.Uint64("shadow_observation_id", id))
		}
		fields = append(fields,
			zap.Bool("output_prefix_indexed", p.OutputIndexed),
			zap.Int("opaque_blocks", p.OpaqueBlocks),
			zap.Int("opaque_known_blocks", p.OpaqueKnownBlocks),
			zap.Int("opaque_output_known_blocks", p.OpaqueOutputKnownBlocks),
			zap.Int("opaque_unseen_blocks", p.OpaqueBlocks-p.OpaqueKnownBlocks),
			zap.String("legacy_measured_anchor_status", p.AnchorStatus),
			zap.Int64("legacy_measured_anchor_age_ms", p.MeasuredAnchorAge.Milliseconds()),
			zap.Uint64("opaque_history_evictions", p.OpaqueHistoryEvictions),
			zap.Uint64("measured_anchor_evictions", p.AnchorEvictions),
			zap.Uint64("measured_anchor_live_evictions", p.AnchorLiveEvictions),
			zap.Uint64("measured_anchor_expired_reclaims", p.AnchorExpiredReclaims),
			zap.Int("legacy_measured_prefix_input_tokens", p.MatchedInputTokens),
			zap.String("logical_scope", "user_platform_model_protocol"),
			zap.Uint64("account_live_evictions", p.AccountLiveEvictions),
			zap.Uint64("account_expired_reclaims", p.AccountExpiredReclaims),
			zap.String("prompt_layout", p.Layout),
			zap.String("protocol", p.Protocol),
			zap.Int("estimated_input_tokens", p.EstimatedInputTokens),
			zap.Int("matched_prefix_tokens", p.MatchedPrefixTokens),
			zap.Int("shared_prefix_tokens", p.SharedPrefixTokens),
			zap.String("prefix_fingerprint", p.PrefixFingerprint),
			zap.String("routing_fingerprint", p.RoutingFingerprint),
			zap.Uint64("account_cache_evictions", p.AccountEvictions),
			zap.Uint64("shared_cache_evictions", p.SharedEvictions),
			zap.Uint64("warm_state_evictions", p.WarmStateEvictions),
			zap.String("tokenizer", string(openAIInputTokensEncodingForModel(a.model))),
			zap.Int64("cache_age_ms", p.CacheAge.Milliseconds()),
			zap.Bool("expired", p.Expired),
			zap.Int64("duration_us", p.ComputedIn.Microseconds()),
		)
		if canCommit {
			committed = p.CommitUsage(input, u.usage.OutputTokens, time.Now())
		}
	}
	fields = append(fields, zap.String("decision", decision), zap.String("legacy_decision", decision), zap.Bool("committed", committed))
	if a.state.emit != nil {
		a.state.emit(fields)
	} else if a.state.log != nil {
		a.state.log.Emit(fields)
	}
}

func shadowFieldOrNull(field zap.Field, known bool) zap.Field {
	if !known {
		return zap.Any(field.Key, nil)
	}
	return field
}

func appendPromptCacheShadowComparison(fields []zap.Field, p *promptcache.Attempt, input, cached int, upstreamKnown bool, skipReason string) []zap.Field {
	evaluated := p != nil && p.SkipReason == "" && input > 0
	observed := promptcache.ObservedEstimate{Status: "invalid_input"}
	var legacy, legacyRaw int
	if evaluated {
		observed = p.CompareObserved(input)
		legacy, legacyRaw = p.Compare(input)
	}
	// Keep baseline pairs and their trace even when the primary estimate is unknown.
	legacyComparable := skipReason == ""
	if legacyComparable && !observed.Known {
		skipReason = "simulation_unknown"
	}
	fields = append(fields,
		zap.Bool("comparable", skipReason == ""),
		zap.Bool("legacy_comparable", legacyComparable),
		zap.String("skip_reason", skipReason),
		zap.String("simulation_status", observed.Status),
		zap.Bool("simulation_known", observed.Known),
		shadowFieldOrNull(zap.Int("simulated_cache_read_tokens", observed.Tokens), observed.Known),
		shadowFieldOrNull(zap.Int("legacy_simulated_cache_read_tokens", legacy), evaluated),
		shadowFieldOrNull(zap.Int("ratio_only_simulated_cache_read_tokens", observed.RatioOnlyTokens), evaluated),
		shadowFieldOrNull(zap.Bool("full_record_matched", observed.FullRecordMatched), evaluated),
		shadowFieldOrNull(zap.Int("simulation_candidate_count", observed.CandidateCount), evaluated),
		shadowFieldOrNull(zap.Bool("simulation_candidate_truncated", observed.CandidateTruncated), evaluated),
		shadowFieldOrNull(zap.Bool("simulation_tail_plain", observed.TailPlain), evaluated),
		shadowFieldOrNull(zap.Int("simulation_matched_local_tokens", observed.MatchedLocalTokens), evaluated),
	)
	if !evaluated {
		return fields
	}
	fields = append(fields,
		zap.Int("legacy_raw_simulated_cache_read_tokens", legacyRaw),
		zap.Int("legacy_scaled_simulated_cache_read_tokens", legacy),
	)
	if observed.AnchorKind != "" {
		fields = append(fields,
			zap.String("simulation_anchor_kind", observed.AnchorKind),
			zap.Int("simulation_anchor_record", observed.AnchorRecord),
			zap.Int("simulation_anchor_local_tokens", observed.AnchorLocalTokens),
			zap.String("simulation_anchor_store", observed.AnchorStore),
		)
	}
	if upstreamKnown {
		fields = append(fields,
			zap.Int("legacy_cache_read_error_tokens", legacy-cached),
			zap.Float64("legacy_simulated_cache_hit_rate", float64(legacy)/float64(input)),
			zap.Float64("upstream_cache_hit_rate", float64(cached)/float64(input)),
		)
		if observed.Known {
			fields = append(fields,
				zap.Int("cache_read_error_tokens", observed.Tokens-cached),
				zap.Float64("simulated_cache_hit_rate", float64(observed.Tokens)/float64(input)),
			)
		}
	}
	if legacyComparable && legacy == input {
		// Freeze the trace for the async writer before CommitUsage releases the attempt.
		if trace := p.FullHitTrace(input); trace != nil {
			fields = append(fields, zap.Any("legacy_full_hit_trace", trace))
		}
	}
	return fields
}

func (s *OpenAIGatewayService) wrapPromptCacheShadowHooks(c *gin.Context, account *Account, hooks *OpenAIWSIngressHooks) (*OpenAIWSIngressHooks, func()) {
	if s == nil || s.cfg == nil || s.cfg.IsSecondary() || account == nil || account.Platform != PlatformOpenAI {
		return hooks, func() {}
	}
	wrapped := OpenAIWSIngressHooks{}
	if hooks != nil {
		wrapped = *hooks
	}
	var mu sync.Mutex
	var active *promptCacheShadowAttempt
	activeTurn := -1
	var activeCtx context.Context
	base := context.Background()
	if c != nil && c.Request != nil {
		base = c.Request.Context()
	}
	// The common case is strictly sequential. If a relay observes the next
	// send before the previous AfterTurn, keep its published price for that
	// exact callback without retaining a prompt, worker or unbounded history.
	var pending map[int]*CacheBillingDecision
	priorPricing := wrapped.CacheBillingContext
	// Called only for an admitted send. Bridged turns enter here before
	// building their HTTP request; native WS observes its own outgoing frame.
	bind := func(ctx context.Context, turn int) context.Context {
		mu.Lock()
		defer mu.Unlock()
		if turn < activeTurn || turn == activeTurn && activeCtx == nil {
			return context.WithValue(ctx, promptCacheShadowContextKey{}, (*promptCacheShadowAttempt)(nil))
		}
		if activeCtx != nil && activeTurn == turn {
			if p, ok := cacheBillingPricingFromContext(activeCtx); ok {
				ctx = WithCacheBillingPricing(ctx, p)
			}
			return context.WithValue(ctx, promptCacheShadowContextKey{}, active)
		}
		if active != nil && active.billing != nil {
			b := active.billing
			b.mu.Lock()
			if b.decision != nil && b.decision.Applied {
				if pending == nil {
					pending = make(map[int]*CacheBillingDecision)
				}
				pending[activeTurn] = b.decision
			}
			b.mu.Unlock()
		}
		active.finish(nil, context.Canceled)
		if priorPricing != nil {
			if p := priorPricing(ctx, turn); p != nil {
				ctx = p
			}
		}
		ctx = context.WithValue(ctx, promptCacheShadowContextKey{}, (*promptCacheShadowAttempt)(nil))
		activeCtx, active = s.beginPromptCacheShadow(ctx, c, account)
		if active != nil && active.billing != nil && len(pending) >= 4 {
			active.billing.disabled = "prior_turn_unsettled"
		}
		activeTurn = turn
		return activeCtx
	}
	wrapped.CacheBillingContext = bind
	priorObserve, priorAfter := wrapped.ObserveUpstreamRequest, wrapped.AfterTurn
	priorOutput := wrapped.ObserveUpstreamResponse
	wrapped.ObserveUpstreamResponse = func(turn int, payload []byte) {
		if priorOutput != nil {
			priorOutput(turn, payload)
		}
		mu.Lock()
		a := active
		current := activeTurn
		mu.Unlock()
		if a != nil && turn == current {
			a.offerShadowOutput(shadowOutput{raw: payload})
		}
	}
	wrapped.ObserveUpstreamRequest = func(turn int, body []byte, routingHeaders ...http.Header) {
		if priorObserve != nil {
			priorObserve(turn, body, routingHeaders...)
		}
		a, _ := bind(base, turn).Value(promptCacheShadowContextKey{}).(*promptCacheShadowAttempt)
		if a == nil {
			return
		}
		var headers http.Header
		if len(routingHeaders) > 0 {
			headers = routingHeaders[0]
		}
		a.captureWire(body, "ws", "upstream_wire", promptcache.ProtocolResponses, headers)
	}
	wrapped.AfterTurn = func(turn int, result *OpenAIForwardResult, err error) {
		mu.Lock()
		a := active
		if turn == activeTurn {
			active, activeCtx = nil, nil
		} else {
			a = nil
			if result != nil && pending[turn] != nil {
				result.CacheBilling = pending[turn]
			}
			delete(pending, turn)
		}
		mu.Unlock()
		a.finish(result, err)
		if priorAfter != nil {
			priorAfter(turn, result, err)
		}
	}
	return &wrapped, func() {
		mu.Lock()
		a := active
		active, activeCtx, pending = nil, nil, nil
		mu.Unlock()
		a.finish(nil, context.Canceled)
	}
}

// Keep diagnostic presence evidence separate from CacheReadKnown, which also
// controls existing anti-distillation enforcement. Observing must not enable a
// new ban/billing/scheduling behavior for native Anthropic compatibility routes.
const shadowInlineUsageLimit = 16 << 10

func capturePromptCacheShadowNativeEvent(ctx context.Context, kind, payload string) {
	if len(payload) > shadowInlineUsageLimit {
		return // prefer unknown telemetry to scanning a large content frame
	}
	a, _ := ctx.Value(promptCacheShadowContextKey{}).(*promptCacheShadowAttempt)
	if a == nil {
		return
	}
	switch kind {
	case "message_start":
		a.captureNativeUsage(gjson.Get(payload, "message.usage"))
	case "message_delta", "message", "":
		a.captureNativeUsage(gjson.Get(payload, "usage"))
	}
}

func (a *promptCacheShadowAttempt) captureNativeUsage(usage gjson.Result) {
	if !usage.IsObject() || len(usage.Raw) > shadowInlineUsageLimit {
		return
	}
	fields := []string{"input_tokens_details.cached_tokens", "prompt_tokens_details.cached_tokens", "cache_read_input_tokens", "cache_read_tokens", "cached_tokens", "prompt_cache_hit_tokens"}
	present := false
	for _, path := range fields {
		present = present || usage.Get(path).Exists()
	}
	if !present {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.finished || !openAICacheReadKnownFromUsage(usage) {
		return
	}
	tokens := openAICacheReadTokensFromUsage(usage)
	// Match mergeAnthropicUsage's cumulative semantics: late empty/zero
	// snapshots cannot erase a previously confirmed positive cache bucket.
	if !a.nativeCacheKnown || tokens > 0 || a.nativeCacheTokens <= 0 {
		a.nativeCacheKnown, a.nativeCacheTokens = true, tokens
	}
}

func capturePromptCacheShadowResponseUsage(resp *http.Response, kind, payload string) {
	if resp != nil && resp.Request != nil {
		capturePromptCacheShadowNativeEvent(resp.Request.Context(), kind, payload)
	}
}

func capturePromptCacheShadowOutput(ctx context.Context, payload string) {
	a, _ := ctx.Value(promptCacheShadowContextKey{}).(*promptCacheShadowAttempt)
	if a == nil {
		return
	}
	a.captureOutput(payload)
}

func capturePromptCacheShadowOutputBytes(ctx context.Context, payload []byte) {
	a, _ := ctx.Value(promptCacheShadowContextKey{}).(*promptCacheShadowAttempt)
	if a != nil {
		a.offerShadowOutput(shadowOutput{raw: payload})
	}
}

func capturePromptCacheShadowHTTPOutput(resp *http.Response, payload []byte) {
	if resp != nil && resp.Request != nil {
		capturePromptCacheShadowOutputBytes(resp.Request.Context(), payload)
	}
}

func (a *promptCacheShadowAttempt) captureOutput(payload string) {
	a.offerShadowOutput(shadowOutput{text: payload})
}
