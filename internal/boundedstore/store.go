package boundedstore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	_ "modernc.org/sqlite"
)

const ChunkBytes = 64 * 1024
const schemaVersion = 1

var ErrStoreShuttingDown = errors.New("服务正在停止，拒绝新的写入或擦除操作")

type Options struct {
	deliveryRoot     string
	authorityOnly    bool
	Budget           *resourcebudget.Budget
	LockPath         string
	PauseMaintenance bool      // Disables automatic background maintenance goroutine.
	paused           bool      // Restore/deployment initialization finishes before background admission.
	lease            io.Closer // Deployment already owns the shared directory lock.
}

type Store struct {
	deliveryRoot            string
	baseVectorWake          chan struct{}
	authorityOnly           bool
	db                      *sql.DB
	writer                  *sql.Conn
	readers                 chan struct{}
	idleReaders             []*sql.Conn
	jobsMu                  sync.Mutex
	jobsChanged             chan struct{}
	jobsWaiters             int
	writeMu                 writeGate
	vectorMu                sync.Mutex
	organizationMu          sync.Mutex
	writeFailure            error
	mu                      sync.RWMutex
	closed                  bool
	budget                  *resourcebudget.Budget
	closeOnce               sync.Once
	closeErr                error
	lock                    io.Closer
	directory               string
	path                    string
	root                    string
	storeID                 string
	cleanRelatedFnMu        sync.RWMutex
	cleanRelatedFn          func() []DeliveryBlock
	readerMu                sync.Mutex
	readerChanged           chan struct{}
	readerReleaseSeq        uint64
	activeReaders           map[*sql.Conn]readerLease
	draining                bool
	walRetryPending         bool
	purgeRetryPending       bool
	purgeCursor             purgeScanKey
	purgeSweepOrigin        purgeScanKey
	purgeSweepWrapped       bool
	purgeSweepSawBlocked    bool
	purgeSweepActive        bool
	walNeedsPassive         bool
	walRetryWake            chan struct{}
	vecDepleteSeq           atomic.Uint64
	vecCheckedMu            sync.Mutex
	vecCheckedSeq           map[string]uint64
	vecDepleteScanCount     atomic.Int64
	maintainRunCount        atomic.Int64
	maintenanceMu           sync.Mutex
	maintenanceBatch        writeGate
	workAdmission           workGate
	copyMu                  sync.Mutex
	copyFrozen              bool
	rebuildPauseOwner       string
	rebuildBarrierCancel    context.CancelFunc
	maintenanceWake         chan struct{}
	maintenanceLifecycleMu  sync.Mutex
	maintenanceStopped      bool
	allowMaintenanceStart   bool
	maintenanceCancel       context.CancelFunc
	maintenanceDone         chan struct{}
	maintenanceErr          error
	lexSessionsMu           sync.Mutex
	lexSessions             map[string]*LexicalRebuildSession
	lexWorkspaceSeq         atomic.Uint64
	runEpoch                int64
	releaseCache            func()
	clockMu                 sync.RWMutex
	clockOffset             time.Duration
	leaseObservationReadyAt time.Time
	deliveryServiceReady    bool
	reopened                bool
	purgeGateMu             sync.Mutex
	activePurgeExecutes     int
	shuttingDown            bool
	shuttingDownFlag        atomic.Bool
}

func (s *Store) isShuttingDown() bool {
	return s != nil && s.shuttingDownFlag.Load()
}

// TryBeginShutdown atomically verifies under s.writeMu and s.purgeGateMu that
// no Purge(execute) is in flight or in state='cleaning', and seals this Store
// instance against admitting any new writes or purges. If any purge is active
// or still cleaning, it leaves the Store running and returns false with
// contract.ErrPurgeCleanupDeferred.
func (s *Store) TryBeginShutdown(ctx context.Context) (bool, error) {
	if s == nil {
		return true, nil
	}
	if s.shuttingDownFlag.Load() {
		return true, nil
	}
	ctx = workContext(ctx, controlWork)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return true, nil
	}
	if err := s.writeMu.acquire(ctx, controlWork); err != nil {
		return false, err
	}
	defer s.writeMu.Unlock()

	s.purgeGateMu.Lock()
	defer s.purgeGateMu.Unlock()
	if s.shuttingDown {
		return true, nil
	}
	if s.activePurgeExecutes > 0 {
		return false, contract.ErrPurgeCleanupDeferred
	}
	var pending bool
	if err := s.writer.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM purge_operations WHERE state='cleaning')").Scan(&pending); err != nil {
		return false, err
	}
	if pending {
		return false, contract.ErrPurgeCleanupDeferred
	}
	s.shuttingDown = true
	s.shuttingDownFlag.Store(true)
	return true, nil
}

func (s *Store) now() time.Time {
	if s == nil {
		return time.Now()
	}
	s.clockMu.RLock()
	off := s.clockOffset
	s.clockMu.RUnlock()
	return time.Now().Add(off)
}

func (s *Store) advanceClockForTest(d time.Duration) {
	s.clockMu.Lock()
	s.clockOffset += d
	s.clockMu.Unlock()
	s.wakeMaintenance()
}

// SetRelatedCleanup returns only the scopes whose copies could not be removed.
func (s *Store) SetRelatedCleanup(fn func() []DeliveryBlock) {
	if s == nil {
		return
	}
	s.cleanRelatedFnMu.Lock()
	s.cleanRelatedFn = fn
	s.cleanRelatedFnMu.Unlock()
}

