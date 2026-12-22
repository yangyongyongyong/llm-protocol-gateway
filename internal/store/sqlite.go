package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/luca/llm-protocol-gateway/internal/config"
	"github.com/luca/llm-protocol-gateway/internal/domain"
)

const schemaVersion = 6

type Store struct {
	path   string
	db     *sql.DB // writer: MaxOpenConns(1), all Exec/Begin serialize here
	readDB *sql.DB // reader pool: WAL readers don't block the writer
}

// reader returns the read-only connection pool, falling back to the writer
// connection when a dedicated reader wasn't opened (keeps tests / callers that
// build a bare Store safe).
func (s *Store) reader() *sql.DB {
	if s.readDB != nil {
		return s.readDB
	}
	return s.db
}

func Open(path string) (*Store, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// synchronous=NORMAL is the standard WAL pairing: still fsyncs at WAL
	// checkpoints, but skips the fsync-per-commit that the default FULL does,
	// cutting per-request disk wear without weakening WAL's own crash-safety
	// guarantee (a crash can only lose the last few uncommitted transactions,
	// never corrupt the DB).
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)&_pragma=auto_vacuum(INCREMENTAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	store := &Store{path: path, db: db}
	if err := store.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil && !os.IsNotExist(err) {
		_ = db.Close()
		return nil, err
	}
	// Dedicated read-only connection pool. In WAL mode readers never block the
	// single writer (and vice-versa), so heavy log/usage queries stop starving
	// request-hot-path writes that must share the single writer connection.
	// query_only prevents accidental writes on this pool.
	readDB, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_pragma=query_only(ON)&mode=ro")
	if err == nil {
		readDB.SetMaxOpenConns(4)
		store.readDB = readDB
	} else {
		slog.Warn("failed to open read-only sqlite pool; falling back to writer", "error", err)
	}
	return store, nil
}

func OpenDefault() (*Store, error) {
	path, err := DefaultDBPath()
	if err != nil {
		return nil, err
	}
	return Open(path)
}

// DefaultDBPath resolves the SQLite database path. It reuses the config
// directory resolution strategy from internal/config: an explicit GATEWAY_DB
// override wins, then GATEWAY_CONFIG when it points at a .db file, then the
// per-user config dir, then a home-directory fallback. The database file is
// always named gateway.db within the resolved directory.
func DefaultDBPath() (string, error) {
	if path := strings.TrimSpace(os.Getenv("GATEWAY_DB")); path != "" {
		return filepath.Abs(path)
	}
	if path := strings.TrimSpace(os.Getenv("GATEWAY_CONFIG")); strings.HasSuffix(strings.ToLower(path), ".db") {
		return filepath.Abs(path)
	}
	configPath, err := config.DefaultConfigPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(configPath), "gateway.db"), nil
}

func (s *Store) Path() string {
	return s.path
}

func (s *Store) Close() error {
	if s.readDB != nil {
		_ = s.readDB.Close()
	}
	return s.db.Close()
}

