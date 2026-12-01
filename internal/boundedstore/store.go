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

	"github.com/HJSunDev/ownward/internal/resourcebudget"
	_ "modernc.org/sqlite"
)

const ChunkBytes = 64 * 1024
const schemaVersion = 2

type Options struct {
	Budget                *resourcebudget.Budget
	LockPath              string
	AllowFormatUpgrade    bool
	PauseMaintenance      bool // Disables automatic background maintenance goroutine.
	DeferForgetCompletion bool
	DeferProbingMutations bool
	paused                bool      // Restore drains control cleanup before background admission.
	lease                 io.Closer // Deployment already owns the shared legacy lock.
}

type Store struct {
	db                     *sql.DB
	writer                 *sql.Conn
	readers                chan struct{}
	idleReaders            []*sql.Conn
	jobsMu                 sync.Mutex
	jobsChanged            chan struct{}
	jobsWaiters            int
	writeMu                writeGate
	vectorMu               sync.Mutex
	organizationMu         sync.Mutex
	writeFailure           error
	mu                     sync.RWMutex
	closed                 bool
	budget                 *resourcebudget.Budget
	closeOnce              sync.Once
	closeErr               error
	lock                   io.Closer
	directory              string
	path                   string
	root                   string
	storeID                string
	deferForget            atomic.Bool
	deferProbing           atomic.Bool
	onAdmittedMu           sync.Mutex
	onAdmitted             []func()
	cleanRelatedFnMu       sync.RWMutex
	cleanRelatedFn         func() error
	readerMu               sync.Mutex
	readerChanged          chan struct{}
	readerReleaseSeq       uint64
	activeReaders          map[*sql.Conn]readerLease
	draining               bool
	walRetryPending        bool
	forgetTruncatePending  bool
	walNeedsPassive        bool
	walRetryWake           chan struct{}
	vecDepleteSeq          atomic.Uint64
	vecCheckedMu           sync.Mutex
	vecCheckedSeq          map[string]uint64
	vecDepleteScanCount    atomic.Int64
	maintainRunCount       atomic.Int64
	maintenanceMu          sync.Mutex
	maintenanceBatch       writeGate
	workAdmission          workGate
	copyMu                 sync.Mutex
	copyFrozen             bool
	rebuildPauseOwner      string
	rebuildBarrierCancel   context.CancelFunc
	maintenanceWake        chan struct{}
	maintenanceLifecycleMu sync.Mutex
	maintenanceStopped     bool
	allowMaintenanceStart  bool
	maintenanceCancel      context.CancelFunc
	maintenanceDone        chan struct{}
	maintenanceErr         error
	lexSessionsMu          sync.Mutex
	lexSessions            map[string]*LexicalRebuildSession
	lexWorkspaceSeq        atomic.Uint64
	runEpoch               int64
	releaseCache           func()
}

// SetRelatedCleanup registers host/delivery material cleanup that must succeed
// before finishForget marks a forget operation complete.
func (s *Store) SetRelatedCleanup(fn func() error) {
	if s == nil {
		return
	}
	s.cleanRelatedFnMu.Lock()
	s.cleanRelatedFn = fn
	s.cleanRelatedFnMu.Unlock()
}