func (s *Store) runRelatedCleanup() []DeliveryBlock {
	s.cleanRelatedFnMu.RLock()
	fn := s.cleanRelatedFn
	s.cleanRelatedFnMu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn()
}

func newInstanceID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "inst_" + hex.EncodeToString(b[:]), nil
}

func newSecretHex() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func tableExistsQueryer(ctx context.Context, q queryer, name string) (bool, error) {
	var present bool
	err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)", name).Scan(&present)
	return present, err
}

func viewExistsQueryer(ctx context.Context, q queryer, name string) (bool, error) {
	var present bool
	err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='view' AND name=?)", name).Scan(&present)
	return present, err
}

func hasColumnQueryer(ctx context.Context, q queryer, table, col string) (bool, error) {
	rows, err := q.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notnull, pk int
		var name, kind string
		var def sql.NullString
		if err := rows.Scan(&cid, &name, &kind, &notnull, &def, &pk); err != nil {
			return false, err
		}
		if name == col {
			return true, nil
		}
	}
	return false, rows.Err()
}

type structureIssueError struct {
	msg string
}

func (e structureIssueError) Error() string { return e.msg }

// testInspectShapeQueryerHook is nil in production; used by fault-injection tests
// to inject transient SQLite I/O or busy errors on schema inspection queries.
var testInspectShapeQueryerHook func(queryer) queryer

type sqliteTableContract struct {
	name  string
	cols  []string
	pk    []string
	intPK bool
}

var sqliteFormat1Tables = []sqliteTableContract{
	{name: "store_meta", cols: []string{"key", "value"}, pk: []string{"key"}},
	{name: "store_compat", cols: []string{"key", "value"}, pk: []string{"key"}},
	{name: "storage_migration", cols: []string{"id", "activated"}, pk: []string{"id"}},
	{name: "authority_header", cols: []string{"singleton", "data"}, pk: []string{"singleton"}, intPK: true},
	{name: "access_header", cols: []string{"singleton", "system", "revision", "deletion_epoch", "stopping"}, pk: []string{"singleton"}, intPK: true},
	{name: "payloads", cols: []string{"id", "operation", "state", "content_bytes", "details_bytes", "digest", "asset_id", "source_epoch"}, pk: []string{"id"}},
	{name: "content_chunks", cols: []string{"payload", "part", "ordinal", "bytes"}, pk: []string{"payload", "part", "ordinal"}},
	{name: "assets", cols: []string{"id", "revision", "created", "updated", "kind", "payload", "lifecycle_state", "retrieval_tier", "archived_at", "archive_op"}, pk: []string{"id"}},
	{name: "asset_originals", cols: []string{"asset", "revision", "payload"}, pk: []string{"asset"}},
	{name: "explicit_links", cols: []string{"payload", "ordinal", "target", "rel_type", "qualifies", "start_rune", "end_rune"}, pk: []string{"payload", "ordinal"}},
	{name: "source_epochs", cols: []string{"id", "revision"}, pk: []string{"id"}},
	{name: "operation_receipts", cols: []string{"system", "principal", "id", "generation", "kind", "digest", "results"}, pk: []string{"system", "principal", "id"}},
	{name: "receipt_assets", cols: []string{"asset", "system", "principal", "id"}, pk: []string{"asset", "system", "principal", "id"}},
	{name: "delivery_leases", cols: []string{"seq", "id", "phase", "grant_epoch", "run_epoch", "expires_ms", "generation", "has_stamp"}, pk: []string{"seq"}, intPK: true},
	{name: "delivery_lease_members", cols: []string{"lease_seq", "kind", "id", "observed"}, pk: []string{"lease_seq", "kind", "id"}},
	{name: "semantic_jobs", cols: []string{"asset", "revision", "reason"}, pk: []string{"asset"}},
	{name: "reclaim_jobs", cols: []string{"payload", "reason", "asset_id", "created_del_epoch"}, pk: []string{"payload"}},
	{name: "staging_owners", cols: []string{"kind", "id", "epoch"}, pk: []string{"kind", "id"}},
	{name: "reclaim_estimates", cols: []string{"kind", "id", "bytes"}, pk: []string{"kind", "id"}},
	{name: "invalidation_jobs", cols: []string{"asset", "revision", "snapshot", "forget", "cursor"}, pk: []string{"asset", "revision", "snapshot", "forget"}},
	{name: "purge_operations", cols: []string{"id", "principal", "scope", "state", "barrier_del_epoch", "started_at", "completed_at", "error"}, pk: []string{"id"}},
	{name: "purge_targets", cols: []string{"operation", "asset", "revision", "barrier_source_epoch", "affected_versions"}, pk: []string{"operation", "asset"}},
	{name: "scrub_payloads", cols: []string{"operation", "payload", "reason"}, pk: []string{"operation", "payload"}},
	{name: "controlled_copies", cols: []string{"id", "epoch", "state", "temp_path", "destination_path"}, pk: []string{"id"}},
	{name: "organization_heads", cols: []string{"gen_id", "asset", "organization"}, pk: []string{"gen_id", "asset"}},
	{name: "rebuild_state", cols: []string{"singleton", "generation", "source_generation", "space", "derived_schema", "derived_layout", "kernel_generation", "phase", "cursor", "round", "updated_at"}, pk: []string{"singleton"}, intPK: true},
	{name: "organization_execution", cols: []string{"asset", "request_id", "token", "system", "principal", "principal_revision", "deletion_epoch", "revision", "generation", "expires", "background", "attempts", "max_attempts", "tokens_used", "max_tokens", "uncertain_state", "last_block_reason", "covered_end_rune"}, pk: []string{"asset"}},
	{name: "lexical_documents", cols: []string{"payload", "asset", "length"}, pk: []string{"payload"}},
	{name: "lexical_payload_ids", cols: []string{"id", "payload"}, pk: []string{"id"}, intPK: true},
	{name: "postings", cols: []string{"term", "payload", "frequency"}, pk: []string{"term", "payload"}},
	{name: "lexical_contexts", cols: []string{"payload", "ordinal", "key", "value"}, pk: []string{"payload", "ordinal"}},
	{name: "lexical_stats", cols: []string{"singleton", "documents", "terms"}, pk: []string{"singleton"}, intPK: true},
	{name: "generations", cols: []string{"seq", "id", "space", "state"}, pk: []string{"seq"}, intPK: true},
	{name: "derived_state", cols: []string{"singleton", "generation", "epoch"}, pk: []string{"singleton"}, intPK: true},
	{name: "organizations", cols: []string{"id", "gen_id", "asset", "revision", "source_epoch", "snapshot", "state", "status", "work_id", "expected", "pub_seq"}, pk: []string{"id"}, intPK: true},
	{name: "organization_headers", cols: []string{"organization", "data"}, pk: []string{"organization"}, intPK: true},
	{name: "organization_chunks", cols: []string{"organization", "ordinal", "bytes"}, pk: []string{"organization", "ordinal"}},
	{name: "dependencies", cols: []string{"organization", "asset", "revision", "source_epoch", "snapshot"}, pk: []string{"organization", "asset", "revision", "snapshot"}},
	{name: "organization_contexts", cols: []string{"organization", "ordinal", "key", "value"}, pk: []string{"organization", "ordinal"}},
	{name: "vectors", cols: []string{"organization", "data", "digest"}, pk: []string{"organization"}, intPK: true},
	{name: "vector_delta", cols: []string{"organization", "space"}, pk: []string{"organization"}},
	{name: "vector_blocks", cols: []string{"id", "space", "dimensions", "state", "header", "digest", "members"}, pk: []string{"id"}, intPK: true},
	{name: "vector_members", cols: []string{"block", "ordinal", "organization"}, pk: []string{"block", "ordinal"}},
	{name: "vector_filter_pages", cols: []string{"key", "data", "digest"}, pk: []string{"key"}, intPK: true},
	{name: "derived_reclaim", cols: []string{"kind", "id", "reason"}, pk: []string{"kind", "id"}},
	{name: "graph_links", cols: []string{"organization", "ordinal", "source", "target", "type", "grounded", "data"}, pk: []string{"organization", "ordinal"}},
	{name: "graph_units", cols: []string{"organization", "id", "fingerprint", "ordinal", "data"}, pk: []string{"organization", "id"}},
	{name: "graph_names", cols: []string{"term", "organization"}, pk: []string{"term", "organization"}},
}