func (s *Store) migrate() error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS settings (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS providers (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			protocol TEXT NOT NULL,
			base_url TEXT NOT NULL,
			api_key_source TEXT NOT NULL DEFAULT '',
			default_model TEXT NOT NULL DEFAULT '',
			default_thinking_depth TEXT NOT NULL DEFAULT '',
			health_status TEXT NOT NULL DEFAULT '',
			auth_header TEXT NOT NULL DEFAULT '',
			extra_endpoint TEXT NOT NULL DEFAULT '',
			position INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS models (
			provider_id TEXT NOT NULL,
			id TEXT NOT NULL,
			protocol TEXT NOT NULL,
			context_length INTEGER NOT NULL DEFAULT 0,
			in_menu INTEGER NOT NULL DEFAULT 1,
			position INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (provider_id, id)
		)`,
		`CREATE TABLE IF NOT EXISTS routes (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			output_endpoint_id TEXT NOT NULL DEFAULT '',
			provider_id TEXT NOT NULL,
			output_protocol TEXT NOT NULL,
			enabled INTEGER NOT NULL DEFAULT 1,
			position INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS api_keys (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			key TEXT NOT NULL UNIQUE,
			route_id TEXT NOT NULL DEFAULT '',
			model_override TEXT NOT NULL DEFAULT '',
			thinking_depth_override TEXT NOT NULL DEFAULT '',
			enabled INTEGER NOT NULL DEFAULT 1,
			created_at TEXT NOT NULL DEFAULT '',
			last_used_at TEXT NOT NULL DEFAULT '',
			position INTEGER NOT NULL DEFAULT 0
		)`,
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
	}
	// Providers gained Claude OAuth columns in schema version 2. SQLite has no
	// "ADD COLUMN IF NOT EXISTS", so check PRAGMA table_info first; this keeps
	// startup idempotent for both fresh and pre-existing databases, mirroring
	// the CREATE TABLE IF NOT EXISTS style used above.
	oauthColumns := []struct{ name, definition string }{
		{"auth_type", "TEXT NOT NULL DEFAULT ''"},
		{"oauth_access_token", "TEXT NOT NULL DEFAULT ''"},
		{"oauth_refresh_token", "TEXT NOT NULL DEFAULT ''"},
		{"oauth_expires_at", "TEXT NOT NULL DEFAULT ''"},
		{"oauth_scope", "TEXT NOT NULL DEFAULT ''"},
		{"oauth_account_label", "TEXT NOT NULL DEFAULT ''"},
		// owner_user_id: console user that created the provider ("" = admin).
		{"owner_user_id", "TEXT NOT NULL DEFAULT ''"},
		// disabled: admin kill switch; 0 = enabled (default for legacy rows).
		{"disabled", "INTEGER NOT NULL DEFAULT 0"},
		// self_reg_*: provider-scoped bearer-token self-registration state
		// (see domain.ProviderSelfRegistration). Empty token hash = not set up.
		{"self_reg_token_hash", "TEXT NOT NULL DEFAULT ''"},
		{"self_reg_token_preview", "TEXT NOT NULL DEFAULT ''"},
		{"self_reg_created_at", "TEXT NOT NULL DEFAULT ''"},
		{"self_reg_last_seen_at", "TEXT NOT NULL DEFAULT ''"},
		// deleted / deleted_at: soft-delete state (see domain.Provider.Deleted).
		// 0/'' = not deleted (default for legacy rows). Deletion never removes
		// the row; only an explicit purge does.
		{"deleted", "INTEGER NOT NULL DEFAULT 0"},
		{"deleted_at", "TEXT NOT NULL DEFAULT ''"},
		// coding_plan_provider / team_*: Zhipu coding-plan quota-query config
		// (see domain.Provider). Empty for every non-Zhipu provider.
		{"coding_plan_provider", "TEXT NOT NULL DEFAULT ''"},
		{"team_organization_id", "TEXT NOT NULL DEFAULT ''"},
		{"team_project_id", "TEXT NOT NULL DEFAULT ''"},
		// oauth_user_id / oauth_domain: the two identity headers a WorkBuddy
		// subscription request carries besides its bearer (X-User-Id /
		// X-Domain). Empty for every other auth type.
		{"oauth_user_id", "TEXT NOT NULL DEFAULT ''"},
		{"oauth_domain", "TEXT NOT NULL DEFAULT ''"},
		// oauth_json: the credential fields a newer subscription needs beyond
		// the shared token columns (a ZCode minted key and its team project, a
		// Trae device identity). One column serves them all, so adding a
		// subscription no longer needs a migration of its own. Secrets live
		// here exactly as in the token columns; nothing reads it to the client.
		{"oauth_json", "TEXT NOT NULL DEFAULT ''"},
		// rtk_compress: provider-level switch for gateway-side tool-result
		// compression (see domain.Provider.RTKCompress).
		{"rtk_compress", "INTEGER NOT NULL DEFAULT 0"},
		// responses_tool_schema_patch: opt-in repair of Responses tool schemas
		// (see domain.Provider.ResponsesToolSchemaPatch). Off by default so
		// pass-through leaves tool schemas alone.
		{"responses_tool_schema_patch", "INTEGER NOT NULL DEFAULT 0"},
		// checkin_enabled: the per-subscription daily check-in switch (see
		// domain.Provider.CheckinEnabled). Off by default, so no existing
		// install starts pressing 签到 on its accounts.
		{"checkin_enabled", "INTEGER NOT NULL DEFAULT 0"},
		// first_packet_timeout_sec: how long one attempt to this provider may
		// wait for the upstream's response headers before the gateway abandons
		// it (see domain.Provider.FirstPacketTimeoutSec). 0 = no limit, which
		// is every provider's behavior before this column existed.
		{"first_packet_timeout_sec", "INTEGER NOT NULL DEFAULT 0"},
		// max_concurrent_requests / queue_wait_seconds: this provider's
		// admission lane (see domain.Provider.MaxConcurrentRequests).
		// 0/0 = no lane, i.e. today's behavior.
		{"max_concurrent_requests", "INTEGER NOT NULL DEFAULT 0"},
		{"queue_wait_seconds", "INTEGER NOT NULL DEFAULT 0"},
		// requests_per_minute: this provider's per-minute request budget, counted
		// at admission (see domain.Provider.RequestsPerMinute). 0 = no limit.
		{"requests_per_minute", "INTEGER NOT NULL DEFAULT 0"},
		// lane_group: the account several Provider rows of one subscription share
		// their lane with (see domain.Provider.LaneGroup). '' = own account.
		{"lane_group", "TEXT NOT NULL DEFAULT ''"},
		// protocol_support / protocol_probed_at: 这台上游实测支持哪些线协议
		// （见 domain.Provider.ProtocolSupport）。由创建/改 baseUrl 之后的后台
		// 探测写下；'' 表示还没探过。
		{"protocol_support", "TEXT NOT NULL DEFAULT ''"},
		{"protocol_endpoints", "TEXT NOT NULL DEFAULT ''"},
		{"protocol_probed_at", "TEXT NOT NULL DEFAULT ''"},
	}
	for _, column := range oauthColumns {
		if err := addColumnIfMissing(tx, "providers", column.name, column.definition); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
	}
	if err := ensureRequestLogsTable(tx); err != nil {
		return fmt.Errorf("migrate request_logs: %w", err)
	}
	if err := ensureUsageDailyTables(tx); err != nil {
		return fmt.Errorf("migrate usage_daily: %w", err)
	}
	if err := ensureModelPricesTable(tx); err != nil {
		return fmt.Errorf("migrate model_prices: %w", err)
	}
	if err := ensureRTKDailyTable(tx); err != nil {
		return fmt.Errorf("migrate rtk_daily: %w", err)
	}
	if err := ensureAlertsTable(tx); err != nil {
		return fmt.Errorf("migrate alerts: %w", err)
	}
	if err := ensureQuotaKeeperTables(tx); err != nil {
		return fmt.Errorf("migrate scheduled_tasks: %w", err)
	}
	if err := ensureCheckinTable(tx); err != nil {
		return fmt.Errorf("migrate checkins: %w", err)
	}
	if err := ensureSessionPinsTable(tx); err != nil {
		return fmt.Errorf("migrate session_pins: %w", err)
	}
	if err := ensureHostMetricsTable(tx); err != nil {
		return fmt.Errorf("migrate host_metrics_samples: %w", err)
	}
	if err := reverseLegacyProtocolFlow(tx); err != nil {
		return fmt.Errorf("migrate protocol_flow direction: %w", err)
	}
	if err := addColumnIfMissing(tx, "api_keys", "model_aliases", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	// stream_enabled defaults to 1 so existing keys keep streaming on.
	if err := addColumnIfMissing(tx, "api_keys", "stream_enabled", "INTEGER NOT NULL DEFAULT 1"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if err := addColumnIfMissing(tx, "api_keys", "fallback_provider_ids", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	// fallback_models is index-aligned with fallback_provider_ids; unlike the
	// legacy map it can distinguish two rows of the same provider.
	if err := addColumnIfMissing(tx, "api_keys", "fallback_models", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if err := addColumnIfMissing(tx, "api_keys", "active_provider_id", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if err := addColumnIfMissing(tx, "api_keys", "fallback_model_overrides", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	// Multi-user support: keys carry an owner; empty owner means admin-owned.
	if err := addColumnIfMissing(tx, "api_keys", "owner_user_id", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	// Multiple forwarding profiles per key + the currently active profile id.
	if err := addColumnIfMissing(tx, "api_keys", "profiles", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if err := addColumnIfMissing(tx, "api_keys", "active_profile_id", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	// schedule_mode: which provider of the key's chain answers a request
	// (see domain.APIKey.ScheduleMode). '' = the historical order.
	if err := addColumnIfMissing(tx, "api_keys", "schedule_mode", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	// session_affinity_disabled: per-key switch that turns off conversation
	// stickiness. 0 keeps the historical behavior.
	if err := addColumnIfMissing(tx, "api_keys", "session_affinity_disabled", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if err := addColumnIfMissing(tx, "api_keys", "max_output_tokens", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	// first_packet_timeout_sec: 这个 Key 等上游响应头的上限（0 = 按 Provider 的
	// 设置走）。默认 0，所以升级前建的 Key 行为完全不变。
	if err := addColumnIfMissing(tx, "api_keys", "first_packet_timeout_sec", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	// same_provider_retries: 同一个 Provider 上最多再试几次（0 = 一失败就换下
	// 一个节点，升级前的行为）。
	if err := addColumnIfMissing(tx, "api_keys", "same_provider_retries", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	// Per-key quota (see domain.APIKey.Quota*): a reset window plus two budgets.
	// All three default to "no quota", so every key that existed before the
	// feature keeps behaving exactly as it did.
	if err := addColumnIfMissing(tx, "api_keys", "quota_window", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if err := addColumnIfMissing(tx, "api_keys", "quota_tokens", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if err := addColumnIfMissing(tx, "api_keys", "quota_cost_micros", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	// Codex config-copy dialog: per-key "keep official login" toggle, off by default.
	if err := addColumnIfMissing(tx, "api_keys", "codex_keep_official_login", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	// display_name: what the upstream calls the model to its own users (Qoder
	// routes on keys like qmodel_38max and shows "Qwen3.8-Max"). Display-only —
	// a request still names the model by id — and empty for every vendor whose
	// model id is already its label.
	if err := addColumnIfMissing(tx, "models", "display_name", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	// free / rate / rate_was: what the upstream charges for this model, read
	// from its own listing (Qoder publishes a credits multiple per model, and a
	// 0 that is really a running discount). Zero across every vendor that gives
	// no per-model price, which is why the console hides the badges instead of
	// showing 0×.
	if err := addColumnIfMissing(tx, "models", "free", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if err := addColumnIfMissing(tx, "models", "rate", "REAL NOT NULL DEFAULT 0"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if err := addColumnIfMissing(tx, "models", "rate_was", "REAL NOT NULL DEFAULT 0"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	// context_override: 运维给这个模型单独定的上下文窗口，0 = 没定。它和
	// context_length 分开存：后者记录「上游/厂商怎么说」，每次目录同步都会重写，
	// 而运维的话不能被同步冲掉。
	if err := addColumnIfMissing(tx, "models", "context_override", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	// max_output_tokens / max_output_tokens_override：分别持久化上游或推算的默认输出上限与运维覆盖值。
	if err := addColumnIfMissing(tx, "models", "max_output_tokens", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if err := addColumnIfMissing(tx, "models", "max_output_tokens_override", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS users (
		id TEXT PRIMARY KEY,
		username TEXT NOT NULL UNIQUE,
		password_hash TEXT NOT NULL DEFAULT '',
		role TEXT NOT NULL DEFAULT 'user',
		allowed_provider_ids TEXT NOT NULL DEFAULT '',
		enabled INTEGER NOT NULL DEFAULT 1,
		created_at TEXT NOT NULL DEFAULT '',
		last_login_at TEXT NOT NULL DEFAULT ''
	)`); err != nil {
		return fmt.Errorf("migrate users: %w", err)
	}
	// last_active_at: latest console API request time (flushed at most every
	// 5 minutes; the accurate value lives in gateway memory).
	if err := addColumnIfMissing(tx, "users", "last_active_at", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return fmt.Errorf("migrate users: %w", err)
	}
	// RBAC columns. role_id holds the role row (or built-in role name); a
	// legacy row keeps role but gets role_id backfilled below.
	for _, column := range []struct{ name, definition string }{
		{"role_id", "TEXT NOT NULL DEFAULT ''"},
		{"display_name", "TEXT NOT NULL DEFAULT ''"},
		{"avatar_url", "TEXT NOT NULL DEFAULT ''"},
		// 下游网关账号（父子对接）。空 kind 由代码解释成 local，所以升级前的
		// 所有行不需要回填。
		{"kind", "TEXT NOT NULL DEFAULT ''"},
		{"gateway_id", "TEXT NOT NULL DEFAULT ''"},
		// owner_user_id 只用于 peer 行：下游网关归属的真实用户。空表示未归属。
		{"owner_user_id", "TEXT NOT NULL DEFAULT ''"},
		// 下游网关强制覆盖参数（仅 kind=peer 使用；留空表示默认透传）。
		{"peer_override_provider_id", "TEXT NOT NULL DEFAULT ''"},
		{"peer_override_model", "TEXT NOT NULL DEFAULT ''"},
		{"peer_override_thinking_depth", "TEXT NOT NULL DEFAULT ''"},
		{"peer_management_url", "TEXT NOT NULL DEFAULT ''"},
	} {
		if err := addColumnIfMissing(tx, "users", column.name, column.definition); err != nil {
			return fmt.Errorf("migrate users: %w", err)
		}
	}
	if _, err := tx.Exec(`UPDATE users SET role_id = CASE WHEN role = 'admin' THEN 'admin' ELSE 'user' END
		WHERE TRIM(role_id) = ''`); err != nil {
		return fmt.Errorf("migrate users role_id: %w", err)
	}
	// Role assignment of shared resources: which providers a "granted"-scope
	// user may bind keys to. Kept separate from the role so changing a role
	// does not silently widen or narrow an individual's grants.
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS peer_grant_audits (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		peer_user_id TEXT NOT NULL,
		actor_user_id TEXT NOT NULL DEFAULT '',
		actor_username TEXT NOT NULL DEFAULT '',
		actor_display_name TEXT NOT NULL DEFAULT '',
		grant_mode TEXT NOT NULL DEFAULT '',
		before_provider_ids TEXT NOT NULL DEFAULT '[]',
		after_provider_ids TEXT NOT NULL DEFAULT '[]',
		created_at TEXT NOT NULL
	)`); err != nil {
		return fmt.Errorf("migrate peer_grant_audits: %w", err)
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_peer_grant_audits_peer_created ON peer_grant_audits(peer_user_id, created_at DESC, id DESC)`); err != nil {
		return fmt.Errorf("migrate peer_grant_audits index: %w", err)
	}
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS user_resource_grants (
		user_id TEXT NOT NULL,
		resource_id TEXT NOT NULL,
		PRIMARY KEY (user_id, resource_id)
	)`); err != nil {
		return fmt.Errorf("migrate user_resource_grants: %w", err)
	}
	if err := backfillResourceGrants(tx); err != nil {
		return fmt.Errorf("migrate user_resource_grants backfill: %w", err)
	}
	// Custom roles. Built-ins are answered from code and never stored here.
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS roles (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL DEFAULT '',
		description TEXT NOT NULL DEFAULT '',
		scope TEXT NOT NULL DEFAULT 'own',
		permissions TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL DEFAULT ''
	)`); err != nil {
		return fmt.Errorf("migrate roles: %w", err)
	}
	if err := ensureMonitoringSchema(tx); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO settings (key, value) VALUES ('version', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, fmt.Sprintf("%d", schemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

// backfillResourceGrants copies the legacy allowed_provider_ids column into
// user_resource_grants, but only for users who have no grant rows yet so a
// second migration pass never resurrects grants an admin revoked.
func backfillResourceGrants(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT id, allowed_provider_ids FROM users
		WHERE TRIM(allowed_provider_ids) <> ''
		AND id NOT IN (SELECT user_id FROM user_resource_grants)`)
	if err != nil {
		return err
	}
	type grant struct{ userID, providerID string }
	grants := []grant{}
	for rows.Next() {
		var userID, raw string
		if err := rows.Scan(&userID, &raw); err != nil {
			rows.Close()
			return err
		}
		for _, providerID := range decodeProviderIDList(raw) {
			grants = append(grants, grant{userID: userID, providerID: providerID})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, item := range grants {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO user_resource_grants (user_id, resource_id) VALUES (?, ?)`, item.userID, item.providerID); err != nil {
			return err
		}
	}
	return nil
}

