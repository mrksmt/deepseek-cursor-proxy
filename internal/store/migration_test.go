package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/uptrace/bun/driver/sqliteshim"

	"github.com/mrksmt/deepseek-cursor-proxy/internal/models"
)

const legacySchema = `CREATE TABLE %s (
	key TEXT PRIMARY KEY, reasoning TEXT NOT NULL,
	message_json TEXT NOT NULL, created_at TIMESTAMP NOT NULL)`

// openRaw opens a plain SQLite database to seed pre-migration schema states.
func openRaw(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	return db
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func tableNames(t *testing.T, s *ReasoningStore) map[string]bool {
	t.Helper()
	rows, err := s.db.Query("SELECT name FROM sqlite_master WHERE type = 'table'")
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	defer rows.Close()
	names := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan table name: %v", err)
		}
		names[name] = true
	}
	return names
}

func countRows(t *testing.T, s *ReasoningStore, table string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func assistantWithToolCall(id, reasoning string) map[string]any {
	return map[string]any{
		"role": "assistant", "content": "", "reasoning_content": reasoning,
		"tool_calls": []any{map[string]any{"id": id, "type": "function",
			"function": map[string]any{"name": "read_file", "arguments": `{"path":"a.go"}`}}},
	}
}

func lookupMsg(id string) map[string]any {
	msg := assistantWithToolCall(id, "")
	delete(msg, "reasoning_content")
	return msg
}

func TestFreshDatabaseStarts(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "cache.sqlite3")
	s, err := NewReasoningStore(ctx, path, 3600, 100)
	if err != nil {
		t.Fatalf("NewReasoningStore on a fresh database: %v", err)
	}
	defer s.Close(ctx)

	names := tableNames(t, s)
	if !names["reasoning_texts"] || !names["reasoning_keys"] {
		t.Fatalf("normalized tables missing: %v", names)
	}
	for _, legacy := range legacyTables {
		if names[legacy] {
			t.Fatalf("legacy table %s must not exist on a fresh database", legacy)
		}
	}
}

// Rows written by the previous Go build (bun, text timestamps) are the live
// cache: they must survive the upgrade and stay findable under the same keys,
// otherwise every open Cursor thread hits missing reasoning_content at once.
func TestMigratesLegacyRowsAndKeepsThemFindable(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "cache.sqlite3")
	keys := scopedReasoningKeys(lookupMsg("call_1"), "scope1")

	raw := openRaw(t, path)
	mustExec(t, raw, fmt.Sprintf(legacySchema, "reasoning_cache"))
	mustExec(t, raw, "CREATE INDEX idx_reasoning_cache_created_at ON reasoning_cache(created_at)")
	recent := time.Now().UTC().Add(-time.Hour).Format("2006-01-02 15:04:05.999999-07:00")
	for _, k := range keys {
		mustExec(t, raw, "INSERT INTO reasoning_cache VALUES (?, 'R1', '{}', ?)", k, recent)
	}
	raw.Close()

	s, err := NewReasoningStore(ctx, path, 86400, 0)
	if err != nil {
		t.Fatalf("NewReasoningStore during migration: %v", err)
	}
	defer s.Close(ctx)

	if tableNames(t, s)["reasoning_cache"] {
		t.Fatal("legacy table was not dropped after migration")
	}
	if got := countRows(t, s, "reasoning_keys"); got != len(keys) {
		t.Fatalf("migrated keys = %d, want %d (age prune must read the old timestamps)", got, len(keys))
	}
	if got := countRows(t, s, "reasoning_texts"); got != 1 {
		t.Fatalf("reasoning_texts = %d, want 1 (deduplicated)", got)
	}
	got, err := s.LookupForMessage(ctx, lookupMsg("call_1"), "scope1", "", nil)
	if err != nil || got != "R1" {
		t.Fatalf("lookup after migration = %q, %v; want R1", got, err)
	}
	var autoVacuum int
	s.db.QueryRow("PRAGMA auto_vacuum").Scan(&autoVacuum)
	if autoVacuum != 2 {
		t.Fatalf("auto_vacuum = %d, want 2 (incremental)", autoVacuum)
	}
}

// Python databases store unix seconds; the pluralized table from older Go
// builds is newer and must win on key conflicts. Expired rows are pruned.
func TestMigratesPythonAndPluralizedTables(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "cache.sqlite3")
	now := time.Now()

	raw := openRaw(t, path)
	mustExec(t, raw, fmt.Sprintf(legacySchema, "reasoning_cache"))
	mustExec(t, raw, "INSERT INTO reasoning_cache VALUES ('shared', 'python', '{}', ?)", float64(now.Unix())-60)
	mustExec(t, raw, "INSERT INTO reasoning_cache VALUES ('expired', 'old', '{}', ?)", float64(now.Add(-48*time.Hour).Unix()))
	mustExec(t, raw, fmt.Sprintf(legacySchema, "reasoning_cache_entries"))
	mustExec(t, raw, "INSERT INTO reasoning_cache_entries VALUES ('shared', 'go', '{}', datetime('now'))")
	mustExec(t, raw, "INSERT INTO reasoning_cache_entries VALUES ('go-only', 'go', '{}', datetime('now'))")
	raw.Close()

	s, err := NewReasoningStore(ctx, path, 86400, 0)
	if err != nil {
		t.Fatalf("NewReasoningStore during migration: %v", err)
	}
	defer s.Close(ctx)

	names := tableNames(t, s)
	if names["reasoning_cache"] || names["reasoning_cache_entries"] {
		t.Fatalf("legacy tables left behind: %v", names)
	}
	found, err := s.lookupKeys(ctx, []string{"shared", "go-only", "expired"})
	if err != nil {
		t.Fatal(err)
	}
	if found["shared"] != "go" {
		t.Fatalf("shared key = %q, want the newer Go row", found["shared"])
	}
	if found["go-only"] != "go" {
		t.Fatalf("go-only key = %q", found["go-only"])
	}
	if _, ok := found["expired"]; ok {
		t.Fatal("expired python row must be pruned by age")
	}
}