func checkTableContractQueryer(ctx context.Context, q queryer, spec sqliteTableContract) error {
	rows, err := q.QueryContext(ctx, "PRAGMA table_info("+spec.name+")")
	if err != nil {
		return err
	}
	defer rows.Close()
	type colMeta struct {
		kind string
		pk   int
	}
	present := make(map[string]colMeta, len(spec.cols))
	pkByOrd := make(map[int]string, len(spec.pk))
	for rows.Next() {
		var cid, notnull, pk int
		var name, kind string
		var def sql.NullString
		if err := rows.Scan(&cid, &name, &kind, &notnull, &def, &pk); err != nil {
			return err
		}
		present[name] = colMeta{kind: strings.TrimSpace(kind), pk: pk}
		if pk > 0 {
			pkByOrd[pk] = name
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, col := range spec.cols {
		if _, ok := present[col]; !ok {
			return structureIssueError{msg: fmt.Sprintf("表 %s 缺少核心字段 %s", spec.name, col)}
		}
	}
	if len(pkByOrd) != len(spec.pk) {
		return structureIssueError{msg: fmt.Sprintf("表 %s 主键形态不符合存储格式", spec.name)}
	}
	for i, wantPK := range spec.pk {
		if pkByOrd[i+1] != wantPK {
			return structureIssueError{msg: fmt.Sprintf("表 %s 主键形态不符合存储格式", spec.name)}
		}
	}
	if spec.intPK && len(spec.pk) == 1 {
		meta := present[spec.pk[0]]
		if !strings.EqualFold(meta.kind, "INTEGER") {
			return structureIssueError{msg: fmt.Sprintf("表 %s 主键形态不符合存储格式", spec.name)}
		}
	}
	return nil
}

func checkViewColumnsQueryer(ctx context.Context, q queryer, view string, requiredCols []string) error {
	rows, err := q.QueryContext(ctx, "PRAGMA table_info("+view+")")
	if err != nil {
		return structureIssueError{msg: fmt.Sprintf("视图 %s 结构无效: %v", view, err)}
	}
	defer rows.Close()
	present := make(map[string]bool, len(requiredCols))
	for rows.Next() {
		var cid, notnull, pk int
		var name, kind string
		var def sql.NullString
		if err := rows.Scan(&cid, &name, &kind, &notnull, &def, &pk); err != nil {
			return err
		}
		present[name] = true
	}
	if err := rows.Err(); err != nil {
		return structureIssueError{msg: fmt.Sprintf("视图 %s 结构无效: %v", view, err)}
	}
	for _, col := range requiredCols {
		if !present[col] {
			return structureIssueError{msg: fmt.Sprintf("视图 %s 缺少核心字段 %s", view, col)}
		}
	}
	return nil
}

func authorityTable(name string) bool {
	switch name {
	case "store_meta", "store_compat", "storage_migration", "authority_header", "access_header", "payloads", "content_chunks", "assets", "asset_originals", "explicit_links", "source_epochs", "operation_receipts", "purge_operations", "purge_targets", "scrub_payloads", "controlled_copies":
		return true
	}
	return false
}

func verifySQLiteShape(ctx context.Context, q queryer) error {
	return verifySQLiteDomain(ctx, q, false)
}

func verifySQLiteDomain(ctx context.Context, q queryer, authorityOnly bool) error {
	if hook := testInspectShapeQueryerHook; hook != nil {
		q = hook(q)
	}
	for _, spec := range sqliteFormat1Tables {
		if authorityOnly && !authorityTable(spec.name) {
			continue
		}
		ok, err := tableExistsQueryer(ctx, q, spec.name)
		if err != nil {
			return err
		}
		if !ok {
			return structureIssueError{msg: fmt.Sprintf("缺少核心存储表 %s", spec.name)}
		}
	}
	for _, retired := range []string{
		"owner_drafts", "owner_draft_grants", "owner_draft_invitations", "owner_draft_delegations", "owner_draft_requests",
		"owner_events", "owner_event_access", "owner_event_relation_changes", "owner_operation_times",
		"access_principals", "authority_items", "control_records", "upgrade_sessions", "upgrade_progress",
		"precomputed_vectors", "forget_operations", "forget_targets", "navigation_cursors",
		"lifecycle_operations", "lifecycle_targets",
	} {
		ok, err := tableExistsQueryer(ctx, q, retired)
		if err != nil {
			return err
		}
		if ok {
			return structureIssueError{msg: fmt.Sprintf("存储含不支持的历史遗留表 %s", retired)}
		}
	}
	for _, forbiddenCol := range []struct{ tbl, col string }{
		{"assets", "deleted"},
		{"assets", "archive_reviewed"},
		{"access_header", "control_revision"},
		{"access_header", "frozen"},
		{"access_header", "retired"},
		{"asset_originals", "redacted_from_rev"},
	} {
		has, err := hasColumnQueryer(ctx, q, forbiddenCol.tbl, forbiddenCol.col)
		if err != nil {
			return err
		}
		if has {
			return structureIssueError{msg: fmt.Sprintf("表 %s 含已废弃字段 %s", forbiddenCol.tbl, forbiddenCol.col)}
		}
	}
	for _, spec := range sqliteFormat1Tables {
		if authorityOnly && !authorityTable(spec.name) {
			continue
		}
		if err := checkTableContractQueryer(ctx, q, spec); err != nil {
			return err
		}
	}
	if authorityOnly {
		return nil
	}
	assetCols := []string{"id", "revision", "created", "updated", "kind", "payload", "lifecycle_state", "retrieval_tier", "archived_at", "archive_op"}
	for _, vw := range []string{"live_assets", "searchable_assets"} {
		ok, err := viewExistsQueryer(ctx, q, vw)
		if err != nil {
			return err
		}
		if !ok {
			return structureIssueError{msg: fmt.Sprintf("缺少核心存储视图 %s", vw)}
		}
		if err := checkViewColumnsQueryer(ctx, q, vw, assetCols); err != nil {
			return err
		}
	}
	return nil
}

func checkExistingSQLiteQueryer(ctx context.Context, q queryer, authorityOnly bool) error {
	var tableCount int
	if err := q.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'").Scan(&tableCount); err != nil {
		return err
	}
	if tableCount > 0 {
		var version int
		if err := q.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='format'").Scan(&version); err != nil {
			if errors.Is(err, sql.ErrNoRows) || strings.Contains(err.Error(), "no such table") {
				return errors.New("不支持的数据库格式")
			}
			return err
		}
		if version != schemaVersion {
			return fmt.Errorf("不支持的数据库格式版本 %d（要求 sqlite_format=%d）", version, schemaVersion)
		}
		var pageSize, vacuum int
		if err := q.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil {
			return err
		}
		if err := q.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&vacuum); err != nil {
			return err
		}
		if pageSize != 16384 || vacuum != 2 {
			return errors.New("数据库物理格式不匹配")
		}
		if err := verifySQLiteDomain(ctx, q, authorityOnly); err != nil {
			var si structureIssueError
			if errors.As(err, &si) {
				return fmt.Errorf("不支持的数据库格式: %w", err)
			}
			return err
		}
	}
	return nil
}