// addColumnIfMissing runs ALTER TABLE ... ADD COLUMN for the given column only
// if it is not already present, since SQLite lacks ADD COLUMN IF NOT EXISTS.
func addColumnIfMissing(tx *sql.Tx, table, column, definition string) error {
	rows, err := tx.Query(fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return err
	}
	exists := false
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull int
		var defaultValue sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &colType, &notNull, &defaultValue, &pk); err != nil {
			_ = rows.Close()
			return err
		}
		if name == column {
			exists = true
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if exists {
		return nil
	}
	_, err = tx.Exec(fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, table, column, definition))
	return err
}

// Initialized reports whether the database already holds gateway state. It is
// used to decide whether a one-time JSON import should run.
func (s *Store) Initialized() (bool, error) {
	var value string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key = 'initialized'`).Scan(&value)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return value == "true", nil
}

func (s *Store) markInitialized(tx *sql.Tx) error {
	_, err := tx.Exec(`INSERT INTO settings (key, value) VALUES ('initialized', 'true')
		ON CONFLICT(key) DO UPDATE SET value = 'true'`)
	return err
}

func (s *Store) Load(defaultState domain.GatewayState) (domain.GatewayState, error) {
	state := defaultState

	providers, err := s.loadProviders()
	if err != nil {
		return domain.GatewayState{}, err
	}
	state.Providers = providers

	routes, err := s.loadRoutes()
	if err != nil {
		return domain.GatewayState{}, err
	}
	state.Routes = routes

	keys, err := s.loadAPIKeys()
	if err != nil {
		return domain.GatewayState{}, err
	}
	state.APIKeys = keys

	state.Models = []domain.Model{}
	state.Metrics = domain.MetricsSnapshot{}

	if raw := s.setting("publicAccess"); raw != "" {
		var settings domain.PublicAccessSettings
		if err := json.Unmarshal([]byte(raw), &settings); err == nil {
			// Legacy configs predate exposeApi/exposeUi. Default each surface on
			// when its hostname is present (or both on for older single-domain setups).
			var rawMap map[string]json.RawMessage
			if err := json.Unmarshal([]byte(raw), &rawMap); err == nil {
				if _, ok := rawMap["exposeApi"]; !ok {
					settings.ExposeAPI = strings.TrimSpace(settings.CustomDomain) != ""
				}
				if _, ok := rawMap["exposeUi"]; !ok {
					settings.ExposeUI = strings.TrimSpace(settings.UIDomain) != ""
					if !settings.ExposeAPI && !settings.ExposeUI && strings.TrimSpace(settings.CustomDomain) != "" {
						settings.ExposeAPI = true
						settings.ExposeUI = strings.TrimSpace(settings.UIDomain) != ""
					}
				}
			}
			state.PublicAccess = settings
		}
	}
	if raw := s.setting("endpointStreamEnabled"); raw != "" {
		var overrides map[string]bool
		if err := json.Unmarshal([]byte(raw), &overrides); err == nil && len(overrides) > 0 {
			// Apply onto default endpoints so NewRouter's mergeDefaultEndpoints
			// preserves the persisted streamEnabled flags.
			for index := range state.Endpoints {
				if enabled, ok := overrides[state.Endpoints[index].ID]; ok {
					state.Endpoints[index].StreamEnabled = enabled
				}
			}
		}
	}
	state.LogLevel = strings.TrimSpace(s.setting("logLevel"))
	if raw := strings.TrimSpace(s.setting("requestLogRetentionDays")); raw != "" {
		if days, err := strconv.Atoi(raw); err == nil && days > 0 {
			state.RequestLogRetentionDays = days
		}
	}
	if state.RequestLogRetentionDays <= 0 {
		state.RequestLogRetentionDays = 7
	}
	// 默认 false（成功请求不记正文）：老库没有这个键时也走默认，不需要迁移。
	if raw := strings.TrimSpace(s.setting("log2xxBodies")); raw != "" {
		state.Log2xxBodies = raw == "1" || strings.EqualFold(raw, "true")
	}
	// 用量统计攒批阈值（0 = 用默认值，由 monitor 侧钳制）。
	if raw := strings.TrimSpace(s.setting("usageBatchMaxSize")); raw != "" {
		if size, err := strconv.Atoi(raw); err == nil && size > 0 {
			state.UsageBatchMaxSize = size
		}
	}
	if raw := strings.TrimSpace(s.setting("usageBatchMaxWaitSeconds")); raw != "" {
		if seconds, err := strconv.Atoi(raw); err == nil && seconds > 0 {
			state.UsageBatchMaxWaitSeconds = seconds
		}
	}
	if raw := strings.TrimSpace(s.setting("webExposed")); raw != "" {
		state.WebExposed = raw == "1" || strings.EqualFold(raw, "true")
	}
	if raw := strings.TrimSpace(s.setting("hostMetricsDisabled")); raw != "" {
		state.HostMetricsDisabled = raw == "1" || strings.EqualFold(raw, "true")
	}
	if raw := strings.TrimSpace(s.setting("preventSleep")); raw != "" {
		state.PreventSleep = raw == "1" || strings.EqualFold(raw, "true")
	}
	if raw := s.setting("backgroundAuto"); raw != "" {
		var cfg domain.BackgroundAutoSettings
		if err := json.Unmarshal([]byte(raw), &cfg); err == nil {
			state.BackgroundAuto = cfg
		}
	}
	if raw := s.setting("desktopWidgetV1"); raw != "" {
		var cfg domain.DesktopWidgetSettings
		if err := json.Unmarshal([]byte(raw), &cfg); err == nil {
			state.DesktopWidget = domain.NormalizeDesktopWidgetSettings(cfg)
		}
	} else {
		state.DesktopWidget = domain.DefaultDesktopWidgetSettings()
	}
	if raw := s.setting("providerRequestAdapters"); raw != "" {
		var adapters map[string]*domain.RequestAdapter
		if err := json.Unmarshal([]byte(raw), &adapters); err == nil {
			for index := range state.Providers {
				if adapter, ok := adapters[state.Providers[index].ID]; ok {
					state.Providers[index].RequestAdapter = adapter
				}
			}
		}
	}
	// 链路授权快照（见 domain.PeerUpstreamGrants）。和 adapter 一样按 provider id
	// 存在 settings 里，而不是给 providers 表加一列：它是一小块只读的展示状态，
	// 结构以后可能还得带上游的名字/额度，不值得每改一次就迁移一次表结构。
	if raw := s.setting("providerScripts"); raw != "" {
		var scripts map[string]*domain.ProviderScript
		if err := json.Unmarshal([]byte(raw), &scripts); err == nil {
			for index := range state.Providers {
				if script, ok := scripts[state.Providers[index].ID]; ok {
					state.Providers[index].ProviderScript = script
				}
			}
		}
	}
	if raw := s.setting("providerCustomTypes"); raw != "" {
		var customTypes map[string]string
		if err := json.Unmarshal([]byte(raw), &customTypes); err == nil {
			for index := range state.Providers {
				if customID := strings.TrimSpace(customTypes[state.Providers[index].ID]); customID != "" {
					state.Providers[index].CustomProviderID = customID
				}
			}
		}
	}
	if raw := s.setting("peerUpstreamGrants"); raw != "" {
		var grants map[string]*domain.PeerUpstreamGrants
		if err := json.Unmarshal([]byte(raw), &grants); err == nil {
			for index := range state.Providers {
				if grant, ok := grants[state.Providers[index].ID]; ok {
					state.Providers[index].PeerGrants = grant
				}
			}
		}
	}
	// Provider 分组是纯管理员侧元数据，不参与任何权限判定。和请求适配器一样
	// 存在 settings 里，避免为一张很小的分类表升级 providers 主表结构。
	if raw := s.setting("providerGroups"); raw != "" {
		var groups []domain.ProviderGroup
		if err := json.Unmarshal([]byte(raw), &groups); err == nil {
			state.ProviderGroups = normalizeProviderGroups(groups)
		}
	}
	if state.ProviderGroups == nil {
		state.ProviderGroups = []domain.ProviderGroup{}
	}
	// 自定义 Provider 类型是 Provider 实例之上的可复用模板；存成 settings JSON，
	// 避免为一个很小的管理表反复迁移 providers 主表。
	if raw := s.setting("customProviders"); raw != "" {
		var customProviders []domain.CustomProvider
		if err := json.Unmarshal([]byte(raw), &customProviders); err == nil {
			state.CustomProviders = customProviders
		}
	}
	if state.CustomProviders == nil {
		state.CustomProviders = []domain.CustomProvider{}
	}
	validGroups := make(map[string]bool, len(state.ProviderGroups))
	for _, group := range state.ProviderGroups {
		validGroups[group.ID] = true
	}
	if raw := s.setting("providerGroupAssignments"); raw != "" {
		var assignments map[string]string
		if err := json.Unmarshal([]byte(raw), &assignments); err == nil {
			for index := range state.Providers {
				groupID := strings.TrimSpace(assignments[state.Providers[index].ID])
				// 删除分组后残留的 assignment 视为未分组，避免界面出现幽灵分组。
				if groupID != "" && validGroups[groupID] {
					state.Providers[index].GroupID = groupID
				}
			}
		}
	}
	return state, nil
}

// normalizeProviderGroups 清洗 settings 中读出的分组：去掉空 ID/空名称，
// 按 Case-insensitive 去重，并按保存顺序重新编号，保证历史脏数据不会破坏 UI。
func normalizeProviderGroups(groups []domain.ProviderGroup) []domain.ProviderGroup {
	out := make([]domain.ProviderGroup, 0, len(groups))
	seenIDs := map[string]bool{}
	seenNames := map[string]bool{}
	for _, group := range groups {
		group.ID = strings.TrimSpace(group.ID)
		group.Name = strings.TrimSpace(group.Name)
		if group.ID == "" || group.Name == "" || seenIDs[group.ID] || seenNames[strings.ToLower(group.Name)] {
			continue
		}
		seenIDs[group.ID] = true
		seenNames[strings.ToLower(group.Name)] = true
		group.Position = len(out)
		out = append(out, group)
	}
	return out
}

func (s *Store) Save(state domain.GatewayState) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`DELETE FROM providers`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM models`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM routes`); err != nil {
		return err
	}
	for pIndex, provider := range state.Providers {
		var accessToken, refreshToken, expiresAt, scope, accountLabel string
		var userID, authDomain string
		var authJSON string
		switch provider.AuthType {
		case domain.AuthTypeClaudeOAuth:
			if provider.ClaudeOAuth != nil {
				accessToken = provider.ClaudeOAuth.AccessToken
				refreshToken = provider.ClaudeOAuth.RefreshToken
				expiresAt = provider.ClaudeOAuth.ExpiresAt
				scope = provider.ClaudeOAuth.Scope
				accountLabel = provider.ClaudeOAuth.AccountLabel
			}
		case domain.AuthTypeCursorOAuth:
			if provider.CursorOAuth != nil {
				accessToken = provider.CursorOAuth.AccessToken
				refreshToken = provider.CursorOAuth.RefreshToken
				expiresAt = provider.CursorOAuth.ExpiresAt
				accountLabel = provider.CursorOAuth.AccountLabel
			}
		case domain.AuthTypeChatGPTOAuth:
			if provider.ChatGPTOAuth != nil {
				accessToken = provider.ChatGPTOAuth.AccessToken
				refreshToken = provider.ChatGPTOAuth.RefreshToken
				expiresAt = provider.ChatGPTOAuth.ExpiresAt
				scope = provider.ChatGPTOAuth.ChatGPTAccountID
				accountLabel = provider.ChatGPTOAuth.AccountLabel
			}
		case domain.AuthTypeQoderPAT, domain.AuthTypeQoderCN:
			if provider.QoderPAT != nil {
				accessToken = provider.QoderPAT.AccessToken
				refreshToken = provider.QoderPAT.RefreshToken
				expiresAt = provider.QoderPAT.ExpiresAt
				accountLabel = provider.QoderPAT.AccountLabel
				userID = provider.QoderPAT.UID
				if provider.QoderPAT.Disconnected {
					scope = domain.QoderDisconnectedScopeMarker
				}
				// The browser sign-in's account identity, machine id and model
				// listing have no column of their own, so the whole credential
				// rides in oauth_json, which is authoritative on load.
				authJSON = marshalProviderCredential(provider.QoderPAT)
			}
		case domain.AuthTypeWorkBuddy, domain.AuthTypeWorkBuddyAI:
			if provider.WorkBuddy != nil {
				accessToken = provider.WorkBuddy.AccessToken
				refreshToken = provider.WorkBuddy.RefreshToken
				expiresAt = provider.WorkBuddy.ExpiresAt
				accountLabel = provider.WorkBuddy.AccountLabel
				userID = provider.WorkBuddy.UserID
				authDomain = provider.WorkBuddy.Domain
				// SignInAt has no column of its own; it rides in oauth_json, which
				// is authoritative on load. Without it a credential that signed in
				// with no expiry can never be aged after a restart, so it is never
				// refreshed before the vendor refuses it.
				authJSON = marshalProviderCredential(provider.WorkBuddy)
			}
		case domain.AuthTypeZCode:
			if provider.ZCode != nil {
				// The minted key is what a request is signed with, so it takes
				// the access-token column too; the rest of the credential —
				// which project it was minted from, what plan it bills on —
				// rides in oauth_json, which is authoritative on load.
				accessToken = provider.ZCode.APIKey
				refreshToken = provider.ZCode.BizToken
				expiresAt = provider.ZCode.ExpiresAt
				accountLabel = provider.ZCode.AccountLabel
				authJSON = marshalProviderCredential(provider.ZCode)
			}
		case domain.AuthTypeTraeCN, domain.AuthTypeTraeGlobal:
			if provider.Trae != nil {
				accessToken = provider.Trae.AccessToken
				refreshToken = provider.Trae.RefreshToken
				expiresAt = provider.Trae.ExpiresAt
				accountLabel = provider.Trae.AccountLabel
				authJSON = marshalProviderCredential(provider.Trae)
			}
		case domain.AuthTypePeer:
			// 对端 bearer 在 api_key_source；续签凭据走通用 oauth_refresh_token
			// 列，既不改表结构，也不会进入任何前端可见的 Provider 字段。
			refreshToken = provider.PeerRefreshToken
		}
		disabled := 0
		if provider.Disabled {
			disabled = 1
		}
		rtkCompress := 0
		if provider.RTKCompress {
			rtkCompress = 1
		}
		responsesToolSchemaPatch := 0
		if provider.ResponsesToolSchemaPatch {
			responsesToolSchemaPatch = 1
		}
		protocolEndpointsJSON := encodeProviderProtocolEndpoints(provider.ProtocolEndpoints)
		checkinEnabled := 0
		if provider.CheckinEnabled {
			checkinEnabled = 1
		}
		selfRegTokenHash, selfRegTokenPreview, selfRegCreatedAt, selfRegLastSeenAt := "", "", "", ""
		if provider.SelfRegistration != nil {
			selfRegTokenHash = provider.SelfRegistration.TokenHash
			selfRegTokenPreview = provider.SelfRegistration.TokenPreview
			selfRegCreatedAt = provider.SelfRegistration.CreatedAt
			selfRegLastSeenAt = provider.SelfRegistration.LastSeenAt
		}
		deleted := 0
		if provider.Deleted {
			deleted = 1
		}
		if _, err := tx.Exec(`INSERT INTO providers
			(id, name, protocol, base_url, api_key_source, default_model, default_thinking_depth, health_status, auth_header, extra_endpoint, position,
			 auth_type, oauth_access_token, oauth_refresh_token, oauth_expires_at, oauth_scope, oauth_account_label, owner_user_id, disabled, rtk_compress,
			 responses_tool_schema_patch, checkin_enabled, first_packet_timeout_sec, max_concurrent_requests, queue_wait_seconds, requests_per_minute, lane_group,
			 protocol_support, protocol_endpoints, protocol_probed_at,
			 self_reg_token_hash, self_reg_token_preview, self_reg_created_at, self_reg_last_seen_at, deleted, deleted_at,
			 coding_plan_provider, team_organization_id, team_project_id, oauth_user_id, oauth_domain, oauth_json)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			provider.ID, provider.Name, string(provider.Protocol), provider.BaseURL, provider.APIKeySource,
			provider.DefaultModel, provider.DefaultThinkingDepth, provider.HealthStatus, provider.AuthHeader,
			provider.ExtraEndpoint, pIndex,
			provider.AuthType, accessToken, refreshToken, expiresAt, scope, accountLabel, provider.OwnerUserID, disabled, rtkCompress,
			responsesToolSchemaPatch, checkinEnabled, provider.FirstPacketTimeoutSec, provider.MaxConcurrentRequests, provider.QueueWaitSeconds, provider.RequestsPerMinute,
			provider.LaneGroup, encodeProviderIDList(provider.ProtocolSupport), protocolEndpointsJSON, strings.TrimSpace(provider.ProtocolProbedAt),
			selfRegTokenHash, selfRegTokenPreview, selfRegCreatedAt, selfRegLastSeenAt, deleted, provider.DeletedAt,
			provider.CodingPlanProvider, provider.TeamOrganizationID, provider.TeamProjectID, userID, authDomain, authJSON); err != nil {
			return err
		}
		for mIndex, model := range provider.Models {
			inMenu := 0
			if model.InMenu {
				inMenu = 1
			}
			modelFree := 0
			if model.Free {
				modelFree = 1
			}
			if _, err := tx.Exec(`INSERT INTO models
				(provider_id, id, protocol, context_length, in_menu, position, display_name, free, rate, rate_was, context_override, max_output_tokens, max_output_tokens_override)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				provider.ID, model.ID, string(model.Protocol), model.ContextLength, inMenu, mIndex, model.Name,
				modelFree, model.Rate, model.RateWas, model.ContextOverride, model.MaxOutputTokens, model.MaxOutputTokensOverride); err != nil {
				return err
			}
		}
	}
	for index, route := range state.Routes {
		enabled := 0
		if route.Enabled {
			enabled = 1
		}
		if _, err := tx.Exec(`INSERT INTO routes
			(id, name, output_endpoint_id, provider_id, output_protocol, enabled, position)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			route.ID, route.Name, route.OutputEndpointID, route.ProviderID, string(route.OutputProtocol),
			enabled, index); err != nil {
			return err
		}
	}

	publicAccess := state.PublicAccess
	publicAccess.Tunnel = nil
	publicRaw, err := json.Marshal(publicAccess)
	if err != nil {
		return err
	}
	if err := setSetting(tx, "publicAccess", string(publicRaw)); err != nil {
		return err
	}
	// Persist per-endpoint streamEnabled flags (fixed endpoint list itself is code-defined).
	streamOverrides := make(map[string]bool, len(state.Endpoints))
	for _, endpoint := range state.Endpoints {
		streamOverrides[endpoint.ID] = endpoint.StreamEnabled
	}
	streamRaw, err := json.Marshal(streamOverrides)
	if err != nil {
		return err
	}
	if err := setSetting(tx, "endpointStreamEnabled", string(streamRaw)); err != nil {
		return err
	}
	if err := setSetting(tx, "logLevel", strings.TrimSpace(state.LogLevel)); err != nil {
		return err
	}
	retentionDays := state.RequestLogRetentionDays
	if retentionDays <= 0 {
		retentionDays = 7
	}
	if err := setSetting(tx, "requestLogRetentionDays", strconv.Itoa(retentionDays)); err != nil {
		return err
	}
	log2xxBodiesValue := "false"
	if state.Log2xxBodies {
		log2xxBodiesValue = "true"
	}
	if err := setSetting(tx, "log2xxBodies", log2xxBodiesValue); err != nil {
		return err
	}
	if err := setSetting(tx, "usageBatchMaxSize", strconv.Itoa(state.UsageBatchMaxSize)); err != nil {
		return err
	}
	if err := setSetting(tx, "usageBatchMaxWaitSeconds", strconv.Itoa(state.UsageBatchMaxWaitSeconds)); err != nil {
		return err
	}
	webExposedValue := "false"
	if state.WebExposed {
		webExposedValue = "true"
	}
	if err := setSetting(tx, "webExposed", webExposedValue); err != nil {
		return err
	}
	hostMetricsDisabledValue := "false"
	if state.HostMetricsDisabled {
		hostMetricsDisabledValue = "true"
	}
	if err := setSetting(tx, "hostMetricsDisabled", hostMetricsDisabledValue); err != nil {
		return err
	}
	preventSleepValue := "false"
	if state.PreventSleep {
		preventSleepValue = "true"
	}
	if err := setSetting(tx, "preventSleep", preventSleepValue); err != nil {
		return err
	}
	backgroundAutoJSON, err := json.Marshal(state.BackgroundAuto)
	if err != nil {
		return err
	}
	if err := setSetting(tx, "backgroundAuto", string(backgroundAutoJSON)); err != nil {
		return err
	}
	desktopWidgetJSON, err := json.Marshal(domain.NormalizeDesktopWidgetSettings(state.DesktopWidget))
	if err != nil {
		return err
	}
	if err := setSetting(tx, "desktopWidgetV1", string(desktopWidgetJSON)); err != nil {
		return err
	}
	adapters := make(map[string]*domain.RequestAdapter, len(state.Providers))
	for _, provider := range state.Providers {
		if provider.RequestAdapter != nil {
			adapters[provider.ID] = provider.RequestAdapter
		}
	}
	adapterRaw, err := json.Marshal(adapters)
	if err != nil {
		return err
	}
	if err := setSetting(tx, "providerRequestAdapters", string(adapterRaw)); err != nil {
		return err
	}
	scripts := make(map[string]*domain.ProviderScript, len(state.Providers))
	for _, provider := range state.Providers {
		if provider.ProviderScript != nil {
			scripts[provider.ID] = provider.ProviderScript
		}
	}
	scriptRaw, err := json.Marshal(scripts)
	if err != nil {
		return err
	}
	if err := setSetting(tx, "providerScripts", string(scriptRaw)); err != nil {
		return err
	}
	customTypes := make(map[string]string, len(state.Providers))
	for _, provider := range state.Providers {
		if customID := strings.TrimSpace(provider.CustomProviderID); customID != "" {
			customTypes[provider.ID] = customID
		}
	}
	customTypesRaw, err := json.Marshal(customTypes)
	if err != nil {
		return err
	}
	if err := setSetting(tx, "providerCustomTypes", string(customTypesRaw)); err != nil {
		return err
	}
	customProvidersRaw, err := json.Marshal(state.CustomProviders)
	if err != nil {
		return err
	}
	if err := setSetting(tx, "customProviders", string(customProvidersRaw)); err != nil {
		return err
	}
	grants := make(map[string]*domain.PeerUpstreamGrants, len(state.Providers))
	for _, provider := range state.Providers {
		if provider.PeerGrants != nil {
			grants[provider.ID] = provider.PeerGrants
		}
	}
	grantsRaw, err := json.Marshal(grants)
	if err != nil {
		return err
	}
	if err := setSetting(tx, "peerUpstreamGrants", string(grantsRaw)); err != nil {
		return err
	}
	groupsRaw, err := json.Marshal(state.ProviderGroups)
	if err != nil {
		return err
	}
	if err := setSetting(tx, "providerGroups", string(groupsRaw)); err != nil {
		return err
	}
	assignments := make(map[string]string, len(state.Providers))
	for _, provider := range state.Providers {
		if groupID := strings.TrimSpace(provider.GroupID); groupID != "" {
			assignments[provider.ID] = groupID
		}
	}
	assignmentsRaw, err := json.Marshal(assignments)
	if err != nil {
		return err
	}
	if err := setSetting(tx, "providerGroupAssignments", string(assignmentsRaw)); err != nil {
		return err
	}
	if err := pruneCheckins(tx); err != nil {
		return err
	}
	if err := pruneModelPrices(tx, state.Providers); err != nil {
		return err
	}
	if err := s.markInitialized(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) loadProviders() ([]domain.Provider, error) {
	rows, err := s.reader().Query(`SELECT id, name, protocol, base_url, api_key_source, default_model, default_thinking_depth, health_status, auth_header, extra_endpoint,
		auth_type, oauth_access_token, oauth_refresh_token, oauth_expires_at, oauth_scope, oauth_account_label, owner_user_id, disabled, rtk_compress,
		responses_tool_schema_patch, checkin_enabled, first_packet_timeout_sec, max_concurrent_requests, queue_wait_seconds, requests_per_minute, lane_group,
		protocol_support, protocol_endpoints, protocol_probed_at,
		self_reg_token_hash, self_reg_token_preview, self_reg_created_at, self_reg_last_seen_at, deleted, deleted_at,
		coding_plan_provider, team_organization_id, team_project_id, oauth_user_id, oauth_domain, oauth_json
		FROM providers ORDER BY position, id`)
	if err != nil {
		return nil, err
	}
	providers := []domain.Provider{}
	for rows.Next() {
		var p domain.Provider
		var protocol string
		var accessToken, refreshToken, expiresAt, scope, accountLabel string
		var userID, authDomain string
		var disabled, rtkCompress, responsesToolSchemaPatch, checkinEnabled int
		var selfRegTokenHash, selfRegTokenPreview, selfRegCreatedAt, selfRegLastSeenAt string
		var deleted int
		var deletedAt string
		var codingPlanProvider, teamOrganizationID, teamProjectID string
		var authJSON string
		var protocolSupport, protocolEndpoints, protocolProbedAt string
		if err := rows.Scan(&p.ID, &p.Name, &protocol, &p.BaseURL, &p.APIKeySource, &p.DefaultModel, &p.DefaultThinkingDepth, &p.HealthStatus, &p.AuthHeader, &p.ExtraEndpoint,
			&p.AuthType, &accessToken, &refreshToken, &expiresAt, &scope, &accountLabel, &p.OwnerUserID, &disabled, &rtkCompress,
			&responsesToolSchemaPatch, &checkinEnabled, &p.FirstPacketTimeoutSec, &p.MaxConcurrentRequests, &p.QueueWaitSeconds, &p.RequestsPerMinute, &p.LaneGroup,
			&protocolSupport, &protocolEndpoints, &protocolProbedAt,
			&selfRegTokenHash, &selfRegTokenPreview, &selfRegCreatedAt, &selfRegLastSeenAt, &deleted, &deletedAt,
			&codingPlanProvider, &teamOrganizationID, &teamProjectID, &userID, &authDomain, &authJSON); err != nil {
			_ = rows.Close()
			return nil, err
		}
		p.Protocol = domain.Protocol(protocol)
		p.ProtocolSupport = decodeProviderIDList(protocolSupport)
		p.ProtocolEndpoints = decodeProviderProtocolEndpoints(protocolEndpoints)
		p.ProtocolProbedAt = strings.TrimSpace(protocolProbedAt)
		p.Disabled = disabled != 0
		p.RTKCompress = rtkCompress != 0
		p.ResponsesToolSchemaPatch = responsesToolSchemaPatch != 0
		p.CheckinEnabled = checkinEnabled != 0
		p.Deleted = deleted != 0
		p.DeletedAt = deletedAt
		p.CodingPlanProvider = codingPlanProvider
		p.TeamOrganizationID = teamOrganizationID
		p.TeamProjectID = teamProjectID
		if selfRegTokenHash != "" {
			p.SelfRegistration = &domain.ProviderSelfRegistration{
				TokenHash:    selfRegTokenHash,
				TokenPreview: selfRegTokenPreview,
				CreatedAt:    selfRegCreatedAt,
				LastSeenAt:   selfRegLastSeenAt,
			}
		}
		switch p.AuthType {
		case domain.AuthTypeClaudeOAuth:
			if accessToken != "" || refreshToken != "" {
				p.ClaudeOAuth = &domain.ClaudeOAuthCredential{
					AccessToken:  accessToken,
					RefreshToken: refreshToken,
					ExpiresAt:    expiresAt,
					Scope:        scope,
					AccountLabel: accountLabel,
				}
			}
		case domain.AuthTypeCursorOAuth:
			if accessToken != "" || refreshToken != "" {
				p.CursorOAuth = &domain.CursorOAuthCredential{
					AccessToken:  accessToken,
					RefreshToken: refreshToken,
					ExpiresAt:    expiresAt,
					AccountLabel: accountLabel,
				}
			}
		case domain.AuthTypeChatGPTOAuth:
			if accessToken != "" || refreshToken != "" {
				p.ChatGPTOAuth = &domain.ChatGPTOAuthCredential{
					AccessToken:      accessToken,
					RefreshToken:     refreshToken,
					ExpiresAt:        expiresAt,
					ChatGPTAccountID: scope,
					AccountLabel:     accountLabel,
				}
			}
		case domain.AuthTypeQoderPAT, domain.AuthTypeQoderCN:
			var credential domain.QoderCredential
			if unmarshalProviderCredential(authJSON, &credential) {
				p.QoderPAT = &credential
			} else if accessToken != "" || refreshToken != "" {
				// A row written before the browser sign-in existed holds only
				// the columns; the pasted token sits in the refresh-token one.
				p.QoderPAT = &domain.QoderCredential{
					AccessToken:  accessToken,
					RefreshToken: refreshToken,
					ExpiresAt:    expiresAt,
					AccountLabel: accountLabel,
					Disconnected: scope == domain.QoderDisconnectedScopeMarker,
				}
			}
		case domain.AuthTypeWorkBuddy, domain.AuthTypeWorkBuddyAI:
			var credential domain.WorkBuddyCredential
			if unmarshalProviderCredential(authJSON, &credential) && (credential.AccessToken != "" || credential.RefreshToken != "") {
				p.WorkBuddy = &credential
			} else if accessToken != "" || refreshToken != "" {
				// A row written before SignInAt was stored holds only the columns,
				// so it loads with no sign-in time and is refreshed on the 401
				// path until the next sign-in or refresh writes the JSON.
				p.WorkBuddy = &domain.WorkBuddyCredential{
					AccessToken:  accessToken,
					RefreshToken: refreshToken,
					ExpiresAt:    expiresAt,
					AccountLabel: accountLabel,
					UserID:       userID,
					Domain:       authDomain,
				}
			}
		case domain.AuthTypeZCode:
			var credential domain.ZCodeCredential
			if unmarshalProviderCredential(authJSON, &credential) {
				p.ZCode = &credential
			}
		case domain.AuthTypeTraeCN, domain.AuthTypeTraeGlobal:
			var credential domain.TraeCredential
			if unmarshalProviderCredential(authJSON, &credential) {
				p.Trae = &credential
			}
		case domain.AuthTypePeer:
			p.PeerRefreshToken = refreshToken
		default:
			if accessToken != "" || refreshToken != "" {
				p.ClaudeOAuth = &domain.ClaudeOAuthCredential{
					AccessToken:  accessToken,
					RefreshToken: refreshToken,
					ExpiresAt:    expiresAt,
					Scope:        scope,
					AccountLabel: accountLabel,
				}
			}
		}
		providers = append(providers, p)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for index := range providers {
		models, err := s.loadModels(providers[index].ID)
		if err != nil {
			return nil, err
		}
		providers[index].Models = models
	}
	return providers, nil
}

func (s *Store) loadModels(providerID string) ([]domain.Model, error) {
	rows, err := s.reader().Query(`SELECT id, protocol, context_length, in_menu, display_name, free, rate, rate_was, context_override, max_output_tokens, max_output_tokens_override FROM models WHERE provider_id = ? ORDER BY position, id`, providerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	models := []domain.Model{}
	for rows.Next() {
		var m domain.Model
		var protocol string
		var inMenu int
		var free int
		if err := rows.Scan(&m.ID, &protocol, &m.ContextLength, &inMenu, &m.Name, &free, &m.Rate, &m.RateWas, &m.ContextOverride, &m.MaxOutputTokens, &m.MaxOutputTokensOverride); err != nil {
			return nil, err
		}
		m.Free = free != 0
		m.ProviderID = providerID
		m.Protocol = domain.Protocol(protocol)
		m.InMenu = inMenu != 0
		models = append(models, m)
	}
	return models, rows.Err()
}

func (s *Store) loadRoutes() ([]domain.Route, error) {
	// 旧数据库里可能还留着 routes.mode 列；新代码不再读取它。
	rows, err := s.reader().Query(`SELECT id, name, output_endpoint_id, provider_id, output_protocol, enabled FROM routes ORDER BY position, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	routes := []domain.Route{}
	for rows.Next() {
		var route domain.Route
		var protocol string
		var enabled int
		if err := rows.Scan(&route.ID, &route.Name, &route.OutputEndpointID, &route.ProviderID, &protocol, &enabled); err != nil {
			return nil, err
		}
		route.OutputProtocol = domain.Protocol(protocol)
		route.Enabled = enabled != 0
		routes = append(routes, route)
	}
	return routes, rows.Err()
}

func encodeModelAliases(aliases map[string]string) string {
	if len(aliases) == 0 {
		return ""
	}
	raw, err := json.Marshal(aliases)
	if err != nil {
		return ""
	}
	return string(raw)
}

func decodeModelAliases(raw string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var aliases map[string]string
	if err := json.Unmarshal([]byte(raw), &aliases); err != nil {
		return nil
	}
	if len(aliases) == 0 {
		return nil
	}
	return aliases
}

func encodeProviderIDList(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return ""
	}
	return string(raw)
}

func decodeProviderIDList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var ids []string
	if err := json.Unmarshal([]byte(raw), &ids); err != nil {
		return nil
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id != "" {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func encodeStringList(values []string) string {
	if len(values) == 0 {
		return ""
	}
	raw, err := json.Marshal(values)
	if err != nil {
		return ""
	}
	return string(raw)
}

// decodeStringList preserves empty slots: FallbackModels is positional and an
// empty slot means "inherit the request model / provider default", which must
// not shift the model configured for a later row.
func decodeStringList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var values []string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil
	}
	if len(values) == 0 {
		return nil
	}
	for i := range values {
		values[i] = strings.TrimSpace(values[i])
	}
	return values
}

func encodeFallbackModelOverrides(overrides map[string]string) string {
	if len(overrides) == 0 {
		return ""
	}
	raw, err := json.Marshal(overrides)
	if err != nil {
		return ""
	}
	return string(raw)
}

func decodeFallbackModelOverrides(raw string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var overrides map[string]string
	if err := json.Unmarshal([]byte(raw), &overrides); err != nil {
		return nil
	}
	if len(overrides) == 0 {
		return nil
	}
	out := make(map[string]string, len(overrides))
	for id, model := range overrides {
		id = strings.TrimSpace(id)
		model = strings.TrimSpace(model)
		if id == "" || model == "" {
			continue
		}
		out[id] = model
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func encodeKeyProfiles(profiles []domain.KeyProfile) string {
	if len(profiles) == 0 {
		return ""
	}
	raw, err := json.Marshal(profiles)
	if err != nil {
		return ""
	}
	return string(raw)
}

func decodeKeyProfiles(raw string) []domain.KeyProfile {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var profiles []domain.KeyProfile
	if err := json.Unmarshal([]byte(raw), &profiles); err != nil {
		return nil
	}
	if len(profiles) == 0 {
		return nil
	}
	return profiles
}

func (s *Store) loadAPIKeys() ([]domain.APIKey, error) {
	rows, err := s.reader().Query(`SELECT id, name, key, route_id, model_override, model_aliases, thinking_depth_override, max_output_tokens, first_packet_timeout_sec, same_provider_retries, quota_window, quota_tokens, quota_cost_micros, stream_enabled, codex_keep_official_login, fallback_provider_ids, fallback_models, fallback_model_overrides, active_provider_id, owner_user_id, profiles, active_profile_id, schedule_mode, session_affinity_disabled, enabled, created_at, last_used_at
		FROM api_keys ORDER BY position, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := []domain.APIKey{}
	for rows.Next() {
		var k domain.APIKey
		var enabled int
		var streamEnabled int
		var codexKeepOfficialLogin int
		var modelAliases string
		var fallbackProviderIDs string
		var fallbackModels string
		var fallbackModelOverrides string
		var profiles string
		var sessionAffinityDisabled int
		if err := rows.Scan(&k.ID, &k.Name, &k.Key, &k.RouteID, &k.ModelOverride, &modelAliases, &k.ThinkingDepthOverride, &k.MaxOutputTokens, &k.FirstPacketTimeoutSec, &k.SameProviderRetries, &k.QuotaWindow, &k.QuotaTokens, &k.QuotaCostMicros, &streamEnabled, &codexKeepOfficialLogin, &fallbackProviderIDs, &fallbackModels, &fallbackModelOverrides, &k.ActiveProviderID, &k.OwnerUserID, &profiles, &k.ActiveProfileID, &k.ScheduleMode, &sessionAffinityDisabled, &enabled, &k.CreatedAt, &k.LastUsedAt); err != nil {
			return nil, err
		}
		k.Enabled = enabled != 0
		k.StreamEnabled = streamEnabled != 0
		k.CodexKeepOfficialLogin = codexKeepOfficialLogin != 0
		k.ModelAliases = decodeModelAliases(modelAliases)
		k.FallbackProviderIDs = decodeProviderIDList(fallbackProviderIDs)
		k.FallbackModels = decodeStringList(fallbackModels)
		k.FallbackModelOverrides = decodeFallbackModelOverrides(fallbackModelOverrides)
		k.ActiveProviderID = strings.TrimSpace(k.ActiveProviderID)
		k.OwnerUserID = strings.TrimSpace(k.OwnerUserID)
		k.Profiles = decodeKeyProfiles(profiles)
		k.ActiveProfileID = strings.TrimSpace(k.ActiveProfileID)
		k.ScheduleMode = strings.TrimSpace(k.ScheduleMode)
		k.SessionAffinityDisabled = sessionAffinityDisabled != 0
		k.QuotaWindow = strings.TrimSpace(k.QuotaWindow)
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

// APIKeys returns the persisted API keys directly from the database.
func (s *Store) APIKeys() ([]domain.APIKey, error) {
	return s.loadAPIKeys()
}

func (s *Store) CreateAPIKey(key domain.APIKey) error {
	var maxPosition sql.NullInt64
	if err := s.db.QueryRow(`SELECT MAX(position) FROM api_keys`).Scan(&maxPosition); err != nil {
		return err
	}
	position := int64(0)
	if maxPosition.Valid {
		position = maxPosition.Int64 + 1
	}
	enabled := 0
	if key.Enabled {
		enabled = 1
	}
	streamEnabled := 0
	if key.StreamEnabled {
		streamEnabled = 1
	}
	codexKeepOfficialLogin := 0
	if key.CodexKeepOfficialLogin {
		codexKeepOfficialLogin = 1
	}
	_, err := s.db.Exec(`INSERT INTO api_keys
		(id, name, key, route_id, model_override, model_aliases, thinking_depth_override, max_output_tokens, first_packet_timeout_sec, same_provider_retries, quota_window, quota_tokens, quota_cost_micros, stream_enabled, codex_keep_official_login, fallback_provider_ids, fallback_models, fallback_model_overrides, active_provider_id, owner_user_id, profiles, active_profile_id, schedule_mode, session_affinity_disabled, enabled, created_at, last_used_at, position)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		key.ID, key.Name, key.Key, key.RouteID, key.ModelOverride, encodeModelAliases(key.ModelAliases), key.ThinkingDepthOverride, key.MaxOutputTokens, key.FirstPacketTimeoutSec, key.SameProviderRetries, strings.TrimSpace(key.QuotaWindow), key.QuotaTokens, key.QuotaCostMicros, streamEnabled, codexKeepOfficialLogin, encodeProviderIDList(key.FallbackProviderIDs), encodeStringList(key.FallbackModels), encodeFallbackModelOverrides(key.FallbackModelOverrides), strings.TrimSpace(key.ActiveProviderID), strings.TrimSpace(key.OwnerUserID), encodeKeyProfiles(key.Profiles), strings.TrimSpace(key.ActiveProfileID), strings.TrimSpace(key.ScheduleMode), boolToInt(key.SessionAffinityDisabled), enabled, key.CreatedAt, key.LastUsedAt, position)
	return err
}

func (s *Store) UpdateAPIKey(key domain.APIKey) error {
	enabled := 0
	if key.Enabled {
		enabled = 1
	}
	streamEnabled := 0
	if key.StreamEnabled {
		streamEnabled = 1
	}
	codexKeepOfficialLogin := 0
	if key.CodexKeepOfficialLogin {
		codexKeepOfficialLogin = 1
	}
	_, err := s.db.Exec(`UPDATE api_keys
		SET name = ?, route_id = ?, model_override = ?, model_aliases = ?, thinking_depth_override = ?, max_output_tokens = ?, first_packet_timeout_sec = ?, same_provider_retries = ?, quota_window = ?, quota_tokens = ?, quota_cost_micros = ?, stream_enabled = ?, codex_keep_official_login = ?, fallback_provider_ids = ?, fallback_models = ?, fallback_model_overrides = ?, active_provider_id = ?, owner_user_id = ?, profiles = ?, active_profile_id = ?, schedule_mode = ?, session_affinity_disabled = ?, enabled = ?
		WHERE id = ?`,
		key.Name, key.RouteID, key.ModelOverride, encodeModelAliases(key.ModelAliases), key.ThinkingDepthOverride, key.MaxOutputTokens, key.FirstPacketTimeoutSec, key.SameProviderRetries, strings.TrimSpace(key.QuotaWindow), key.QuotaTokens, key.QuotaCostMicros, streamEnabled, codexKeepOfficialLogin, encodeProviderIDList(key.FallbackProviderIDs), encodeStringList(key.FallbackModels), encodeFallbackModelOverrides(key.FallbackModelOverrides), strings.TrimSpace(key.ActiveProviderID), strings.TrimSpace(key.OwnerUserID), encodeKeyProfiles(key.Profiles), strings.TrimSpace(key.ActiveProfileID), strings.TrimSpace(key.ScheduleMode), boolToInt(key.SessionAffinityDisabled), enabled, key.ID)
	return err
}

func (s *Store) DeleteAPIKey(id string) error {
	_, err := s.db.Exec(`DELETE FROM api_keys WHERE id = ?`, id)
	return err
}

func (s *Store) TouchAPIKey(id string, lastUsedAt string) error {
	_, err := s.db.Exec(`UPDATE api_keys SET last_used_at = ? WHERE id = ?`, lastUsedAt, id)
	return err
}

// marshalProviderCredential renders a subscription credential for the
// oauth_json column. A credential that cannot be encoded is stored as nothing
// rather than as a half-written row: the sign-in then simply has to be done
// again, instead of the gateway silently trusting a truncated session.
func encodeProviderProtocolEndpoints(endpoints map[string]string) string {
	clean := make(map[string]string, len(endpoints))
	for protocol, raw := range endpoints {
		if protocol = strings.TrimSpace(protocol); protocol == "" {
			continue
		}
		if raw = strings.TrimSpace(raw); raw != "" {
			clean[protocol] = raw
		}
	}
	if len(clean) == 0 {
		return ""
	}
	raw, err := json.Marshal(clean)
	if err != nil {
		return ""
	}
	return string(raw)
}

func decodeProviderProtocolEndpoints(raw string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var endpoints map[string]string
	if err := json.Unmarshal([]byte(raw), &endpoints); err != nil || len(endpoints) == 0 {
		return nil
	}
	out := make(map[string]string, len(endpoints))
	for protocol, value := range endpoints {
		if protocol = strings.TrimSpace(protocol); protocol != "" {
			if value = strings.TrimSpace(value); value != "" {
				out[protocol] = value
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func marshalProviderCredential(credential any) string {
	raw, err := json.Marshal(credential)
	if err != nil {
		return ""
	}
	return string(raw)
}

// unmarshalProviderCredential reads a credential back out of oauth_json,
// reporting whether the column held it.
func unmarshalProviderCredential(authJSON string, dst any) bool {
	if strings.TrimSpace(authJSON) == "" {
		return false
	}
	return json.Unmarshal([]byte(authJSON), dst) == nil
}

// UpdateProviderOAuth incrementally persists just the OAuth token columns for a
// single provider. This avoids the full-state rewrite (Save) that DELETEs and
// re-INSERTs every provider/model/route row on the single shared connection,
// which serialized behind and blocked request-hot-path DB writes on every
// token refresh.
func (s *Store) UpdateProviderOAuth(providerID, accessToken, refreshToken, expiresAt, scope, accountLabel, userID, authDomain, authJSON string) error {
	var err error
	for attempt := 0; attempt < 8; attempt++ {
		_, err = s.db.Exec(`UPDATE providers SET
			oauth_access_token = ?,
			oauth_refresh_token = ?,
			oauth_expires_at = ?,
			oauth_scope = ?,
			oauth_account_label = ?,
			oauth_user_id = ?,
			oauth_domain = ?,
			oauth_json = ?
			WHERE id = ?`,
			accessToken, refreshToken, expiresAt, scope, accountLabel, userID, authDomain, authJSON, providerID)
		if err == nil {
			return nil
		}
		// SQLITE_BUSY / "database is locked": retry briefly. Losing a refresh
		// persist leaves memory ahead of disk; a later restart then hits
		// invalid_grant with the stale refresh token.
		msg := err.Error()
		if !strings.Contains(msg, "database is locked") && !strings.Contains(msg, "SQLITE_BUSY") {
			return err
		}
		time.Sleep(time.Duration(20*(attempt+1)) * time.Millisecond)
	}
	return err
}

func (s *Store) setting(key string) string {
	var value string
	if err := s.reader().QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&value); err != nil {
		return ""
	}
	return value
}

// Setting returns a settings value (empty string when missing).
func (s *Store) Setting(key string) string {
	return s.setting(key)
}

// SetSetting upserts a settings key/value pair.
func (s *Store) SetSetting(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// HasSetting reports whether a settings key exists (even if the value is empty).
func (s *Store) HasSetting(key string) bool {
	var value string
	err := s.reader().QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&value)
	return err == nil
}

func setSetting(tx *sql.Tx, key, value string) error {
	_, err := tx.Exec(`INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// protocolFlowDirectionSettingKey 记录「协议流方向已订正」这件事，避免重复翻转。
const protocolFlowDirectionSettingKey = "protocol_flow_direction_v2"

// reverseLegacyProtocolFlow 把改版前写反的 protocol_flow 翻正。
//
// 2026-11-13 之前，日志里那一列写的是 "<上游> -> <客户端>"；之后改成了
// "<客户端> -> <上游>"，直通则只写一个协议名。方向变了，monitor 的
// OutputProtocolFromFlow 又按左侧取「输出协议」，所以旧行必须在数据上翻一次，
// 否则协议用量会算到相反的那条协议头上。
//
// 只动带箭头的行：直通行本来就只有协议名，翻转没意义。旧行全部出自当时那段
// 直通分支拼错的标签（都是 pass_through 却带着箭头），零 token 的失败请求占绝
// 大多数，翻错的代价很小；不翻则是长期的口径偏差。
//
// 用 settings 里的一次性标记保证幂等：迁移会在每次启动时跑，没有标记就会把
// 已经是新方向的行再翻回去。
func reverseLegacyProtocolFlow(tx *sql.Tx) error {
	var done string
	err := tx.QueryRow(`SELECT value FROM settings WHERE key = ?`, protocolFlowDirectionSettingKey).Scan(&done)
	if err == nil && strings.TrimSpace(done) == "done" {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	rows, err := tx.Query(`SELECT DISTINCT protocol_flow FROM request_logs WHERE protocol_flow LIKE '%->%'`)
	if err != nil {
		return err
	}
	flows := make([]string, 0, 16)
	for rows.Next() {
		var flow string
		if scanErr := rows.Scan(&flow); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		flows = append(flows, flow)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	for _, flow := range flows {
		left, right, ok := strings.Cut(flow, "->")
		if !ok {
			continue
		}
		reversed := strings.TrimSpace(right) + " -> " + strings.TrimSpace(left)
		if reversed == flow {
			continue
		}
		if _, err := tx.Exec(`UPDATE request_logs SET protocol_flow = ? WHERE protocol_flow = ?`, reversed, flow); err != nil {
			return err
		}
	}
	return setSetting(tx, protocolFlowDirectionSettingKey, "done")
}

// MigrateFromJSON performs the one-time import from a legacy config.json into
// the SQLite database when the database has not been initialized yet. The JSON
// file is left in place as a backup. It returns whether an import happened.
func (s *Store) MigrateFromJSON(jsonPath string, defaultState domain.GatewayState) (bool, error) {
	initialized, err := s.Initialized()
	if err != nil {
		return false, err
	}
	if initialized {
		return false, nil
	}
	if _, err := os.Stat(jsonPath); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	legacy := config.NewStore(jsonPath)
	state, err := legacy.Load(defaultState)
	if err != nil {
		return false, err
	}
	state.APIKeys = nil
	if err := s.Save(state); err != nil {
		return false, err
	}
	slog.Info("migrated legacy config into sqlite",
		"json", jsonPath,
		"providers", len(state.Providers),
		"routes", len(state.Routes),
		"models", len(state.Models))
	return true, nil
}

func nowRFC3339() string {
	return time.Now().UTC().Format(time.RFC3339)
}
