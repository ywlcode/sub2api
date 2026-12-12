package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/internal/site"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

const siteFence = 73910261112

// The account switch is the sole credential grant; pairing only identifies a node.
const siteAccountGrantSQL = `deleted_at IS NULL AND type='apikey' AND parent_account_id IS NULL AND extra->'site_secondary_enabled'='true'::jsonb`

var siteSettingKeysSQL = func() string {
	keys := make([]string, len(service.SiteSettingKeys))
	for i, key := range service.SiteSettingKeys {
		keys[i] = pq.QuoteLiteral(key)
	}
	return strings.Join(keys, ",")
}()

func siteSettingsPredicate() string {
	return "key IN (" + siteSettingKeysSQL + ")"
}

type siteTable struct {
	name         string
	keys         []string
	filter       string
	columns      []string
	requiredJSON map[string]string
}

// This is a deliberately closed list of gateway policy tables, not database
// replication. Passwords, login sessions, payments and credentials of ungranted accounts
// are never exported. All tables share one repeatable-read snapshot.
func siteTables() []siteTable {
	return []siteTable{
		{name: "users", keys: []string{"id"}},
		{name: "groups", keys: []string{"id"}},
		{name: "channels", keys: []string{"id"}},
		{name: "channel_groups", keys: []string{"id"}},
		{name: "channel_model_pricing", keys: []string{"id"}},
		{name: "channel_pricing_intervals", keys: []string{"id"}},
		{name: "channel_account_stats_pricing_rules", keys: []string{"id"}},
		{name: "channel_account_stats_model_pricing", keys: []string{"id"}},
		{name: "channel_account_stats_pricing_intervals", keys: []string{"id"}},
		{name: "tls_fingerprint_profiles", keys: []string{"id"}, filter: "id IN (SELECT (extra->>'tls_fingerprint_profile_id')::bigint FROM accounts WHERE id IN (%[1]s) AND extra->>'tls_fingerprint_profile_id' ~ '^[0-9]+$') OR EXISTS(SELECT 1 FROM accounts WHERE id IN (%[1]s) AND extra->>'tls_fingerprint_profile_id'='-1')"},
		{name: "accounts", keys: []string{"id"}, filter: "id IN (%s)"},
		{name: "account_performance_monitors", keys: []string{"account_id"}, filter: "account_id IN (%s)"},
		{name: "account_groups", keys: []string{"account_id", "group_id"}, filter: "account_id IN (%s)"},
		{name: "api_keys", keys: []string{"id"}},
		{name: "api_key_groups", keys: []string{"api_key_id", "group_id"}},
		{name: "user_allowed_groups", keys: []string{"user_id", "group_id"}},
		{name: "user_group_rate_multipliers", keys: []string{"user_id", "group_id"}},
		{name: "user_subscriptions", keys: []string{"id"}},
		{name: "user_platform_quotas", keys: []string{"id"}},
		{name: "usage_platform_quota_totals", keys: []string{"quota_id"}},
		{name: "composite_model_routes", keys: []string{"id"}},
		{name: "error_passthrough_rules", keys: []string{"id"}},
		{name: "settings", keys: []string{"key"}},
	}
}

type SiteStore struct {
	db                   *sql.DB
	cfg                  site.Config
	tables               []siteTable
	logColumns           map[string][]string
	schema               string
	replicaID            string
	AfterInstall         func(context.Context) error
	BeforeAuthCommit     func() func()
	AfterPolicyInstall   func(context.Context, map[string]bool) error
	MapChannelModel      func(int64, string) string
	AfterImport          func(context.Context, []service.UsageBillingEvent) error
	ExportPricing        func() ([]byte, error)
	InstallPricing       func([]byte) error
	ExportRequestPolicy  func() ([]byte, error)
	InstallRequestPolicy func([]byte) error
	modelRouter          atomic.Pointer[service.SiteModelRouter]
}