func preverifyExistingSQLiteFile(ctx context.Context, path string, options Options) error {
	mainInfo, mainErr := os.Stat(path)
	if mainErr != nil && !errors.Is(mainErr, os.ErrNotExist) {
		return mainErr
	}
	walInfo, walErr := os.Stat(path + "-wal")
	if walErr != nil && !errors.Is(walErr, os.ErrNotExist) {
		return walErr
	}
	jrnlInfo, jrnlErr := os.Stat(path + "-journal")
	if jrnlErr != nil && !errors.Is(jrnlErr, os.ErrNotExist) {
		return jrnlErr
	}
	_, shmErr := os.Stat(path + "-shm")
	hadSHM := shmErr == nil
	var baseSize int64
	if mainErr == nil {
		baseSize = mainInfo.Size()
	}
	hasMain := baseSize > 0
	hasWAL := walErr == nil && walInfo.Size() > 0
	hasJrnl := jrnlErr == nil && jrnlInfo.Size() > 0
	if !hasMain && !hasWAL && !hasJrnl {
		return nil
	}
	slash := filepath.ToSlash(path)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	rawQuery := "mode=ro"
	if !hasWAL && !hasJrnl {
		rawQuery = "mode=ro&immutable=1"
	}
	u := url.URL{Scheme: "file", Path: slash, RawQuery: rawQuery}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		if !hadSHM {
			_ = os.Remove(path + "-shm")
		}
		if isSQLiteReadonlyRecovery(err) {
			return ErrNeedsExclusiveRecovery
		}
		return err
	}
	_, pragmaErr := conn.ExecContext(ctx, "PRAGMA query_only=ON; PRAGMA mmap_size=0; PRAGMA cache_size=-512; PRAGMA busy_timeout=1000;")
	var checkErr error
	if pragmaErr != nil {
		checkErr = pragmaErr
	} else {
		checkErr = checkExistingSQLiteQueryer(ctx, conn, options.authorityOnly)
	}
	_ = conn.Close()
	_ = db.Close()
	if !hadSHM && checkErr != nil {
		_ = os.Remove(path + "-shm")
	}
	if checkErr != nil && isSQLiteReadonlyRecovery(checkErr) {
		return ErrNeedsExclusiveRecovery
	}
	return checkErr
}