func TestMigrationIdempotent(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "cache.sqlite3")
	raw := openRaw(t, path)
	mustExec(t, raw, fmt.Sprintf(legacySchema, "reasoning_cache_entries"))
	raw.Close()

	for i := 0; i < 2; i++ {
		s, err := NewReasoningStore(ctx, path, 0, 0)
		if err != nil {
			t.Fatalf("start %d: %v", i, err)
		}
		if i == 0 {
			if _, err := s.StoreAssistantMessage(ctx, assistantWithToolCall("call_1", "R"), "s", "", nil); err != nil {
				t.Fatal(err)
			}
		} else if got := countRows(t, s, "reasoning_texts"); got != 1 {
			t.Fatalf("data lost on reopen: reasoning_texts = %d", got)
		}
		s.Close(ctx)
	}
}

func TestReasoningStoredOnceForAllKeys(t *testing.T) {
	ctx := context.Background()
	s, err := NewReasoningStore(ctx, ":memory:", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)

	prior := []models.Message{{Role: "user", Content: "read a.go"}}
	n, err := s.StoreAssistantMessage(ctx, assistantWithToolCall("call_1", "R1"), "scope1", "ns", prior)
	if err != nil {
		t.Fatal(err)
	}
	if n < 4 {
		t.Fatalf("expected scoped+portable keys, got %d", n)
	}
	if got := countRows(t, s, "reasoning_keys"); got != n {
		t.Fatalf("reasoning_keys = %d, want %d", got, n)
	}
	if got := countRows(t, s, "reasoning_texts"); got != 1 {
		t.Fatalf("reasoning_texts = %d, want 1 (stored once)", got)
	}

	// Found via the exact scope, and via portable keys when the scope changed
	// (e.g. Cursor rewrote the system prompt).
	for _, scope := range []string{"scope1", "other-scope"} {
		got, err := s.LookupForMessage(ctx, lookupMsg("call_1"), scope, "ns", prior)
		if err != nil || got != "R1" {
			t.Fatalf("lookup with scope %q = %q, %v; want R1", scope, got, err)
		}
	}
	if got, _ := s.LookupForMessage(ctx, lookupMsg("call_1"), "other-scope", "other-ns", prior); got != "" {
		t.Fatalf("lookup in a different namespace must miss, got %q", got)
	}
}

// The stream accumulator used to hand over tool calls as []map[string]any,
// which the key helpers ignored: streamed responses got no tool-call keys.
func TestToolCallKeysIgnoreSliceShape(t *testing.T) {
	decoded := assistantWithToolCall("call_1", "R")
	built := assistantWithToolCall("call_1", "R")
	built["tool_calls"] = []map[string]any{decoded["tool_calls"].([]any)[0].(map[string]any)}

	a, b := scopedReasoningKeys(decoded, "s"), scopedReasoningKeys(built, "s")
	if len(a) != len(b) || len(a) < 4 {
		t.Fatalf("key counts differ: %d vs %d", len(a), len(b))
	}
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("key %d differs: %s vs %s", i, a[i], b[i])
		}
	}
}

func TestPruneEnforcesRowCapAndDropsOrphans(t *testing.T) {
	ctx := context.Background()
	s, err := NewReasoningStore(ctx, ":memory:", 0, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)

	if _, err := s.StoreAssistantMessage(ctx, assistantWithToolCall("call_1", "old"), "s1", "", nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond) // created_at has millisecond resolution
	if _, err := s.StoreAssistantMessage(ctx, assistantWithToolCall("call_2", "new"), "s2", "", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, s, "reasoning_keys"); got != 3 {
		t.Fatalf("reasoning_keys = %d, want max_rows=3", got)
	}
	var orphans int
	s.db.QueryRow(`SELECT COUNT(*) FROM reasoning_texts t WHERE NOT EXISTS
		(SELECT 1 FROM reasoning_keys k WHERE k.hash = t.hash)`).Scan(&orphans)
	if orphans != 0 {
		t.Fatalf("%d orphaned reasoning texts left after prune", orphans)
	}
}

// Concurrent streams used to share one global write batch: a new stream's
// BeginBatch wiped the reasoning buffered by another. Every store is now its
// own transaction.
func TestConcurrentStoresAreIndependent(t *testing.T) {
	ctx := context.Background()
	s, err := NewReasoningStore(ctx, ":memory:", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)

	done := make(chan error, 10)
	for i := 0; i < 10; i++ {
		go func(i int) {
			_, err := s.StoreAssistantMessage(ctx, assistantWithToolCall(fmt.Sprintf("call_%d", i), fmt.Sprintf("R%d", i)), "s", "", nil)
			done <- err
		}(i)
	}
	for i := 0; i < 10; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 10; i++ {
		got, err := s.LookupForMessage(ctx, lookupMsg(fmt.Sprintf("call_%d", i)), "s", "", nil)
		if err != nil || got != fmt.Sprintf("R%d", i) {
			t.Fatalf("call_%d lookup = %q, %v", i, got, err)
		}
	}
}