func NewSiteStore(db *sql.DB, cfg *config.Config) (*SiteStore, error) {
	s := &SiteStore{db: db, cfg: cfg.Site, tables: siteTables()}
	s.ExportRequestPolicy, s.InstallRequestPolicy = cfg.ExportSiteRequestPolicy, cfg.InstallSiteRequestPolicy
	if cfg.Site.EffectiveMode() == site.Standalone {
		return s, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.bindIdentity(ctx); err != nil {
		return nil, err
	}
	if cfg.IsSecondary() {
		for _, trigger := range []struct{ name, table, event string }{
			{"site_capture_billing", "usage_billing_events", "UPDATE OF state"},
			{"site_capture_error", "ops_error_logs", "INSERT OR UPDATE"},
			{"site_capture_trace", "request_connection_traces", "INSERT OR UPDATE"},
		} {
			var exists bool
			if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_trigger WHERE tgname=$1 AND tgrelid=$2::regclass)`, trigger.name, trigger.table).Scan(&exists); err != nil {
				return nil, err
			}
			if !exists {
				if _, err := db.ExecContext(ctx, `CREATE TRIGGER `+trigger.name+` AFTER `+trigger.event+` ON `+trigger.table+` FOR EACH ROW EXECUTE FUNCTION site_capture_event()`); err != nil {
					return nil, err
				}
			}
		}
	}
	if err := s.initializeContract(ctx); err != nil {
		return nil, err
	}
	if cfg.Site.EffectiveMode() == site.Primary {
		if err := s.initializeProjection(ctx); err != nil {
			return nil, err
		}
		// A peer is registered under its negotiated schema and database identity
		// before its first export snapshot. Startup must not replace that state.
	}
	return s, nil
}

func (s *SiteStore) bindIdentity(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, siteFence); err != nil {
		return err
	}
	var mode, id string
	err = tx.QueryRowContext(ctx, `SELECT mode,node_id,replica_id FROM site_identity WHERE singleton`).Scan(&mode, &id, &s.replicaID)
	if err == nil {
		if mode != s.cfg.EffectiveMode() || id != s.cfg.ID {
			return errors.New("site database identity mismatch; use an independent database for each site")
		}
		return tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if s.cfg.EffectiveMode() == site.Secondary {
		var used bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM api_keys) OR EXISTS(SELECT 1 FROM accounts) OR EXISTS(SELECT 1 FROM usage_billing_events) OR (SELECT count(*)>1 FROM users) OR EXISTS(SELECT 1 FROM users WHERE role<>'admin')`).Scan(&used); err != nil {
			return err
		}
		if used {
			return errors.New("secondary requires a fresh dedicated database; refusing to overwrite existing keys, accounts or billing")
		}
		// Auto-setup may have created a local administrator. There is no panel on
		// a secondary; remove only this otherwise unused bootstrap identity.
		if _, err = tx.ExecContext(ctx, `DELETE FROM users`); err != nil {
			return err
		}
	}
	if s.cfg.EffectiveMode() == site.Secondary {
		s.replicaID = uuid.NewString()
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO site_identity(singleton,mode,node_id,replica_id) VALUES(true,$1,$2,$3)`, s.cfg.EffectiveMode(), s.cfg.ID, s.replicaID)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SiteStore) Schema() string    { return s.schema }
func (s *SiteStore) ReplicaID() string { return s.replicaID }

func (s *SiteStore) Pending(ctx context.Context, limit int) ([]site.Event, error) {
	return s.pendingDelivery(ctx, limit)
}

func (s *SiteStore) PendingIDs(ctx context.Context) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM site_outbox WHERE kind='billing' AND attempted ORDER BY id LIMIT 4096`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func redactSiteRow(table string, raw []byte, p site.Peer) (json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	set := func(k string, v any) {
		if _, ok := obj[k]; ok {
			obj[k], _ = json.Marshal(v)
		}
	}
	switch table {
	case "users":
		set("password_hash", "!site-replica-no-login")
		set("email", "site-user-"+string(obj["id"])+"@replica.invalid")
		set("totp_secret_encrypted", nil)
		set("totp_enabled", false)
		set("totp_enabled_at", nil)
		set("username", "")
		set("notes", "")
		set("balance_notify_extra_emails", "[]")
		set("balance_notify_enabled", false)
	case "api_keys":
		var key string
		if err := json.Unmarshal(obj["key"], &key); err != nil {
			return nil, err
		}
		if string(obj["key"]) == "null" {
			// Outside the hex HMAC namespace, so even the sentinel itself
			// cannot be presented as a credential on the secondary.
			set("key", "!site-primary-admission:"+string(obj["id"]))
		} else {
			set("key", site.KeyDigest(p.Token, key))
		}
		if siteLegacySchemas[p.ConfigSchema] {
			var limit int64
			if raw, ok := obj["context_token_limit"]; ok {
				if err := json.Unmarshal(raw, &limit); err != nil {
					return nil, err
				}
			}
			if limit > 0 {
				// This is a final, deliberately non-HMAC digest. Never hash this
				// predictable sentinel as a credential: no client key may match it.
				set("key", "!site-legacy-unsupported:"+string(obj["id"]))
			}
			delete(obj, "context_token_limit")
		}
	case "accounts":
		var id int64
		_ = json.Unmarshal(obj["id"], &id)
		var kind string
		_ = json.Unmarshal(obj["type"], &kind)
		if kind != service.AccountTypeAPIKey {
			return nil, errors.New("site account must be an API-key account")
		}
		if ref := obj["parent_account_id"]; len(ref) > 0 && string(ref) != "null" {
			return nil, errors.New("site accounts must own their API-key credentials")
		}
		set("proxy_id", nil) // domestic requests must not inherit a US SOCKS proxy
		set("proxy_fallback_origin_id", nil)
		// Request proxy groups contain primary-local proxy IDs. Keep them out
		// even on API-key accounts with stale OAuth configuration in extra.
		var extra map[string]json.RawMessage
		if err := json.Unmarshal(obj["extra"], &extra); err != nil {
			return nil, err
		}
		for _, key := range []string{"openai_proxy_mode", "openai_proxy_ids", "openai_excel_bps_proxy_mode", "openai_excel_bps_proxy_ids"} {
			delete(extra, key)
		}
		// Placement restriction is for the primary's own scheduler. Replica
		// eligibility still uses the original grant and schedulable fields.
		delete(extra, service.AccountExtraPrimaryDisabled)
		obj["extra"], _ = json.Marshal(extra)
		if siteLegacySchemas[p.ConfigSchema] && siteAccountNeedsCurrentReplica(obj) {
			// A legacy replica cannot execute newly introduced platform or
			// cooldown semantics. Route these models through the primary until
			// the replica upgrades, including when another local account overlaps.
			if extra == nil {
				extra = map[string]json.RawMessage{}
			}
			extra[service.AccountExtraSecondaryEnabled] = json.RawMessage(`false`)
			obj["extra"], _ = json.Marshal(extra)
			set("schedulable", false)
		}
		if base := p.BaseURLs[id]; base != "" {
			var creds map[string]json.RawMessage
			if err := json.Unmarshal(obj["credentials"], &creds); err != nil {
				return nil, err
			}
			creds["base_url"], _ = json.Marshal(base)
			// Explicit per-protocol relay URLs take precedence over base_url in
			// the existing gateway. Drop them when selecting a domestic origin,
			// otherwise a US relay silently survives this override.
			delete(creds, "api_base_urls")
			obj["credentials"], _ = json.Marshal(creds)
		}
	case "user_subscriptions":
		set("assigned_by", nil)
		set("notes", "")
	case "settings":
		var key, rawValue string
		_ = json.Unmarshal(obj["key"], &key)
		if key == service.SettingKeyOAuthAutoConfig {
			_ = json.Unmarshal(obj["value"], &rawValue)
			var value map[string]json.RawMessage
			if err := json.Unmarshal([]byte(rawValue), &value); err != nil {
				return nil, err
			}
			projection := map[string]json.RawMessage{}
			if v, ok := value["model_billing"]; ok {
				projection["model_billing"] = v
			}
			encoded, _ := json.Marshal(projection)
			set("value", string(encoded))
		}
	}
	return json.Marshal(obj)
}

func siteRowKey(t siteTable, raw []byte) (string, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return "", err
	}
	if t.name == "settings" {
		var key string
		if err := json.Unmarshal(obj["key"], &key); err != nil || key == "" {
			return "", errors.New("invalid setting key")
		}
		return key, nil
	}
	parts := make([]string, len(t.keys))
	for i, k := range t.keys {
		v, err := strconv.ParseInt(string(obj[k]), 10, 64)
		if err != nil || v <= 0 {
			return "", fmt.Errorf("invalid %s primary key", t.name)
		}
		parts[i] = strconv.FormatInt(v, 10)
	}
	return strings.Join(parts, ","), nil
}

func (s *SiteStore) Install(ctx context.Context, response site.SyncResponse) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, siteFence); err != nil {
		return err
	}
	var primary, version string
	if err = tx.QueryRowContext(ctx, `SELECT COALESCE(primary_id,''),version FROM site_identity WHERE singleton FOR UPDATE`).Scan(&primary, &version); err != nil {
		return err
	}
	if primary != "" && primary != response.PrimaryID {
		return errors.New("replica belongs to another primary")
	}
	if !response.Full && version != response.BaseVersion {
		return errors.New("replica diff base mismatch")
	}
	if _, err = tx.ExecContext(ctx, `UPDATE site_outbox SET delivered=false,delivered_at=NULL WHERE kind='billing' AND delivered AND delivered_at<now()-interval '2 minutes' AND NOT (id=ANY(COALESCE($1::bigint[],'{}')))`, pq.Array(response.Acknowledged)); err != nil {
		return err
	}
	if !response.Full && len(response.Rows) == 0 && len(response.Acknowledged) == 0 && len(response.Rejected) == 0 {
		if _, err = tx.ExecContext(ctx, `UPDATE site_identity SET version=$1,primary_id=$2 WHERE singleton`, response.Version, response.PrimaryID); err != nil {
			return err
		}
		return tx.Commit()
	}
	if response.Protocol >= 6 {
		if err = s.validateLocalReceipts(ctx, tx, response.ReceiptDigests, response.Acknowledged, response.Rejected); err != nil {
			return err
		}
	}
	dirty, changed, previousAccounts, hadPendingBills, err := s.prepareSiteInstall(ctx, tx, response)
	if err != nil {
		return err
	}
	if err = s.installSiteSettlements(ctx, tx, response.Rows); err != nil {
		return err
	}
	if err = s.quarantineLocal(ctx, tx, response.Rejected); err != nil {
		return err
	}
	for _, id := range response.Acknowledged {
		if _, err = tx.ExecContext(ctx, `DELETE FROM site_outbox WHERE id=$1`, id); err != nil {
			return err
		}
	}
	// Policies are replaced from the immutable primary baseline. Monetary
	// tables are then overlaid with precisely the still-unacknowledged debits.
	if err = s.removeAbsentRows(ctx, tx, dirty); err != nil {
		return err
	}
	for _, t := range s.tables {
		if !dirty[t.name] {
			continue
		}
		if err = s.installTable(ctx, tx, t, previousAccounts); err != nil {
			return fmt.Errorf("install %s: %w", t.name, err)
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT COALESCE(j.payload,b.payload) FROM (SELECT id,payload FROM site_outbox WHERE kind='billing' UNION ALL SELECT event_id,payload FROM site_rejected_events WHERE kind='billing' AND state='pending') b LEFT JOIN usage_billing_events j ON j.request_id=b.payload->'command'->>'RequestID' AND j.api_key_id=(b.payload->'command'->>'APIKeyID')::bigint ORDER BY b.id`)
	if err != nil {
		return err
	}
	var pending []service.UsageBillingEvent
	for rows.Next() {
		var raw []byte
		if err = rows.Scan(&raw); err != nil {
			_ = rows.Close()
			return err
		}
		var e service.UsageBillingEvent
		if err = json.Unmarshal(raw, &e); err != nil {
			_ = rows.Close()
			return err
		}
		pending = append(pending, e)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	baselineIDs := map[string]bool{}
	if len(pending) > 0 {
		rows, err := tx.QueryContext(ctx, `SELECT table_name||':'||row_key FROM site_replica_rows r WHERE table_name IN ('users','api_keys','accounts','user_subscriptions') AND EXISTS(SELECT 1 FROM site_install_keys k WHERE k.table_name=r.table_name AND k.row_key=r.row_key)`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}
			baselineIDs[id] = true
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return err
		}
	}
	for _, e := range pending {
		// Removed targets retain their last local state for historical FKs. They
		// were not reset from a new baseline, so must not receive the overlay a
		// second time. The unmodified outbox event still settles on the primary.
		c := &e.Command
		if !baselineIDs["users:"+strconv.FormatInt(c.UserID, 10)] {
			c.BalanceCost = 0
		}
		if !baselineIDs["api_keys:"+strconv.FormatInt(c.APIKeyID, 10)] {
			c.APIKeyQuotaCost, c.APIKeyRateLimitCost = 0, 0
		}
		if !baselineIDs["accounts:"+strconv.FormatInt(c.AccountID, 10)] {
			c.AccountQuotaCost = 0
		}
		if c.SubscriptionID != nil && !baselineIDs["user_subscriptions:"+strconv.FormatInt(*c.SubscriptionID, 10)] {
			c.SubscriptionCost = 0
		}
		if err = replaySiteDebit(ctx, tx, &e); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE site_identity SET version=$1,primary_id=$2 WHERE singleton`, response.Version, response.PrimaryID)
	if err != nil {
		return err
	}
	if s.BeforeAuthCommit != nil && siteAuthConfigurationChanged(changed) {
		finish := s.BeforeAuthCommit()
		if finish != nil {
			defer finish()
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	// A heartbeat only renews the lease. Do not rebuild clients/caches
	// when the authoritative snapshot and pending overlays are unchanged.
	if !response.Full && len(response.Rows) == 0 && !hadPendingBills && len(response.Acknowledged) == 0 {
		return nil
	}
	if s.InstallPricing != nil && (response.Full || changed["$pricing"]) {
		var raw []byte
		if err = s.db.QueryRowContext(ctx, `SELECT value FROM site_replica_rows WHERE table_name='$pricing' AND row_key='catalog'`).Scan(&raw); err != nil {
			return err
		}
		if err = s.InstallPricing(raw); err != nil {
			return err
		}
	}
	if s.InstallRequestPolicy != nil && (response.Full || changed["$policy"]) {
		var raw []byte
		if err = s.db.QueryRowContext(ctx, `SELECT value FROM site_replica_rows WHERE table_name='$policy' AND row_key='request'`).Scan(&raw); err != nil {
			return err
		}
		if err = s.InstallRequestPolicy(raw); err != nil {
			return err
		}
	}
	if s.AfterInstall != nil && (response.Full || len(changed) > 1) {
		if err := s.AfterInstall(ctx); err != nil {
			return err
		}
	}
	if s.AfterPolicyInstall != nil {
		if err := s.AfterPolicyInstall(ctx, changed); err != nil {
			return err
		}
	}
	for _, name := range []string{"$full", "accounts", "account_groups", "composite_model_routes", "groups", "api_keys", "api_key_groups"} {
		if changed[name] {
			return s.refreshModelRouter(ctx)
		}
	}
	return nil
}

func siteAuthConfigurationChanged(changed map[string]bool) bool {
	for _, table := range []string{"$full", "users", "api_keys", "groups", "api_key_groups", "user_allowed_groups", "user_group_rate_multipliers"} {
		if changed[table] {
			return true
		}
	}
	return false
}

func quotedColumns(columns []string) string {
	out := make([]string, len(columns))
	for i, c := range columns {
		out[i] = `"` + c + `"`
	}
	return strings.Join(out, ",")
}

func (s *SiteStore) installTable(ctx context.Context, tx *sql.Tx, t siteTable, previousAccounts []byte) error {
	if t.name == "settings" {
		return s.installSiteSettings(ctx, tx)
	}
	columns := quotedColumns(t.columns)
	selected := make([]string, len(t.columns))
	for i, c := range t.columns {
		selected[i] = `decoded."` + c + `"`
		if dataType, ok := t.requiredJSON[c]; ok {
			// jsonb_populate_record maps a JSON null to SQL NULL, even for
			// NOT NULL JSON columns. Preserve the original JSON value there;
			// an absent field still yields SQL NULL and fails the constraint.
			selected[i] = `(r.value->` + pq.QuoteLiteral(c) + `)::` + dataType
		}
	}
	var updates, before, after []string
	for _, c := range t.columns {
		isKey := false
		for _, k := range t.keys {
			if c == k {
				isKey = true
			}
		}
		// Updating status fires a revision trigger even when the value did not
		// change. Apply primary status/revision separately from monetary updates.
		if t.name == "users" && (c == "status" || c == "moderation_status_revision") {
			continue
		}
		if !isKey {
			value := `EXCLUDED."` + c + `"`
			if t.name == "accounts" {
				value = siteAccountUpdateValue(c)
			}
			updates = append(updates, `"`+c+`"=`+value)
			before = append(before, `"`+t.name+`"."`+c+`"`)
			after = append(after, value)
		}
	}
	conflict := "DO NOTHING"
	if len(updates) > 0 {
		conflict = "DO UPDATE SET " + strings.Join(updates, ",") + " WHERE ROW(" + strings.Join(before, ",") + ") IS DISTINCT FROM ROW(" + strings.Join(after, ",") + ")"
	}
	query := `INSERT INTO "` + t.name + `" (` + columns + `) SELECT ` + strings.Join(selected, ",") + ` FROM site_replica_rows r CROSS JOIN LATERAL jsonb_populate_record(NULL::"` + t.name + `",r.value) decoded WHERE r.table_name=$1 AND EXISTS(SELECT 1 FROM site_install_keys k WHERE k.table_name=r.table_name AND k.row_key=r.row_key) ON CONFLICT (` + quotedColumns(t.keys) + `) ` + conflict
	args := []any{t.name}
	if t.name == "accounts" {
		args = append(args, string(previousAccounts))
	}
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return err
	}
	if t.name == "users" {
		if _, err := tx.ExecContext(ctx, `UPDATE users u SET status=r.value->>'status' FROM site_replica_rows r WHERE r.table_name='users' AND r.row_key=u.id::text AND EXISTS(SELECT 1 FROM site_install_keys k WHERE k.table_name='users' AND k.row_key=r.row_key) AND u.status IS DISTINCT FROM r.value->>'status'`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE users u SET moderation_status_revision=(r.value->>'moderation_status_revision')::bigint FROM site_replica_rows r WHERE r.table_name='users' AND r.row_key=u.id::text AND EXISTS(SELECT 1 FROM site_install_keys k WHERE k.table_name='users' AND k.row_key=r.row_key) AND u.moderation_status_revision IS DISTINCT FROM (r.value->>'moderation_status_revision')::bigint`)
		return err
	}
	return nil
}

func siteAccountUpdateValue(column string) string {
	value := `EXCLUDED."` + column + `"`
	old := `($2::jsonb->accounts.id::text)`
	unchangedPolicy := old + `->'credentials' IS NOT DISTINCT FROM to_jsonb(EXCLUDED.credentials) AND ` + old + `->'status' IS NOT DISTINCT FROM to_jsonb(EXCLUDED.status) AND ` + old + `->'schedulable' IS NOT DISTINCT FROM to_jsonb(EXCLUDED.schedulable)`
	switch column {
	case "status", "schedulable", "error_message", "rate_limited_at", "rate_limit_reset_at", "overload_until", "temp_unschedulable_until", "temp_unschedulable_reason", "session_window_start", "session_window_end", "session_window_status":
		return `CASE WHEN ` + unchangedPolicy + ` AND ` + old + `->'` + column + `' IS NOT DISTINCT FROM to_jsonb(EXCLUDED)->'` + column + `' THEN accounts."` + column + `" ELSE ` + value + ` END`
	case "last_used_at":
		return `GREATEST(accounts.last_used_at,EXCLUDED.last_used_at)`
	case "extra":
		// Keep local per-model rate limits while restoring only monetary counters
		// and authoritative settings from the primary baseline.
		return `CASE WHEN ` + unchangedPolicy + ` AND ` + old + `->'extra'->'model_rate_limits' IS NOT DISTINCT FROM EXCLUDED.extra->'model_rate_limits' THEN (COALESCE(EXCLUDED.extra,'{}'::jsonb)-'model_rate_limits') || CASE WHEN accounts.extra ? 'model_rate_limits' THEN jsonb_build_object('model_rate_limits',accounts.extra->'model_rate_limits') ELSE '{}'::jsonb END ELSE ` + value + ` END`
	}
	return value
}

func rowKeySQL(t siteTable, alias string) string {
	parts := make([]string, len(t.keys))
	for i, k := range t.keys {
		parts[i] = alias + `."` + k + `"::text`
	}
	return strings.Join(parts, `||','||`)
}

func (s *SiteStore) removeAbsentRows(ctx context.Context, tx *sql.Tx, dirty map[string]bool) error {
	for i := len(s.tables) - 1; i >= 0; i-- {
		t := s.tables[i]
		if !dirty[t.name] {
			continue
		}
		condition := `NOT EXISTS(SELECT 1 FROM site_replica_rows r WHERE r.table_name=$1 AND r.row_key=` + rowKeySQL(t, "t") + `)`
		query := `DELETE FROM "` + t.name + `" t WHERE ` + condition
		switch t.name {
		case "users", "api_keys", "groups", "accounts", "user_subscriptions", "user_platform_quotas":
			// Keep FK targets for in-flight requests/historical local logs, but
			// immediately make deleted/revoked data ineligible for new requests.
			// Release live partial-unique keys before inserting a replacement. A
			// soft-deleted primary row can still be present in the snapshot.
			query = `UPDATE "` + t.name + `" t SET deleted_at=NOW() WHERE deleted_at IS NULL AND (` + condition + ` OR EXISTS(SELECT 1 FROM site_replica_rows r WHERE r.table_name=$1 AND r.row_key=` + rowKeySQL(t, "t") + ` AND r.value->>'deleted_at' IS NOT NULL))`
		case "settings":
			query += " AND " + siteSettingsPredicate()
		}
		query += ` AND EXISTS(SELECT 1 FROM site_install_keys k WHERE k.table_name=$1 AND k.row_key=` + rowKeySQL(t, "t") + `)`
		if _, err := tx.ExecContext(ctx, query, t.name); err != nil {
			return err
		}
	}
	return nil
}

// Build from the committed primary baseline, not local cooldown/usage overlays.
// Thus one transient upstream failure does not change the request's location.
func (s *SiteStore) refreshModelRouter(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT table_name,value FROM site_replica_rows WHERE table_name IN ('accounts','account_groups','composite_model_routes','groups','api_keys','api_key_groups') ORDER BY table_name,row_key`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var accounts []service.Account
	var routes []service.CompositeModelRoute
	var groups []service.Group
	var keys []service.APIKey
	bindings := map[int64][]service.AccountGroup{}
	keyGroups := map[int64][]int64{}
	for rows.Next() {
		var table string
		var raw []byte
		if err := rows.Scan(&table, &raw); err != nil {
			return err
		}
		switch table {
		case "accounts":
			var a struct {
				ID                     int64
				Platform, Type, Status string
				Schedulable            bool
				Credentials, Extra     map[string]any
			}
			if err := json.Unmarshal(raw, &a); err != nil {
				return err
			}
			accounts = append(accounts, service.Account{ID: a.ID, Platform: a.Platform, Type: a.Type, Status: a.Status, Schedulable: a.Schedulable, Credentials: a.Credentials, Extra: a.Extra})
		case "account_groups":
			var a struct {
				AccountID     int64    `json:"account_id"`
				GroupID       int64    `json:"group_id"`
				AllowedModels []string `json:"allowed_models"`
			}
			if err := json.Unmarshal(raw, &a); err != nil {
				return err
			}
			bindings[a.AccountID] = append(bindings[a.AccountID], service.AccountGroup{AccountID: a.AccountID, GroupID: a.GroupID, AllowedModels: a.AllowedModels})
		case "composite_model_routes":
			var route service.CompositeModelRoute
			if err := json.Unmarshal(raw, &route); err != nil {
				return err
			}
			routes = append(routes, route)
		case "groups":
			var g struct {
				ID               int64
				Platform, Status string
			}
			if err := json.Unmarshal(raw, &g); err != nil {
				return err
			}
			groups = append(groups, service.Group{ID: g.ID, Platform: g.Platform, Status: g.Status})
		case "api_keys":
			var k struct {
				ID               int64
				Key              string
				GroupID          *int64            `json:"group_id"`
				ModelMapping     map[string]string `json:"model_mapping"`
				ConcurrencyLimit int               `json:"concurrency_limit"`
				IPWhitelist      []string          `json:"ip_whitelist"`
				IPBlacklist      []string          `json:"ip_blacklist"`
			}
			if err := json.Unmarshal(raw, &k); err != nil {
				return err
			}
			keys = append(keys, service.APIKey{ID: k.ID, Key: k.Key, GroupID: k.GroupID, ModelMapping: k.ModelMapping,
				ConcurrencyLimit: k.ConcurrencyLimit, IPWhitelist: k.IPWhitelist, IPBlacklist: k.IPBlacklist})
		case "api_key_groups":
			var g struct {
				KeyID   int64 `json:"api_key_id"`
				GroupID int64 `json:"group_id"`
			}
			if err := json.Unmarshal(raw, &g); err != nil {
				return err
			}
			keyGroups[g.KeyID] = append(keyGroups[g.KeyID], g.GroupID)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range accounts {
		accounts[i].AccountGroups = bindings[accounts[i].ID]
		for _, binding := range accounts[i].AccountGroups {
			accounts[i].GroupIDs = append(accounts[i].GroupIDs, binding.GroupID)
		}
	}
	for i := range keys {
		keys[i].GroupIDs = keyGroups[keys[i].ID]
	}
	s.modelRouter.Store(service.NewSiteModelRouter(accounts, routes, groups, keys, s.MapChannelModel))
	return nil
}

func (s *SiteStore) MatchLocalModel(key, model, endpoint string) bool {
	return s.modelRouter.Load().Match(site.KeyDigest(s.cfg.Token, key), model, endpoint)
}

func (s *SiteStore) HasDiscoveryKey(key string) bool {
	return len(key) > 0 && len(key) <= service.MaxAPIKeyCredentialBytes &&
		s.modelRouter.Load().HasDiscoveryKey(site.KeyDigest(s.cfg.Token, key))
}