const schema = `
CREATE TABLE IF NOT EXISTS store_meta(key TEXT PRIMARY KEY, value INTEGER NOT NULL) WITHOUT ROWID;
INSERT OR IGNORE INTO store_meta VALUES('format',1),('operation_generation',1),('asset_epoch',1),('deletion_epoch',0);
CREATE TABLE IF NOT EXISTS storage_migration(id TEXT PRIMARY KEY, activated INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS authority_header(singleton INTEGER PRIMARY KEY CHECK(singleton=1), data BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS payloads(
 id TEXT PRIMARY KEY, operation TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('staging','ready','published')),
 content_bytes INTEGER NOT NULL DEFAULT 0, details_bytes INTEGER NOT NULL DEFAULT 0, digest TEXT NOT NULL DEFAULT '',
 asset_id TEXT NOT NULL DEFAULT '', source_epoch INTEGER NOT NULL DEFAULT 0,
 CHECK(content_bytes>=0 AND details_bytes>=0)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS pending_payloads ON payloads(state,operation,id);
CREATE INDEX IF NOT EXISTS payloads_by_asset ON payloads(asset_id,id);
CREATE TABLE IF NOT EXISTS content_chunks(
 payload TEXT NOT NULL REFERENCES payloads(id), part INTEGER NOT NULL, ordinal INTEGER NOT NULL,
 bytes BLOB NOT NULL CHECK(length(bytes)<=65536), PRIMARY KEY(payload,part,ordinal)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS assets(
 id TEXT PRIMARY KEY, revision INTEGER NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL,
 kind TEXT NOT NULL, payload TEXT NOT NULL REFERENCES payloads(id),
 lifecycle_state INTEGER NOT NULL DEFAULT 0 CHECK(lifecycle_state IN (0,1)),
 retrieval_tier INTEGER NOT NULL DEFAULT 0 CHECK(retrieval_tier IN (0,1)),
 archived_at TEXT NOT NULL DEFAULT '',
 archive_op TEXT NOT NULL DEFAULT '',
 CHECK(revision>0)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS assets_lifecycle ON assets(lifecycle_state,id);
CREATE INDEX IF NOT EXISTS assets_archive_op ON assets(archive_op,id) WHERE lifecycle_state=1 AND archive_op<>'';
CREATE INDEX IF NOT EXISTS assets_retrieval_tier ON assets(retrieval_tier,id) WHERE lifecycle_state=0;
CREATE INDEX IF NOT EXISTS assets_browse_order ON assets(lifecycle_state,archived_at DESC,updated DESC,id ASC);
CREATE TABLE IF NOT EXISTS operation_receipts(
 system TEXT NOT NULL, principal TEXT NOT NULL, id TEXT NOT NULL, generation INTEGER NOT NULL,
 kind TEXT NOT NULL, digest TEXT NOT NULL, results BLOB NOT NULL,
 PRIMARY KEY(system,principal,id)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS receipt_generation ON operation_receipts(generation);
CREATE UNIQUE INDEX IF NOT EXISTS purge_receipt_operation ON operation_receipts(json_extract(CAST(results AS TEXT),'$.operation_id')) WHERE kind='ownward_purge';
CREATE TABLE IF NOT EXISTS receipt_assets(
 asset TEXT NOT NULL, system TEXT NOT NULL, principal TEXT NOT NULL, id TEXT NOT NULL,
 PRIMARY KEY(asset,system,principal,id),
 FOREIGN KEY(system,principal,id) REFERENCES operation_receipts(system,principal,id) ON DELETE CASCADE) WITHOUT ROWID;
CREATE TRIGGER IF NOT EXISTS index_receipt_assets AFTER INSERT ON operation_receipts
 WHEN json_type(CAST(NEW.results AS TEXT))='array' BEGIN
 INSERT OR IGNORE INTO receipt_assets(asset,system,principal,id)
 SELECT json_extract(item.value,'$.asset.id'),NEW.system,NEW.principal,NEW.id
 FROM json_each(CAST(NEW.results AS TEXT)) AS item WHERE coalesce(json_extract(item.value,'$.asset.id'),'')<>'';
END;

CREATE TABLE IF NOT EXISTS semantic_jobs(
 asset TEXT PRIMARY KEY REFERENCES assets(id), revision INTEGER NOT NULL, reason TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS reclaim_jobs(
 payload TEXT PRIMARY KEY REFERENCES payloads(id), reason TEXT NOT NULL,
 asset_id TEXT NOT NULL DEFAULT '', created_del_epoch INTEGER NOT NULL DEFAULT 0) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS reclaim_jobs_asset ON reclaim_jobs(asset_id,created_del_epoch,payload);
CREATE TABLE IF NOT EXISTS access_header(
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), system TEXT NOT NULL, revision INTEGER NOT NULL,
 deletion_epoch INTEGER NOT NULL, stopping INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS explicit_links(
 payload TEXT NOT NULL REFERENCES payloads(id), ordinal INTEGER NOT NULL, target TEXT NOT NULL,
 rel_type TEXT NOT NULL, qualifies INTEGER NOT NULL CHECK(qualifies IN (0,1)),
 start_rune INTEGER NOT NULL, end_rune INTEGER NOT NULL,
 PRIMARY KEY(payload,ordinal)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS explicit_target ON explicit_links(target,payload,ordinal);
CREATE TABLE IF NOT EXISTS source_epochs(id TEXT PRIMARY KEY, revision INTEGER NOT NULL) WITHOUT ROWID;
`

