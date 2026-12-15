package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/sqlitedialect"
	"github.com/uptrace/bun/driver/sqliteshim"
	"github.com/uptrace/bun/extra/bunotel"
	"go.opentelemetry.io/otel/attribute"

	"github.com/mrksmt/deepseek-cursor-proxy/internal/models"
	"github.com/mrksmt/deepseek-cursor-proxy/internal/otel_ctx"
)

// Schema: every reasoning text is stored once, addressed by its SHA-256;
// lookup keys (scoped / portable, see the key derivation helpers below) point
// at it. One assistant message typically has 10-20 keys, so this avoids
// storing the same reasoning (and its message JSON) 10-20 times.
var schemaStatements = []string{
	`CREATE TABLE IF NOT EXISTS reasoning_texts (
		hash      TEXT PRIMARY KEY,
		reasoning TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS reasoning_keys (
		key        TEXT PRIMARY KEY,
		hash       TEXT NOT NULL,
		created_at INTEGER NOT NULL
	) WITHOUT ROWID`,
	`CREATE INDEX IF NOT EXISTS idx_reasoning_keys_created_at ON reasoning_keys(created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_reasoning_keys_hash ON reasoning_keys(hash)`,
}

// legacyTables are the pre-normalization single-table layouts, oldest first:
// "reasoning_cache" (Python version and pinned-name Go builds) and
// "reasoning_cache_entries" (Go builds that let bun pluralize the name).
// Their keys are derived exactly like the current ones, so rows are carried
// over instead of dropped: dropping them would make every open Cursor thread
// hit missing reasoning_content at once.
var legacyTables = []string{"reasoning_cache", "reasoning_cache_entries"}

const legacyMigrationPageSize = 2000

// ReasoningStore provides a SQLite-backed cache for reasoning_content.
//
// There is no write batching: each response is stored in one transaction
// covering all of its keys, which is what batching was for, without the
// shared buffer that let concurrent streams wipe each other's reasoning.
type ReasoningStore struct {
	db            *bun.DB
	maxAge        time.Duration
	maxRows       int
	putCount      atomic.Int64
	pruneInterval int64

	mu     sync.Mutex
	closed bool
}

// NewReasoningStore opens (creating or migrating as needed) the SQLite cache.
func NewReasoningStore(
	ctx context.Context,
	dbPath string,
	maxAgeSeconds int,
	maxRows int,
) (*ReasoningStore, error) {

	if dbPath != ":memory:" {
		dir := filepath.Dir(dbPath)
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, fmt.Errorf("cannot create store directory %s: %w", dir, err)
		}
	}

	sqliteDB, err := sql.Open(sqliteshim.ShimName, dbPath)
	if err != nil {
		return nil, fmt.Errorf("cannot open SQLite database: %w", err)
	}
	// A single connection serializes access (SQLite allows one writer anyway)
	// and keeps ":memory:" databases alive for the store's lifetime.
	sqliteDB.SetMaxOpenConns(1)
	sqliteDB.SetMaxIdleConns(1)
	sqliteDB.SetConnMaxLifetime(0)

	db := bun.NewDB(sqliteDB, sqlitedialect.New())
	db.AddQueryHook(bunotel.NewQueryHook(
		bunotel.WithDBName("reasoning_cache"),
	))

	store := &ReasoningStore{
		db:            db,
		maxAge:        time.Duration(maxAgeSeconds) * time.Second,
		maxRows:       maxRows,
		pruneInterval: 100,
	}
	if err := store.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	if dbPath != ":memory:" {
		_ = os.Chmod(dbPath, 0600)
	}
	_ = store.Prune(ctx)
	return store, nil
}

