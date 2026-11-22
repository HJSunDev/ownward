package boundedstore

import (
	"context"
	"database/sql"
	"database/sql/driver"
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
const schemaVersion = 1

type Options struct {
	Budget                      *resourcebudget.Budget
	LockPath                    string
	AllowFormatUpgrade          bool
	PauseMaintenance            bool      // Disables automatic background maintenance goroutine.
	DeferForgetCompletion       bool      // Staging/verifying/probing stores never purge sibling copies or finalize forget as complete.
	DeferProbingMutations       bool      // Probing stores suppress background maintenance and irreversible forget mutations until admitted.
	allowIsolatedNativeRecovery bool      // Allows SQLite native log recovery ONLY inside a pre-registered upgrade.json target copy.
	paused                      bool      // Restore drains control cleanup before background admission.
	lease                       io.Closer // Deployment already owns the shared legacy lock.
}

// Store 不读取旧日志；旧格式迁移与启用由交付阶段控制。
type Store struct {
	db                           *sql.DB
	writer                       *sql.Conn
	readers                      chan *sql.Conn
	jobsMu                       sync.Mutex
	jobsChanged                  chan struct{}
	jobsWaiters                  int
	writeMu                      writeGate
	vectorMu                     sync.Mutex
	organizationMu               sync.Mutex
	writeFailure                 error
	mu                           sync.RWMutex
	closed                       bool
	budget                       *resourcebudget.Budget
	closeOnce                    sync.Once
	closeErr                     error
	lock                         io.Closer
	directory                    string
	path                         string
	root                         string
	storeID                      string
	upgradeJournalMu             sync.Mutex
	upgradeSessionCancelMu       sync.Mutex
	upgradeSessionCancels        map[string]chan struct{}
	upgradeSessionBeforeCopyHook func() // test-only hook (nil in production) for deterministic forget-vs-copy race verification
	upgradeSessionAfterCopyHook  func() // test-only hook (nil in production) for deterministic post-copy revocation verification
	deferForget                  atomic.Bool
	deferProbing                 atomic.Bool
	onAdmittedMu                 sync.Mutex
	onAdmitted                   []func()
	readerMu                     sync.Mutex
	readerChanged                chan struct{}
	activeReaders                map[*sql.Conn]readerLease
	draining                     bool
	maintenanceMu                sync.Mutex
	maintenanceBatch             writeGate
	workAdmission                writeGate
	copyMu                       sync.Mutex
	copyFrozen                   bool
	rebuildPauseOwner            string
	rebuildBarrierCancel         context.CancelFunc
	maintenanceWake              chan struct{}
	maintenanceLifecycleMu       sync.Mutex
	maintenanceStopped           bool
	allowMaintenanceStart        bool
	maintenanceCancel            context.CancelFunc
	maintenanceDone              chan struct{}
	maintenanceErr               error
	lexSessionsMu                sync.Mutex
	lexSessions                  map[string]*LexicalRebuildSession
	lexWorkspaceSeq              atomic.Uint64
	runEpoch                     int64
	releaseCache                 func()
}

func tableExistsQueryer(ctx context.Context, q querier, name string) (bool, error) {
	var present bool
	err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)", name).Scan(&present)
	return present, err
}

type structureIssueError struct {
	msg string
}

func (e structureIssueError) Error() string { return e.msg }