func Open(ctx context.Context, path string, options Options) (*Store, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("数据库路径必须为绝对路径")
	}
	if options.Budget == nil {
		return nil, errors.New("缺少共享工作区预算")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	if options.LockPath == "" {
		options.LockPath = filepath.Join(filepath.Dir(path), ".ownward.lock")
	}
	if !filepath.IsAbs(options.LockPath) {
		return nil, errors.New("存储锁路径必须为绝对路径")
	}
	lockDir := filepath.Dir(options.LockPath)
	_, lockDirStatErr := os.Stat(lockDir)
	hadLockDir := lockDirStatErr == nil
	_, lockFileStatErr := os.Stat(options.LockPath)
	hadLockFile := lockFileStatErr == nil
	if err := os.MkdirAll(lockDir, 0700); err != nil {
		return nil, err
	}
	lock := options.lease
	if lock == nil {
		var err error
		lock, err = LockDirectory(options.LockPath)
		if err != nil {
			if !hadLockDir {
				_ = os.Remove(lockDir)
			}
			return nil, err
		}
	}
	cleanupRejectedLock := func() {
		lock.Close()
		if options.lease == nil {
			if !hadLockFile {
				_ = os.Remove(options.LockPath)
			}
			if !hadLockDir {
				_ = os.Remove(lockDir)
			}
		}
	}
	if err := preverifyExistingSQLiteFile(ctx, path, options); err != nil {
		cleanupRejectedLock()
		return nil, err
	}
	if err := resourcebudget.RecoverScratch(filepath.Dir(path)); err != nil {
		lock.Close()
		return nil, err
	}
	releaseCache, err := options.Budget.Acquire(ctx, 4*resourcebudget.MiB+128*1024, false)
	if err != nil {
		lock.Close()
		return nil, err
	}
	db, err := sql.Open("sqlite", filepath.ToSlash(path))
	if err != nil {
		lock.Close()
		releaseCache()
		return nil, err
	}
	db.SetMaxOpenConns(3)
	db.SetMaxIdleConns(3)
	if options.deliveryRoot == "" {
		options.deliveryRoot = filepath.Dir(path)
	}
	s := &Store{baseVectorWake: make(chan struct{}, 1),
		authorityOnly:   options.authorityOnly,
		jobsChanged:     make(chan struct{}),
		db:              db,
		readers:         make(chan struct{}, 2),
		idleReaders:     make([]*sql.Conn, 0, 2),
		budget:          options.Budget,
		lock:            lock,
		releaseCache:    releaseCache,
		directory:       filepath.Dir(path),
		deliveryRoot:    options.deliveryRoot,
		path:            path,
		readerChanged:   make(chan struct{}),
		activeReaders:   map[*sql.Conn]readerLease{},
		walNeedsPassive: true,
		walRetryWake:    make(chan struct{}, 1),
		vecCheckedSeq:   map[string]uint64{},
		maintenanceWake: make(chan struct{}, 1),
		lexSessions:     map[string]*LexicalRebuildSession{},
	}
	s.vecDepleteSeq.Store(1)
	fail := func(err error) (*Store, error) { s.Close(); return nil, err }
	s.writer, err = db.Conn(ctx)
	if err != nil {
		return fail(err)
	}
	var tableCount int
	if err = s.writer.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'").Scan(&tableCount); err != nil {
		return fail(err)
	}
	if tableCount > 0 {
		var version int
		if err = s.writer.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='format'").Scan(&version); err != nil {
			return fail(errors.New("不支持的数据库格式"))
		}
		if version != schemaVersion {
			return fail(fmt.Errorf("不支持的数据库格式版本 %d（要求 sqlite_format=%d）", version, schemaVersion))
		}
		if err = verifySQLiteDomain(ctx, s.writer, options.authorityOnly); err != nil {
			var si structureIssueError
			if errors.As(err, &si) {
				return fail(fmt.Errorf("不支持的数据库格式: %w", err))
			}
			return fail(err)
		}
		// Unconditionally establish the 15s delivery lease observation window on every
		// non-empty existing store open regardless of whether HasPendingPurge is currently true.
		s.reopened = true
		s.leaseObservationReadyAt = s.now().Add(DefaultDeliveryLeaseTTL)
	}
	// 页大小与增量回收必须在新库写入表结构前确定。
	if _, err = s.writer.ExecContext(ctx, "PRAGMA page_size=16384; PRAGMA auto_vacuum=INCREMENTAL;"); err != nil {
		return fail(err)
	}
	var pageSize, vacuum int
	if err = s.writer.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil {
		return fail(err)
	}
	if err = s.writer.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&vacuum); err != nil {
		return fail(err)
	}
	if pageSize != 16384 || vacuum != 2 {
		return fail(errors.New("数据库物理格式不匹配"))
	}
	if err = configure(ctx, s.writer, 2048, false); err != nil {
		return fail(err)
	}
	if tableCount == 0 {
		instID, idErr := newInstanceID()
		if idErr != nil {
			return fail(idErr)
		}
		tx, err := s.writer.BeginTx(ctx, nil)
		if err != nil {
			return fail(err)
		}
		if _, err = tx.ExecContext(ctx, schema+originalsSchema+retrievalSchema+maintenanceSchema+organizationJobsSchema+compatSchema+deliveryLeaseSchema); err != nil {
			tx.Rollback()
			return fail(err)
		}
		if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO store_compat(key,value) VALUES
 ('storage_format',?),('asset_schema',?),('derived_schema',?),('derived_layout',?)`,
			StorageFormatV1, AssetSchemaV1, CurrentDerivedSchema, strconv.Itoa(CurrentDerivedLayout)); err != nil {
			tx.Rollback()
			return fail(err)
		}
		if _, err = tx.ExecContext(ctx, "UPDATE store_meta SET value=? WHERE key='format'", schemaVersion); err != nil {
			tx.Rollback()
			return fail(err)
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO store_meta(key,value) VALUES('instance_id',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", instID); err != nil {
			tx.Rollback()
			return fail(err)
		}
		if err = tx.Commit(); err != nil {
			return fail(err)
		}
	}
	if !options.authorityOnly {
		if _, err = s.writer.ExecContext(ctx, readCoordinatesIndex); err != nil {
			return fail(err)
		}
	}
	if options.authorityOnly {
		err = s.writer.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='run_epoch'").Scan(&s.runEpoch)
	} else {
		err = s.initializeMaintenance(ctx)
	}
	if err != nil {
		return fail(err)
	}
	if validStoreID(filepath.Base(s.directory)) {
		s.storeID = filepath.Base(s.directory)
	}
	var version int
	if err = s.writer.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='format'").Scan(&version); err != nil {
		return fail(err)
	}
	if version != schemaVersion {
		return fail(errors.New("不支持的数据库格式"))
	}
	for i := 0; i < 2; i++ {
		conn, e := db.Conn(ctx)
		if e != nil {
			return fail(e)
		}
		if e = configure(ctx, conn, 1024, true); e != nil {
			conn.Close()
			return fail(e)
		}
		s.idleReaders = append(s.idleReaders, conn)
		s.readers <- struct{}{}
	}
	s.allowMaintenanceStart = !options.paused && !options.PauseMaintenance
	if s.allowMaintenanceStart {
		s.startMaintenance()
	}
	return s, nil
}

func configure(ctx context.Context, c *sql.Conn, cacheKB int, readOnly bool) error {
	_, err := c.ExecContext(ctx, fmt.Sprintf("PRAGMA journal_mode=WAL; PRAGMA synchronous=FULL; PRAGMA secure_delete=ON; PRAGMA foreign_keys=ON; PRAGMA automatic_index=OFF; PRAGMA wal_autocheckpoint=0; PRAGMA temp_store=FILE; PRAGMA mmap_size=0; PRAGMA cache_size=-%d; PRAGMA busy_timeout=1000;", cacheKB))
	if err != nil {
		return err
	}
	if readOnly {
		_, err = c.ExecContext(ctx, "PRAGMA temp.cache_size=-128;")
	} else {
		_, err = c.ExecContext(ctx, "PRAGMA temp.cache_size=-128; CREATE TEMP TABLE IF NOT EXISTS work_keys(scope TEXT NOT NULL,digest BLOB NOT NULL,PRIMARY KEY(scope,digest)) WITHOUT ROWID;")
	}
	return err
}

func (s *Store) reader(ctx context.Context) (*readConnection, func(), error) {
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return nil, nil, errors.New("存储已关闭")
	}
	for {
		s.readerMu.Lock()
		blocked := s.draining && classOf(ctx) == ordinaryWork
		changed := s.readerChanged
		s.readerMu.Unlock()
		if blocked {
			select {
			case <-ctx.Done():
				s.mu.RUnlock()
				return nil, nil, ctx.Err()
			case <-changed:
			}
			continue
		}
		select {
		case <-s.readers:
			s.readerMu.Lock()
			c := s.idleReaders[len(s.idleReaders)-1]
			s.idleReaders = s.idleReaders[:len(s.idleReaders)-1]
			if s.draining && classOf(ctx) == ordinaryWork {
				s.idleReaders = append(s.idleReaders, c)
				s.readerMu.Unlock()
				s.readers <- struct{}{}
				continue
			}
			readCtx, cancel := context.WithCancel(ctx)
			s.activeReaders[c] = readerLease{cancel: cancel, control: classOf(ctx) == controlWork}
			s.readerMu.Unlock()
			var once sync.Once
			reader := &readConnection{Conn: c, ctx: readCtx}
			return reader, func() {
				once.Do(func() {
					if reader.settleTransaction != nil {
						reader.settleTransaction()
					}
					cancel()
					s.readerMu.Lock()
					delete(s.activeReaders, c)
					s.idleReaders = append(s.idleReaders, c)
					s.readerReleaseSeq++
					draining := s.draining
					walRetry := s.walRetryPending
					purgeRetry := s.purgeRetryPending
					s.signalReadersLocked()
					s.readerMu.Unlock()
					s.readers <- struct{}{}
					s.mu.RUnlock()
					if classOf(ctx) != maintenanceWork {
						if draining || purgeRetry || s.walBytes()+walTransactionReserve >= walOrdinary {
							s.wakeMaintenance()
						} else if walRetry {
							s.wakeWALRetry()
						}
					}
				})
			}, nil
		case <-ctx.Done():
			s.mu.RUnlock()
			return nil, nil, ctx.Err()
		}
	}
}

func (s *Store) write(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.writeTx(ctx, nil, fn)
}

// Asset publication, generation switches and changes to execution eligibility
// can make a missing vector eligible while the worker is going to sleep.
func (s *Store) writeVectorInputs(ctx context.Context, fn func(*sql.Tx) error) error {
	changed := true
	return s.writeTx(ctx, &changed, fn)
}

func (s *Store) writeTx(ctx context.Context, vectorInputsChanged *bool, fn func(*sql.Tx) error) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return errors.New("存储已关闭")
	}
	if classOf(ctx) == controlWork && seqClassOf(ctx) != seqBookkeeping && rebuildWriteOwnerOf(ctx) == "" {
		s.cancelRebuildBarrier()
	}
	if err := s.admitWrite(ctx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	if s.writeFailure != nil {
		return s.writeFailure
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	tx, err := s.writer.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var beforeChanges int64
	sc := seqClassOf(ctx)
	_ = tx.QueryRowContext(context.WithoutCancel(ctx), "SELECT total_changes()").Scan(&beforeChanges)
	depletionBefore := s.vecDepleteSeq.Load()
	if err = fn(tx); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	var afterChanges int64
	_ = tx.QueryRowContext(context.WithoutCancel(ctx), "SELECT total_changes()").Scan(&afterChanges)
	if sc == seqBusiness || sc == seqAudit {
		if afterChanges > beforeChanges {
			if _, err = tx.ExecContext(context.WithoutCancel(ctx), "INSERT INTO store_meta(key,value) VALUES('write_seq',1) ON CONFLICT(key) DO UPDATE SET value=value+1"); err != nil {
				return err
			}
			if sc == seqBusiness {
				if _, err = tx.ExecContext(context.WithoutCancel(ctx), "INSERT INTO store_meta(key,value) VALUES('business_write_seq',1) ON CONFLICT(key) DO UPDATE SET value=value+1"); err != nil {
					return err
				}
			}
		}
	}
	if err = tx.Commit(); err == nil {
		if (vectorInputsChanged != nil && *vectorInputsChanged && afterChanges > beforeChanges) || s.vecDepleteSeq.Load() != depletionBefore {
			s.NotifyBaseVectorWork()
		}
		if classOf(ctx) != maintenanceWork || afterChanges > beforeChanges {
			s.walNeedsPassive = true
		}
		s.signalOrganizationJobs()
		s.afterWrite(ctx)
		return nil
	}
	_ = s.writer.Raw(func(any) error { return driver.ErrBadConn })
	_ = s.writer.Close()
	s.writer, s.writeFailure = s.db.Conn(context.WithoutCancel(ctx))
	if s.writeFailure == nil {
		s.writeFailure = configure(context.WithoutCancel(ctx), s.writer, 2048, false)
	}
	return errors.Join(errors.New("提交结果未确认，请使用原操作身份核对回执后接续"), err, s.writeFailure)
}

func (s *Store) StoreID() string {
	if s == nil {
		return ""
	}
	return s.storeID
}

func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		s.maintenanceLifecycleMu.Lock()
		s.maintenanceStopped = true
		cancel := s.maintenanceCancel
		done := s.maintenanceDone
		s.maintenanceLifecycleMu.Unlock()
		if cancel != nil {
			cancel()
			s.cancelReaders(true)
			<-done
		}
		s.closeAllLexicalSessionsOnShutdown()
		s.setDraining(false)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.closed = true
		s.signalOrganizationJobs()
		s.readerMu.Lock()
		conns := append([]*sql.Conn(nil), s.idleReaders...)
		s.idleReaders = nil
		s.readerMu.Unlock()
		for _, c := range conns {
			if err := c.Close(); err != nil {
				s.closeErr = errors.Join(s.closeErr, err)
			}
		}
		if s.writer != nil {
			s.closeErr = errors.Join(s.closeErr, s.writer.Close())
		}
		if s.db != nil {
			s.closeErr = errors.Join(s.closeErr, s.db.Close())
		}
		if s.lock != nil {
			s.closeErr = errors.Join(s.closeErr, s.lock.Close())
		}
		if s.releaseCache != nil {
			s.releaseCache()
		}
	})
	return s.closeErr
}

// HasPendingPurge reports whether any committed purge operation is still in
// durable state='cleaning' awaiting physical erasure or copy cleanup.
func (s *Store) HasPendingPurge(ctx context.Context) (bool, error) {
	if s == nil {
		return false, errors.New("存储不可用")
	}
	ctx = workContext(ctx, controlWork)
	var pending bool
	err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM purge_operations WHERE state='cleaning')").Scan(&pending)
	})
	return pending, err
}