func (s *ReasoningStore) migrate(ctx context.Context) error {
	for _, pragma := range []string{
		"PRAGMA busy_timeout=5000",
		"PRAGMA journal_mode=WAL",
		"PRAGMA synchronous=NORMAL",
	} {
		if _, err := s.db.ExecContext(ctx, pragma); err != nil {
			return fmt.Errorf("cannot apply %q: %w", pragma, err)
		}
	}

	for _, stmt := range schemaStatements {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("cannot create schema: %w", err)
		}
	}

	migrated := false
	for _, table := range legacyTables {
		exists, err := tableExists(ctx, s.db, table)
		if err != nil {
			return err
		}
		if !exists {
			continue
		}
		n, err := s.migrateLegacyTable(ctx, table)
		if err != nil {
			return fmt.Errorf("cannot migrate legacy table %s: %w", table, err)
		}
		log.Printf("cache: migrated %d key(s) from legacy table %s", n, table)
		migrated = true
	}
	if migrated {
		// The legacy index is named globally and would otherwise linger.
		if _, err := s.db.ExecContext(ctx, "DROP INDEX IF EXISTS idx_reasoning_cache_created_at"); err != nil {
			return fmt.Errorf("cannot drop legacy index: %w", err)
		}
	}

	// auto_vacuum only takes effect on an existing file after VACUUM, which
	// also returns the space the legacy table occupied.
	var autoVacuum int
	if err := s.db.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&autoVacuum); err != nil {
		return fmt.Errorf("cannot read auto_vacuum: %w", err)
	}
	const incremental = 2
	if migrated || autoVacuum != incremental {
		if _, err := s.db.ExecContext(ctx, "PRAGMA auto_vacuum=INCREMENTAL"); err != nil {
			return fmt.Errorf("cannot set auto_vacuum: %w", err)
		}
		if _, err := s.db.ExecContext(ctx, "VACUUM"); err != nil {
			return fmt.Errorf("cannot vacuum database: %w", err)
		}
	}
	return nil
}

// migrateLegacyTable copies a single-table cache into the normalized layout
// and drops it, all in one transaction. Later tables win on key conflicts.
func (s *ReasoningStore) migrateLegacyTable(ctx context.Context, table string) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck

	nowMs := time.Now().UnixMilli()
	total := 0
	lastRowID := int64(-1 << 63)
	for {
		// created_at is text written by bun ("2006-01-02 15:04:05.999999+00:00")
		// or a unix timestamp (REAL) written by the Python version.
		rows, err := tx.QueryContext(ctx, `
			SELECT rowid, key, reasoning,
			       CASE typeof(created_at)
			         WHEN 'integer' THEN CAST(created_at * 1000 AS INTEGER)
			         WHEN 'real'    THEN CAST(created_at * 1000 AS INTEGER)
			         ELSE CAST(strftime('%s', substr(created_at, 1, 19)) AS INTEGER) * 1000
			       END
			  FROM `+table+`
			 WHERE rowid > ?
			 ORDER BY rowid
			 LIMIT ?`, lastRowID, legacyMigrationPageSize)
		if err != nil {
			return 0, err
		}
		type legacyRow struct {
			key, reasoning string
			createdAt      sql.NullInt64
		}
		page := make([]legacyRow, 0, legacyMigrationPageSize)
		for rows.Next() {
			var r legacyRow
			if err := rows.Scan(&lastRowID, &r.key, &r.reasoning, &r.createdAt); err != nil {
				rows.Close()
				return 0, err
			}
			page = append(page, r)
		}
		if err := rows.Close(); err != nil {
			return 0, err
		}
		if err := rows.Err(); err != nil {
			return 0, err
		}
		for _, r := range page {
			if r.reasoning == "" {
				continue
			}
			createdAt := nowMs
			if r.createdAt.Valid && r.createdAt.Int64 > 0 {
				createdAt = r.createdAt.Int64
			}
			hash := sha256Hex(r.reasoning)
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO reasoning_texts(hash, reasoning) VALUES (?, ?) ON CONFLICT(hash) DO NOTHING`,
				hash, r.reasoning,
			); err != nil {
				return 0, err
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO reasoning_keys(key, hash, created_at) VALUES (?, ?, ?)
				 ON CONFLICT(key) DO UPDATE SET hash = excluded.hash, created_at = excluded.created_at`,
				r.key, hash, createdAt,
			); err != nil {
				return 0, err
			}
			total++
		}
		if len(page) < legacyMigrationPageSize {
			break
		}
	}

	if _, err := tx.ExecContext(ctx, "DROP TABLE "+table); err != nil {
		return 0, err
	}
	return total, tx.Commit()
}

// tableExists reports whether a table is present in the SQLite database.
func tableExists(ctx context.Context, db *bun.DB, name string) (bool, error) {
	var count int
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?", name,
	).Scan(&count); err != nil {
		return false, fmt.Errorf("cannot inspect sqlite schema for %s: %w", name, err)
	}
	return count > 0, nil
}

// Close prunes and closes the database.
func (s *ReasoningStore) Close(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	_ = s.prune(context.WithoutCancel(ctx))
	return s.db.Close()
}