func (s *Store) runRelatedCleanup() error {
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

func checkIntPKQueryer(ctx context.Context, q queryer, table, col string) error {
	rows, err := q.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return err
	}
	defer rows.Close()
	matched := false
	for rows.Next() {
		var cid, notnull, pk int
		var name, kind string
		var def sql.NullString
		if err := rows.Scan(&cid, &name, &kind, &notnull, &def, &pk); err != nil {
			return err
		}
		if name == col && pk == 1 && strings.EqualFold(strings.TrimSpace(kind), "INTEGER") {
			matched = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !matched {
		return structureIssueError{msg: fmt.Sprintf("表 %s 主键形态不符合存储格式", table)}
	}
	return nil
}

func verifyFirstVersionSQLiteShape(ctx context.Context, q queryer) error {
	if hook := testInspectShapeQueryerHook; hook != nil {
		q = hook(q)
	}
	required := []string{
		"store_meta", "store_compat", "payloads", "content_chunks", "assets", "control_records",
		"lexical_documents", "lexical_payload_ids", "postings", "generations", "derived_state",
		"organizations", "organization_headers", "organization_chunks", "vectors", "vector_blocks",
		"vector_filter_pages", "graph_links", "graph_units", "owner_drafts", "organization_execution",
		"forget_operations", "upgrade_sessions", "rebuild_state",
	}
	for _, tbl := range required {
		ok, err := tableExistsQueryer(ctx, q, tbl)
		if err != nil {
			return err
		}
		if !ok {
			return structureIssueError{msg: fmt.Sprintf("缺少首版核心存储表 %s", tbl)}
		}
	}
	if err := checkIntPKQueryer(ctx, q, "organizations", "id"); err != nil {
		return err
	}
	if err := checkIntPKQueryer(ctx, q, "vector_filter_pages", "key"); err != nil {
		return err
	}
	hasBg, err := hasColumnQueryer(ctx, q, "organization_execution", "background")
	if err != nil {
		return err
	}
	if !hasBg {
		return structureIssueError{msg: "表 organization_execution 缺少首版字段 background"}
	}
	return nil
}

func verifyV2SQLiteShape(ctx context.Context, q queryer) error {
	if hook := testInspectShapeQueryerHook; hook != nil {
		q = hook(q)
	}
	required := []string{
		"store_meta", "store_compat", "storage_migration", "authority_header", "access_header",
		"payloads", "content_chunks", "assets", "asset_originals", "explicit_links",
		"source_epochs", "operation_receipts", "reclaim_jobs", "forget_operations", "forget_targets",
		"controlled_copies", "lexical_documents", "lexical_payload_ids", "postings", "generations",
		"derived_state", "organizations", "organization_headers", "organization_chunks", "dependencies",
		"vectors", "vector_blocks", "vector_filter_pages", "graph_links", "graph_units",
		"organization_execution", "rebuild_state",
	}
	for _, tbl := range required {
		ok, err := tableExistsQueryer(ctx, q, tbl)
		if err != nil {
			return err
		}
		if !ok {
			return structureIssueError{msg: fmt.Sprintf("缺少 v2 核心存储表 %s", tbl)}
		}
	}
	for _, retired := range []string{"owner_drafts", "owner_events", "access_principals", "authority_items", "control_records", "upgrade_sessions", "precomputed_vectors"} {
		ok, err := tableExistsQueryer(ctx, q, retired)
		if err != nil {
			return err
		}
		if ok {
			return structureIssueError{msg: fmt.Sprintf("v2 存储含未清退旧表 %s", retired)}
		}
	}
	if err := checkIntPKQueryer(ctx, q, "organizations", "id"); err != nil {
		return err
	}
	if err := checkIntPKQueryer(ctx, q, "vector_filter_pages", "key"); err != nil {
		return err
	}
	for _, pair := range []struct{ tbl, col string }{
		{"organization_execution", "background"},
		{"organizations", "source_epoch"},
		{"dependencies", "source_epoch"},
		{"forget_operations", "instance_id"},
		{"forget_operations", "target_hash"},
		{"forget_operations", "status"},
	} {
		ok, err := hasColumnQueryer(ctx, q, pair.tbl, pair.col)
		if err != nil {
			return err
		}
		if !ok {
			return structureIssueError{msg: fmt.Sprintf("表 %s 缺少 v2 字段 %s", pair.tbl, pair.col)}
		}
	}
	return nil
}

func verifySQLiteShapeByFormat(ctx context.Context, q queryer, version int) error {
	switch version {
	case 1:
		return verifyFirstVersionSQLiteShape(ctx, q)
	case 2:
		return verifyV2SQLiteShape(ctx, q)
	default:
		return structureIssueError{msg: fmt.Sprintf("不支持的数据库格式版本 %d", version)}
	}
}

func checkExistingSQLiteQueryer(ctx context.Context, q queryer, options Options) error {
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
		if version < MinSQLiteFormat || version > schemaVersion {
			return errors.New("不支持的数据库格式")
		}
		if version < schemaVersion && !options.AllowFormatUpgrade {
			return ErrFormatUpgradeRequired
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
		if err := verifySQLiteShapeByFormat(ctx, q, version); err != nil {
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
		checkErr = checkExistingSQLiteQueryer(ctx, conn, options)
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
INSERT OR IGNORE INTO store_meta VALUES('format',2),('operation_generation',1),('asset_epoch',1);
CREATE TABLE IF NOT EXISTS storage_migration(id TEXT PRIMARY KEY, activated INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS authority_header(singleton INTEGER PRIMARY KEY CHECK(singleton=1), data BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS payloads(
 id TEXT PRIMARY KEY, operation TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('staging','ready','published')),
 content_bytes INTEGER NOT NULL DEFAULT 0, details_bytes INTEGER NOT NULL DEFAULT 0, digest TEXT NOT NULL DEFAULT '',
 CHECK(content_bytes>=0 AND details_bytes>=0)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS content_chunks(
 payload TEXT NOT NULL REFERENCES payloads(id), part INTEGER NOT NULL, ordinal INTEGER NOT NULL,
 bytes BLOB NOT NULL CHECK(length(bytes)<=65536), PRIMARY KEY(payload,part,ordinal)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS assets(
 id TEXT PRIMARY KEY, revision INTEGER NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL,
 kind TEXT NOT NULL, payload TEXT NOT NULL REFERENCES payloads(id), deleted INTEGER NOT NULL DEFAULT 0,
 CHECK(revision>0)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS operation_receipts(
 system TEXT NOT NULL, principal TEXT NOT NULL, id TEXT NOT NULL, generation INTEGER NOT NULL,
 kind TEXT NOT NULL, digest TEXT NOT NULL, results BLOB NOT NULL,
 PRIMARY KEY(system,principal,id)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS receipt_generation ON operation_receipts(generation);
CREATE TABLE IF NOT EXISTS semantic_jobs(
 asset TEXT PRIMARY KEY REFERENCES assets(id), revision INTEGER NOT NULL, reason TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS reclaim_jobs(
 payload TEXT PRIMARY KEY REFERENCES payloads(id), reason TEXT NOT NULL) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS pending_payloads ON payloads(state,operation,id);
CREATE TABLE IF NOT EXISTS access_header(
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), system TEXT NOT NULL, revision INTEGER NOT NULL,
 deletion_epoch INTEGER NOT NULL, stopping INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS explicit_links(
 payload TEXT NOT NULL REFERENCES payloads(id), ordinal INTEGER NOT NULL,target TEXT NOT NULL,
 qualifies INTEGER NOT NULL,start_rune INTEGER NOT NULL,end_rune INTEGER NOT NULL,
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
	s := &Store{jobsChanged: make(chan struct{}), db: db, readers: make(chan struct{}, 2), idleReaders: make([]*sql.Conn, 0, 2), budget: options.Budget, lock: lock, releaseCache: releaseCache, directory: filepath.Dir(path), path: path, readerChanged: make(chan struct{}), activeReaders: map[*sql.Conn]readerLease{}, walNeedsPassive: true, walRetryWake: make(chan struct{}, 1), vecCheckedSeq: map[string]uint64{}, maintenanceWake: make(chan struct{}, 1), lexSessions: map[string]*LexicalRebuildSession{}}
	s.vecDepleteSeq.Store(1)
	s.deferForget.Store(options.DeferForgetCompletion)
	s.deferProbing.Store(options.DeferProbingMutations)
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
		if version < MinSQLiteFormat || version > schemaVersion {
			return fail(errors.New("不支持的数据库格式"))
		}
		if version < schemaVersion && !options.AllowFormatUpgrade {
			return fail(ErrFormatUpgradeRequired)
		}
		if err = verifySQLiteShapeByFormat(ctx, s.writer, version); err != nil {
			var si structureIssueError
			if errors.As(err, &si) {
				return fail(fmt.Errorf("不支持的数据库格式: %w", err))
			}
			return fail(err)
		}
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
		if _, err = tx.ExecContext(ctx, schema+originalsSchema+retrievalSchema+maintenanceSchema+organizationJobsSchema+compatSchema); err != nil {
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
	if err = s.initializeMaintenance(ctx); err != nil {
		return fail(err)
	}
	if validStoreID(filepath.Base(s.directory)) {
		s.storeID = filepath.Base(s.directory)
	}
	var version int
	if err = s.writer.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='format'").Scan(&version); err != nil {
		return fail(err)
	}
	if version != schemaVersion && !options.AllowFormatUpgrade {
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
	if s.allowMaintenanceStart && !options.DeferForgetCompletion && !options.DeferProbingMutations {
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
			return &readConnection{c, readCtx}, func() {
				once.Do(func() {
					cancel()
					s.readerMu.Lock()
					delete(s.activeReaders, c)
					s.idleReaders = append(s.idleReaders, c)
					s.readerReleaseSeq++
					draining := s.draining
					walRetry := s.walRetryPending
					forgetRetry := s.forgetTruncatePending
					s.signalReadersLocked()
					s.readerMu.Unlock()
					s.readers <- struct{}{}
					s.mu.RUnlock()
					if classOf(ctx) != maintenanceWork {
						if draining || forgetRetry || s.walBytes()+walTransactionReserve >= walOrdinary {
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
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return errors.New("存储已关闭")
	}
	if classOf(ctx) == controlWork && rebuildWriteOwnerOf(ctx) == "" {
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

func (s *Store) IsMaintenanceDeferred() bool {
	if s == nil {
		return false
	}
	return s.deferForget.Load() || s.deferProbing.Load()
}

// HasPendingForget reports whether any committed forget operation is still in
// durable state='cleaning' awaiting physical erasure or copy cleanup.
func (s *Store) HasPendingForget(ctx context.Context) (bool, error) {
	if s == nil {
		return false, errors.New("存储不可用")
	}
	ctx = workContext(ctx, controlWork)
	var pending bool
	err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM forget_operations WHERE state='cleaning')").Scan(&pending)
	})
	return pending, err
}

func (s *Store) SetOnAdmitted(fn func()) {
	if s == nil || fn == nil {
		return
	}
	s.onAdmittedMu.Lock()
	s.onAdmitted = append(s.onAdmitted, fn)
	s.onAdmittedMu.Unlock()
}

func (s *Store) EnableForgetCompletion() {
	if s == nil {
		return
	}
	wasDeferred := s.deferForget.Swap(false)
	wasProbing := s.deferProbing.Swap(false)
	if s.allowMaintenanceStart {
		s.startMaintenance()
	}
	if wasDeferred || wasProbing {
		s.wakeMaintenance()
	}
	s.onAdmittedMu.Lock()
	callbacks := append([]func(){}, s.onAdmitted...)
	s.onAdmittedMu.Unlock()
	for _, fn := range callbacks {
		fn()
	}
}