// testInspectShapeQueryerHook is nil in production; used by fault-injection tests
// to inject transient SQLite I/O or busy errors on schema inspection queries.
var testInspectShapeQueryerHook func(queryer) queryer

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
	checkIntPK := func(table, col string) error {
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
			return structureIssueError{msg: fmt.Sprintf("表 %s 主键形态不符合首版格式", table)}
		}
		return nil
	}
	if err := checkIntPK("organizations", "id"); err != nil {
		return err
	}
	if err := checkIntPK("vector_filter_pages", "key"); err != nil {
		return err
	}
	rows, err := q.QueryContext(ctx, "PRAGMA table_info(organization_execution)")
	if err != nil {
		return err
	}
	hasBg := false
	for rows.Next() {
		var cid, notnull, pk int
		var name, kind string
		var def sql.NullString
		if err := rows.Scan(&cid, &name, &kind, &notnull, &def, &pk); err != nil {
			rows.Close()
			return err
		}
		if name == "background" {
			hasBg = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if !hasBg {
		return structureIssueError{msg: "表 organization_execution 缺少首版字段 background"}
	}
	return nil
}

func checkExistingSQLiteQueryer(ctx context.Context, q queryer, options Options) error {
	var tableCount int
	if err := q.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table'").Scan(&tableCount); err != nil {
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
			if version < schemaVersion && !options.AllowFormatUpgrade {
				return ErrFormatUpgradeRequired
			}
			return errors.New("不支持的数据库格式")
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
		if err := verifyFirstVersionSQLiteShape(ctx, q); err != nil {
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
			if options.allowIsolatedNativeRecovery {
				return nil
			}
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
		if options.allowIsolatedNativeRecovery {
			return nil
		}
		return ErrNeedsExclusiveRecovery
	}
	return checkErr
}

const schema = `
CREATE TABLE IF NOT EXISTS store_meta(key TEXT PRIMARY KEY, value INTEGER NOT NULL) WITHOUT ROWID;
INSERT OR IGNORE INTO store_meta VALUES('format',1),('operation_generation',1),('asset_epoch',1);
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
CREATE TABLE IF NOT EXISTS control_records(
 key TEXT PRIMARY KEY, revision INTEGER NOT NULL, payload TEXT NOT NULL REFERENCES payloads(id)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS semantic_jobs(
 asset TEXT PRIMARY KEY REFERENCES assets(id), revision INTEGER NOT NULL, reason TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS reclaim_jobs(
 payload TEXT PRIMARY KEY REFERENCES payloads(id), reason TEXT NOT NULL) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS pending_payloads ON payloads(state,operation,id);
CREATE TABLE IF NOT EXISTS access_header(
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), system TEXT NOT NULL, revision INTEGER NOT NULL,
 deletion_epoch INTEGER NOT NULL, frozen INTEGER NOT NULL, retired INTEGER NOT NULL, stopping INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS access_principals(
 id TEXT PRIMARY KEY, revision INTEGER NOT NULL, credential TEXT NOT NULL UNIQUE,
 permissions INTEGER NOT NULL) WITHOUT ROWID;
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
	s := &Store{jobsChanged: make(chan struct{}), db: db, readers: make(chan *sql.Conn, 2), budget: options.Budget, lock: lock, releaseCache: releaseCache, directory: filepath.Dir(path), path: path, readerChanged: make(chan struct{}), activeReaders: map[*sql.Conn]readerLease{}, maintenanceWake: make(chan struct{}, 1), lexSessions: map[string]*LexicalRebuildSession{}}
	s.deferForget.Store(options.DeferForgetCompletion)
	s.deferProbing.Store(options.DeferProbingMutations)
	fail := func(err error) (*Store, error) { s.Close(); return nil, err }
	s.writer, err = db.Conn(ctx)
	if err != nil {
		return fail(err)
	}
	var tableCount int
	if err = s.writer.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table'").Scan(&tableCount); err != nil {
		return fail(err)
	}
	if tableCount > 0 {
		var version int
		if err = s.writer.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='format'").Scan(&version); err != nil {
			return fail(errors.New("不支持的数据库格式"))
		}
		if version < MinSQLiteFormat || version > schemaVersion {
			if version < schemaVersion && !options.AllowFormatUpgrade {
				return fail(ErrFormatUpgradeRequired)
			}
			return fail(errors.New("不支持的数据库格式"))
		}
		if err = verifyFirstVersionSQLiteShape(ctx, s.writer); err != nil {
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
		tx, err := s.writer.BeginTx(ctx, nil)
		if err != nil {
			return fail(err)
		}
		if _, err = tx.ExecContext(ctx, schema+retrievalSchema+maintenanceSchema+organizationJobsSchema+ownerSchema+compatSchema); err != nil {
			tx.Rollback()
			return fail(err)
		}
		if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO store_compat(key,value) VALUES
 ('storage_format',?),('asset_schema',?),('owner_work_schema',?),('derived_schema',?),('derived_layout',?)`,
			StorageFormatV1, AssetSchemaV1, OwnerWorkSchemaV1, CurrentDerivedSchema, strconv.Itoa(CurrentDerivedLayout)); err != nil {
			tx.Rollback()
			return fail(err)
		}
		if _, err = tx.ExecContext(ctx, "UPDATE store_meta SET value=? WHERE key='format'", schemaVersion); err != nil {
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
		s.readers <- conn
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
		// Query execution writes only connection-local temporary tables. Main
		// database mutations remain exclusively behind Store.write.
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
		case c := <-s.readers:
			s.readerMu.Lock()
			if s.draining && classOf(ctx) == ordinaryWork {
				s.readerMu.Unlock()
				s.readers <- c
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
					s.signalReadersLocked()
					s.readerMu.Unlock()
					s.readers <- c
					s.mu.RUnlock()
					if classOf(ctx) != maintenanceWork && s.walBytes() >= walPassive {
						s.wakeMaintenance()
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
	// Writer lifetime is owned here; cancellation is checked by each statement
	// and before commit, so rollback finishes before the connection is reused.
	tx, err := s.writer.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var beforeChanges int64
	sc := seqClassOf(ctx)
	if sc == seqBusiness || sc == seqAudit {
		_ = tx.QueryRowContext(context.WithoutCancel(ctx), "SELECT total_changes()").Scan(&beforeChanges)
	}
	if err = fn(tx); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if sc == seqBusiness || sc == seqAudit {
		var afterChanges int64
		if _ = tx.QueryRowContext(context.WithoutCancel(ctx), "SELECT total_changes()").Scan(&afterChanges); afterChanges > beforeChanges {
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
		s.signalOrganizationJobs()
		s.afterWrite(ctx)
		return nil
	}
	// 提交结果不确定时废弃物理连接；原操作依靠耐久回执接续。
	_ = s.writer.Raw(func(any) error { return driver.ErrBadConn })
	_ = s.writer.Close()
	s.writer, s.writeFailure = s.db.Conn(context.WithoutCancel(ctx))
	if s.writeFailure == nil {
		s.writeFailure = configure(context.WithoutCancel(ctx), s.writer, 2048, false)
	}
	return errors.Join(errors.New("提交结果未确认，请使用原操作身份核对回执后接续"), err, s.writeFailure)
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
		for len(s.readers) > 0 {
			if err := (<-s.readers).Close(); err != nil {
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

// IsMaintenanceDeferred reports whether the store currently has any unadmitted
// forget-completion or probing-mutation deferral barrier active.
func (s *Store) IsMaintenanceDeferred() bool {
	if s == nil {
		return false
	}
	return s.deferForget.Load() || s.deferProbing.Load()
}

// HasPendingForget reports whether any forget operation in storage has not yet
// reached durable state='complete'.
func (s *Store) HasPendingForget(ctx context.Context) (bool, error) {
	if s == nil {
		return false, errors.New("存储不可用")
	}
	var pending bool
	err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM forget_operations WHERE state!='complete')").Scan(&pending)
	})
	return pending, err
}

// SetOnAdmitted registers a callback invoked when EnableForgetCompletion
// transitions an unadmitted probing store into the live admitted authority
// (for example, resuming upper-layer product cleanup loops).
func (s *Store) SetOnAdmitted(fn func()) {
	if s == nil || fn == nil {
		return
	}
	s.onAdmittedMu.Lock()
	s.onAdmitted = append(s.onAdmitted, fn)
	s.onAdmittedMu.Unlock()
}

// EnableForgetCompletion clears the staging/probing unadmitted barrier once
// the store is admitted as the active deployment authority, lazily starts the
// background maintenance worker if deferred during probing, wakes maintenance
// so pending forgets can drain, purge superseded copies, and finalize honestly,
// and notifies any registered upper-layer admission callbacks.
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