// StoreAssistantMessage stores reasoning for an assistant message under all
// of its lookup keys in a single transaction. Returns the number of keys.
func (s *ReasoningStore) StoreAssistantMessage(
	ctx context.Context,
	message map[string]any,
	scope, cacheNamespace string,
	priorMessages []models.Message,
) (int, error) {
	if message["role"] != "assistant" {
		return 0, nil
	}
	reasoning, ok := message["reasoning_content"].(string)
	if !ok || reasoning == "" {
		return 0, nil
	}

	ctx, span := otel_ctx.Tracer(ctx).Start(ctx, "store.StoreAssistantMessage")
	defer span.End()

	keys := scopedReasoningKeys(message, scope)
	if cacheNamespace != "" && priorMessages != nil {
		keys = append(keys, portableReasoningKeys(message, cacheNamespace, priorMessages)...)
	}
	keys = dedupe(keys)
	span.SetAttributes(attribute.Int("keys", len(keys)))

	if err := s.storeKeys(ctx, keys, reasoning); err != nil {
		span.RecordError(err)
		return 0, err
	}
	s.notePuts(ctx, len(keys))
	return len(keys), nil
}

func (s *ReasoningStore) storeKeys(ctx context.Context, keys []string, reasoning string) error {
	if len(keys) == 0 {
		return nil
	}
	hash := sha256Hex(reasoning)
	now := time.Now().UnixMilli()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("cannot begin transaction: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO reasoning_texts(hash, reasoning) VALUES (?, ?) ON CONFLICT(hash) DO NOTHING`,
		hash, reasoning,
	); err != nil {
		return fmt.Errorf("cannot store reasoning: %w", err)
	}
	for _, key := range keys {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO reasoning_keys(key, hash, created_at) VALUES (?, ?, ?)
			 ON CONFLICT(key) DO UPDATE SET hash = excluded.hash, created_at = excluded.created_at`,
			key, hash, now,
		); err != nil {
			return fmt.Errorf("cannot store reasoning key: %w", err)
		}
	}
	return tx.Commit()
}

// notePuts prunes once every pruneInterval stored keys.
func (s *ReasoningStore) notePuts(ctx context.Context, n int) {
	total := s.putCount.Add(int64(n))
	if total/s.pruneInterval != (total-int64(n))/s.pruneInterval {
		_ = s.Prune(context.WithoutCancel(ctx))
	}
}

// LookupForMessage returns cached reasoning for a message, trying its keys
// in priority order (exact signature first, tool-name fallback last) with a
// single query.
func (s *ReasoningStore) LookupForMessage(
	ctx context.Context,
	message map[string]any,
	scope, cacheNamespace string,
	priorMessages []models.Message,
) (string, error) {

	ctx, span := otel_ctx.Tracer(ctx).Start(ctx, "store.LookupForMessage")
	defer span.End()

	keys := scopedReasoningKeys(message, scope)
	if cacheNamespace != "" && len(priorMessages) > 0 {
		keys = append(keys, portableReasoningKeys(message, cacheNamespace, priorMessages)...)
	}
	keys = dedupe(keys)

	found, err := s.lookupKeys(ctx, keys)
	if err != nil {
		span.RecordError(err)
		return "", err
	}
	for i, key := range keys {
		if reasoning, ok := found[key]; ok {
			span.SetAttributes(attribute.Int("hit_key_index", i))
			return reasoning, nil
		}
	}
	span.SetAttributes(attribute.Int("hit_key_index", -1))
	return "", nil
}

func (s *ReasoningStore) lookupKeys(ctx context.Context, keys []string) (map[string]string, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	args := make([]any, len(keys))
	for i, k := range keys {
		args[i] = k
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT k.key, t.reasoning
		   FROM reasoning_keys k
		   JOIN reasoning_texts t ON t.hash = k.hash
		  WHERE k.key IN (?`+strings.Repeat(",?", len(keys)-1)+`)`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("cannot look up reasoning: %w", err)
	}
	defer rows.Close()
	found := make(map[string]string, len(keys))
	for rows.Next() {
		var key, reasoning string
		if err := rows.Scan(&key, &reasoning); err != nil {
			return nil, fmt.Errorf("cannot read reasoning row: %w", err)
		}
		found[key] = reasoning
	}
	return found, rows.Err()
}

// Clear removes all entries and returns the number of keys removed.
func (s *ReasoningStore) Clear(ctx context.Context) (int, error) {

	ctx, span := otel_ctx.Tracer(ctx).Start(ctx, "store.Clear")
	defer span.End()

	var count int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM reasoning_keys").Scan(&count); err != nil {
		return 0, fmt.Errorf("cannot count cache entries: %w", err)
	}
	for _, stmt := range []string{"DELETE FROM reasoning_keys", "DELETE FROM reasoning_texts", "PRAGMA incremental_vacuum"} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return 0, fmt.Errorf("cannot clear cache: %w", err)
		}
	}
	return count, nil
}

// Prune removes expired keys, enforces the key limit, drops reasoning texts
// no key points to anymore and returns freed pages to the filesystem.
func (s *ReasoningStore) Prune(ctx context.Context) error {

	ctx, span := otel_ctx.Tracer(ctx).Start(ctx, "store.Prune")
	defer span.End()

	if err := s.prune(ctx); err != nil {
		span.RecordError(err)
		return err
	}
	return nil
}

func (s *ReasoningStore) prune(ctx context.Context) error {
	if s.maxAge > 0 {
		cutoff := time.Now().Add(-s.maxAge).UnixMilli()
		if _, err := s.db.ExecContext(ctx, "DELETE FROM reasoning_keys WHERE created_at < ?", cutoff); err != nil {
			return fmt.Errorf("cannot prune by age: %w", err)
		}
	}
	if s.maxRows > 0 {
		if _, err := s.db.ExecContext(ctx,
			`DELETE FROM reasoning_keys WHERE key IN (
				SELECT key FROM reasoning_keys ORDER BY created_at DESC LIMIT -1 OFFSET ?
			)`, s.maxRows); err != nil {
			return fmt.Errorf("cannot prune by row count: %w", err)
		}
	}
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM reasoning_texts
		  WHERE NOT EXISTS (SELECT 1 FROM reasoning_keys k WHERE k.hash = reasoning_texts.hash)`,
	); err != nil {
		return fmt.Errorf("cannot prune orphaned reasoning: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, "PRAGMA incremental_vacuum"); err != nil {
		return fmt.Errorf("cannot vacuum: %w", err)
	}
	return nil
}

func dedupe(keys []string) []string {
	seen := make(map[string]struct{}, len(keys))
	unique := keys[:0:0]
	for _, k := range keys {
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			unique = append(unique, k)
		}
	}
	return unique
}

// ---------------------------------------------------------------------------
// Key derivation helpers (port of reasoning_store.py). Keys must stay
// byte-identical across versions: legacy rows are migrated as-is.
// ---------------------------------------------------------------------------

// toolCallMaps returns the message's tool calls regardless of whether they
// were decoded from JSON ([]any) or built in Go ([]map[string]any, e.g. by the
// stream accumulator). Both shapes must derive identical cache keys.
func toolCallMaps(msg map[string]any) []map[string]any {
	switch tcs := msg["tool_calls"].(type) {
	case []map[string]any:
		return tcs
	case []any:
		out := make([]map[string]any, 0, len(tcs))
		for _, tc := range tcs {
			if tcMap, ok := tc.(map[string]any); ok {
				out = append(out, tcMap)
			}
		}
		return out
	}
	return nil
}

func sha256Hex(data string) string {
	h := sha256.Sum256([]byte(data))
	return fmt.Sprintf("%x", h)
}

func normalizeToolCall(tc map[string]any) map[string]any {
	function, _ := tc["function"].(map[string]any)
	if function == nil {
		function = make(map[string]any)
	}
	arguments, _ := function["arguments"].(string)
	if arguments == "" {
		if args, ok := function["arguments"]; ok {
			if b, err := json.Marshal(args); err == nil {
				arguments = string(b)
			}
		}
	}
	name, _ := function["name"].(string)
	id, _ := tc["id"].(string)
	tcType, _ := tc["type"].(string)
	if tcType == "" {
		tcType = "function"
	}
	return map[string]any{
		"id":   id,
		"type": tcType,
		"function": map[string]any{
			"name":      name,
			"arguments": arguments,
		},
	}
}

func toolCallSignature(tc map[string]any) string {
	normalized := normalizeToolCall(tc)
	delete(normalized, "id")
	canonical, _ := json.Marshal(normalized)
	return sha256Hex(string(canonical))
}

func toolCallIDs(msg map[string]any) []string {
	ids := make([]string, 0)
	for _, tcMap := range toolCallMaps(msg) {
		if id, ok := tcMap["id"].(string); ok && id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

func toolCallNames(msg map[string]any) []string {
	names := make([]string, 0)
	for _, tcMap := range toolCallMaps(msg) {
		if fn, ok := tcMap["function"].(map[string]any); ok {
			if name, ok := fn["name"].(string); ok && name != "" {
				names = append(names, name)
			}
		}
	}
	return names
}

func messageSignature(msg map[string]any) string {
	normalizedTCs := make([]map[string]any, 0)
	for _, tcMap := range toolCallMaps(msg) {
		normalizedTCs = append(normalizedTCs, normalizeToolCall(tcMap))
	}

	content, _ := msg["content"].(string)
	payload := map[string]any{
		"content":    content,
		"tool_calls": normalizedTCs,
	}
	canonical, _ := json.Marshal(payload)
	return sha256Hex(string(canonical))
}

func scopedReasoningKeys(msg map[string]any, scope string) []string {
	keys := []string{fmt.Sprintf("scope:%s:signature:%s", scope, messageSignature(msg))}

	for _, id := range toolCallIDs(msg) {
		keys = append(keys, fmt.Sprintf("scope:%s:tool_call:%s", scope, id))
	}

	for _, tcMap := range toolCallMaps(msg) {
		keys = append(keys, fmt.Sprintf("scope:%s:tool_call_signature:%s", scope, toolCallSignature(tcMap)))
	}

	for _, name := range toolCallNames(msg) {
		keys = append(keys, fmt.Sprintf("scope:%s:tool_name:%s", scope, name))
	}

	return keys
}

func turnContextSignature(priorMsgs []models.Message) string {
	lastUserIdx := -1
	for i, priorMsg := range slices.Backward(priorMsgs) {
		if priorMsg.Role == "user" {
			lastUserIdx = i
			break
		}
	}
	startIdx := 0
	if lastUserIdx != -1 {
		startIdx = lastUserIdx
		for startIdx > 0 && priorMsgs[startIdx-1].Role == "user" {
			startIdx--
		}
	}

	contextMsgs := make([]map[string]any, 0)
	for _, msg := range priorMsgs[startIdx:] {
		if msg.Role == "system" {
			continue
		}
		contextMsgs = append(contextMsgs, map[string]any{
			"role":    msg.Role,
			"content": msg.Content,
			"name":    msg.Name,
		})
	}

	canonical, _ := json.Marshal(contextMsgs)
	return sha256Hex(string(canonical))
}

func portableReasoningKeys(msg map[string]any, cacheNamespace string, priorMsgs []models.Message) []string {
	if cacheNamespace == "" || len(priorMsgs) == 0 {
		return nil
	}

	turnSig := turnContextSignature(priorMsgs)
	keys := []string{
		fmt.Sprintf("namespace:%s:turn:%s:signature:%s", cacheNamespace, turnSig, messageSignature(msg)),
	}

	for _, id := range toolCallIDs(msg) {
		keys = append(keys, fmt.Sprintf("namespace:%s:turn:%s:tool_call:%s", cacheNamespace, turnSig, id))
	}

	for _, tcMap := range toolCallMaps(msg) {
		keys = append(keys, fmt.Sprintf("namespace:%s:turn:%s:tool_call_signature:%s", cacheNamespace, turnSig, toolCallSignature(tcMap)))
	}

	for _, name := range toolCallNames(msg) {
		keys = append(keys, fmt.Sprintf("namespace:%s:turn:%s:tool_name:%s", cacheNamespace, turnSig, name))
	}

	return keys
}

// ComputeReasoningCacheNamespace computes the cache namespace from config parameters.
//
// reasoning_effort is deliberately not part of it: reasoning produced at any
// effort is valid history for DeepSeek, and keying on it made switching
// ":low"/":max" mid-thread (or changing the default) miss the whole cache.
func ComputeReasoningCacheNamespace(baseURL, model, thinking string, authorization string) string {
	authHash := ""
	if authorization != "" {
		authHash = sha256Hex(authorization)
	}
	modelFamily := model
	// Legacy Flash names are aliases of the current canonical deepseek-flash
	// model (Models & Pricing: deepseek-v4-flash is still accepted and served by
	// DeepSeek-V4.1-Flash). deepseek-v4-pro is a separate model and must keep
	// its own namespace so reasoning is not mixed between the two.
	switch {
	case model == "deepseek-flash" || strings.HasPrefix(model, "deepseek-flash-") ||
		strings.HasPrefix(model, "deepseek-v4-flash"):
		modelFamily = "deepseek-flash"
	case strings.HasPrefix(model, "deepseek-v4-pro"):
		modelFamily = "deepseek-v4-pro"
	}
	payload := map[string]any{
		"base_url":           baseURL,
		"model":              modelFamily,
		"thinking":           thinking,
		"authorization_hash": authHash,
	}
	canonical, _ := json.Marshal(payload)
	return sha256Hex(string(canonical))
}
