package boundedstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/retrieval"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

var postingsReplace64SQL = buildPostingsInsertSQL("postings", 64, false)

type lexicalContextRow struct {
	key        [32]byte
	value      [32]byte
	lowerKey   [32]byte
	lowerValue [32]byte
}

type lexicalExpectedDigest struct {
	length  int64
	rows    int64
	h1      int64
	h2      int64
	h3      int64
	h4      int64
	ctxRows int64
	ctxH1   int64
	ctxH2   int64
}

func hashPostingEntry(term []byte, freq int64) (int64, int64, int64, int64) {
	var buf [48]byte
	if len(term) != 32 || freq <= 0 {
		buf[0] = 0xff
		copy(buf[1:33], term)
		binary.LittleEndian.PutUint64(buf[40:48], uint64(freq))
		sum := sha256.Sum256(buf[:])
		return int64(binary.LittleEndian.Uint32(sum[0:4])) | 1,
			int64(binary.LittleEndian.Uint32(sum[4:8])) | 1,
			int64(binary.LittleEndian.Uint32(sum[8:12])) | 1,
			int64(binary.LittleEndian.Uint32(sum[12:16])) | 1
	}
	copy(buf[0:32], term)
	binary.LittleEndian.PutUint64(buf[32:40], uint64(freq))
	sum := sha256.Sum256(buf[:40])
	return int64(binary.LittleEndian.Uint32(sum[0:4])),
		int64(binary.LittleEndian.Uint32(sum[4:8])),
		int64(binary.LittleEndian.Uint32(sum[8:12])),
		int64(binary.LittleEndian.Uint32(sum[12:16]))
}

func hashContextEntry(ordinal int, key, value, lowerKey, lowerValue []byte) (int64, int64) {
	h := sha256.New()
	var ordBuf [8]byte
	binary.LittleEndian.PutUint64(ordBuf[:], uint64(ordinal))
	_, _ = h.Write(ordBuf[:])
	_, _ = h.Write(key)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(value)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(lowerKey)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(lowerValue)
	sum := h.Sum(nil)
	return int64(binary.LittleEndian.Uint32(sum[0:4])),
		int64(binary.LittleEndian.Uint32(sum[4:8]))
}

func isLexicalWorkspaceFilename(name string) bool {
	if !strings.HasPrefix(name, "lexical-rebuild-") {
		return false
	}
	rest := strings.TrimPrefix(name, "lexical-rebuild-")
	return rest != "" && strings.Trim(rest, "0123456789") == ""
}

// testLexicalWorkspaceAfterRegisterHook is nil in production; used by tests to
// exercise maintenance while a session is registered in staging_owners before
// its scratch SQLite file is created on disk.
var testLexicalWorkspaceAfterRegisterHook func()

// testLexicalWorkspaceAfterAggregateHook is nil in production; used by tests to
// observe scratch tables after posting aggregation flushes and before final cleanup.
var testLexicalWorkspaceAfterAggregateHook func()

func clearScratchTransientTables(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	for _, q := range []string{
		"DELETE FROM expected_payloads",
		"DELETE FROM pid_accum",
		"DELETE FROM doc_terms",
	} {
		if _, e := tx.ExecContext(ctx, q); e != nil {
			_ = tx.Rollback()
			return e
		}
	}
	return tx.Commit()
}

// LexicalRebuildSession maintains bounded, store-local verification tracking
// across online corpus verification, online delta catch-up, and the brief
// write-pause barrier so corpus-wide lexical validation never repeats under the
// barrier and never mutates live rows across multi-step partial transactions.
// Its scratch SQLite workspace is registered in Store.lexSessions BEFORE its
// staging_owners row commits, gates all scratch writes to authorized live payloads
// only, cooperatively yields on pre-barrier CommitForget, reports scratch/bookkeeping
// cleanup write errors honestly, and lets same-process maintenance reconcile
// transient cleanup/bookkeeping faults without blocking forget on clean post-barrier sessions.
type LexicalRebuildSession struct {
	store          *Store
	name           string
	path           string
	startRunEpoch  uint64
	startDelEpoch  uint64
	hasEpoch       bool
	db             *sql.DB
	mu             sync.Mutex
	opCancel       context.CancelFunc
	opActive       bool
	cleanupPending bool
	evicted        bool
	closed         bool
}

func (l *LexicalRebuildSession) WasEvicted() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.evicted
}

func (l *LexicalRebuildSession) normalizeErr(err error) error {
	if err == nil {
		return nil
	}
	if l.WasEvicted() {
		return fmt.Errorf("%w: 词法重建工作库已让出以完成遗忘清理", ErrRebuildBusyRetryable)
	}
	return err
}

func (l *LexicalRebuildSession) markScratchCleanupPending() {
	if l == nil {
		return
	}
	l.mu.Lock()
	if !l.closed {
		l.cleanupPending = true
	}
	l.mu.Unlock()
	l.store.wakeMaintenance()
}

func (l *LexicalRebuildSession) clearScratchCleanupPending() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.cleanupPending = false
	l.mu.Unlock()
}

func (l *LexicalRebuildSession) tryRetryScratchCleanup(ctx context.Context) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	if l.closed || l.evicted || !l.cleanupPending || l.opActive || l.db == nil {
		l.mu.Unlock()
		return false
	}
	opCtx, cancel := context.WithCancel(ctx)
	l.opActive = true
	l.opCancel = cancel
	db := l.db
	l.mu.Unlock()

	err := clearScratchTransientTables(opCtx, db)
	cancel()

	l.mu.Lock()
	l.opCancel = nil
	l.opActive = false
	if err == nil {
		l.cleanupPending = false
	}
	l.mu.Unlock()
	return err == nil
}

func (l *LexicalRebuildSession) beginOp(ctx context.Context) (context.Context, func(), error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.evicted {
		return nil, nil, fmt.Errorf("%w: 词法重建工作库已让出以完成遗忘清理", ErrRebuildBusyRetryable)
	}
	if l.closed {
		return nil, nil, errors.New("词法重建工作库已关闭")
	}
	if l.opActive {
		return nil, nil, errors.New("词法重建工作库操作进行中")
	}
	opCtx, cancel := context.WithCancel(ctx)
	l.opActive = true
	l.opCancel = cancel
	return opCtx, func() {
		cancel()
		l.mu.Lock()
		l.opCancel = nil
		l.opActive = false
		l.mu.Unlock()
	}, nil
}

func (s *Store) NewLexicalRebuildSession(ctx context.Context) (*LexicalRebuildSession, error) {
	name := fmt.Sprintf("lexical-rebuild-%d%06d", time.Now().UnixNano(), s.lexWorkspaceSeq.Add(1))
	path := filepath.Join(s.directory, name)

	sess := &LexicalRebuildSession{
		store: s,
		name:  name,
		path:  path,
	}
	// Register in s.lexSessions BEFORE inserting staging_owners so same-process
	// maintenance always distinguishes an in-creation live session from a closed
	// session whose bookkeeping DELETE failed.
	s.lexSessionsMu.Lock()
	if s.lexSessions == nil {
		s.lexSessions = map[string]*LexicalRebuildSession{}
	}
	s.lexSessions[name] = sess
	s.lexSessionsMu.Unlock()

	var startRunEpoch, startDelEpoch uint64
	if err := s.write(withBookkeepingSeq(ctx), func(tx *sql.Tx) error {
		if e := tx.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='run_epoch'").Scan(&startRunEpoch); e != nil {
			return e
		}
		if e := tx.QueryRowContext(ctx, "SELECT "+currentDeletionEpochSQL).Scan(&startDelEpoch); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "INSERT INTO staging_owners(kind,id,epoch) VALUES('lexical_workspace',?,?)", name, startRunEpoch); e != nil {
			return e
		}
		sess.mu.Lock()
		sess.startRunEpoch = startRunEpoch
		sess.startDelEpoch = startDelEpoch
		sess.hasEpoch = true
		sess.mu.Unlock()
		return nil
	}); err != nil {
		s.lexSessionsMu.Lock()
		delete(s.lexSessions, name)
		s.lexSessionsMu.Unlock()
		return nil, err
	}

	if hook := testLexicalWorkspaceAfterRegisterHook; hook != nil {
		hook()
	}

	sess.mu.Lock()
	if sess.evicted || sess.closed {
		sess.mu.Unlock()
		_ = sess.releasePhysicalAndBookkeep(ctx, true, false)
		return nil, fmt.Errorf("%w: 词法重建工作库已让出以完成遗忘清理", ErrRebuildBusyRetryable)
	}
	sess.mu.Unlock()

	db, err := sql.Open("sqlite", filepath.ToSlash(path))
	if err != nil {
		_ = sess.releasePhysicalAndBookkeep(ctx, false, false)
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err := db.ExecContext(ctx, `
		PRAGMA journal_mode=OFF;
		PRAGMA synchronous=OFF;
		PRAGMA temp_store=MEMORY;
		PRAGMA cache_size=-1024;
		CREATE TABLE expected_payloads(
			payload TEXT PRIMARY KEY,
			asset TEXT NOT NULL,
			revision INTEGER NOT NULL,
			pid INTEGER NOT NULL DEFAULT 0,
			exp_len INTEGER NOT NULL,
			exp_rows INTEGER NOT NULL,
			exp_h1 INTEGER NOT NULL,
			exp_h2 INTEGER NOT NULL,
			exp_h3 INTEGER NOT NULL,
			exp_h4 INTEGER NOT NULL,
			exp_ctx_rows INTEGER NOT NULL,
			exp_ctx_h1 INTEGER NOT NULL,
			exp_ctx_h2 INTEGER NOT NULL,
			doc_ok INTEGER NOT NULL DEFAULT 0,
			act_rows INTEGER NOT NULL DEFAULT 0,
			act_sum_freq INTEGER NOT NULL DEFAULT 0,
			act_h1 INTEGER NOT NULL DEFAULT 0,
			act_h2 INTEGER NOT NULL DEFAULT 0,
			act_h3 INTEGER NOT NULL DEFAULT 0,
			act_h4 INTEGER NOT NULL DEFAULT 0,
			act_ctx_rows INTEGER NOT NULL DEFAULT 0,
			act_ctx_h1 INTEGER NOT NULL DEFAULT 0,
			act_ctx_h2 INTEGER NOT NULL DEFAULT 0
		) WITHOUT ROWID;
		CREATE TABLE verified_assets(
			asset TEXT NOT NULL,
			revision INTEGER NOT NULL,
			payload TEXT NOT NULL,
			PRIMARY KEY(asset, revision, payload)
		) WITHOUT ROWID;
		CREATE TABLE pid_accum(
			pid INTEGER PRIMARY KEY,
			rows INTEGER NOT NULL,
			sum_freq INTEGER NOT NULL,
			h1 INTEGER NOT NULL,
			h2 INTEGER NOT NULL,
			h3 INTEGER NOT NULL,
			h4 INTEGER NOT NULL
		);
		CREATE TABLE doc_terms(
			term BLOB PRIMARY KEY,
			frequency INTEGER NOT NULL
		) WITHOUT ROWID;
	`); err != nil {
		_ = db.Close()
		_ = sess.releasePhysicalAndBookkeep(ctx, false, false)
		return nil, err
	}

	sess.mu.Lock()
	if sess.evicted || sess.closed {
		sess.mu.Unlock()
		_ = db.Close()
		_ = sess.releasePhysicalAndBookkeep(ctx, true, false)
		return nil, fmt.Errorf("%w: 词法重建工作库已让出以完成遗忘清理", ErrRebuildBusyRetryable)
	}
	sess.db = db
	sess.mu.Unlock()

	// If a purge barrier committed concurrently during file creation, yield immediately.
	var curDelEpoch uint64
	if vErr := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT "+currentDeletionEpochSQL).Scan(&curDelEpoch)
	}); vErr == nil && curDelEpoch > startDelEpoch {
		sess.evictForForget(ctx)
		return nil, fmt.Errorf("%w: 词法重建工作库已让出以完成遗忘清理", ErrRebuildBusyRetryable)
	}
	return sess, nil
}

func (l *LexicalRebuildSession) releasePhysicalAndBookkeep(ctx context.Context, forForget bool, onStoreShutdown bool) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	if l.opCancel != nil {
		l.opCancel()
	}
	if forForget {
		l.evicted = true
	}
	alreadyClosed := l.closed
	l.closed = true
	db := l.db
	l.mu.Unlock()

	var closeErr error
	if !alreadyClosed && db != nil {
		closeErr = db.Close()
	}
	rmErr := os.Remove(l.path)
	removed := rmErr == nil || errors.Is(rmErr, os.ErrNotExist)
	if !removed {
		closeErr = errors.Join(closeErr, rmErr)
	}

	// Unregister from active sessions AFTER closing db and attempting unlink so
	// maintenance only observes s.lexSessions[l.name]==nil once physical teardown ran.
	l.store.lexSessionsMu.Lock()
	delete(l.store.lexSessions, l.name)
	l.store.lexSessionsMu.Unlock()

	if onStoreShutdown {
		return closeErr
	}
	cleanCtx := withBookkeepingSeq(workContext(context.WithoutCancel(ctx), controlWork))
	if removed {
		bkErr := l.store.write(cleanCtx, func(tx *sql.Tx) error {
			if _, e := tx.ExecContext(cleanCtx, "DELETE FROM staging_owners WHERE kind='lexical_workspace' AND id=?", l.name); e != nil {
				return e
			}
			_, e := tx.ExecContext(cleanCtx, "DELETE FROM derived_reclaim WHERE kind='lexical_workspace' AND id=?", l.name)
			return e
		})
		if bkErr != nil {
			closeErr = errors.Join(closeErr, bkErr)
			l.store.wakeMaintenance()
		}
		return closeErr
	}
	reason := "close_busy"
	if forForget {
		reason = "forget"
	}
	bkErr := l.store.write(cleanCtx, func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(cleanCtx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) VALUES('lexical_workspace',?,?)", l.name, reason); e != nil {
			return e
		}
		_, e := tx.ExecContext(cleanCtx, "DELETE FROM staging_owners WHERE kind='lexical_workspace' AND id=?", l.name)
		return e
	})
	if bkErr != nil {
		closeErr = errors.Join(closeErr, bkErr)
	}
	l.store.wakeMaintenance()
	return closeErr
}

func (l *LexicalRebuildSession) evictForForget(ctx context.Context) {
	_ = l.releasePhysicalAndBookkeep(ctx, true, false)
}

func (l *LexicalRebuildSession) Close() error {
	return l.releasePhysicalAndBookkeep(context.Background(), false, false)
}

func (s *Store) closeAllLexicalSessionsOnShutdown() {
	s.lexSessionsMu.Lock()
	list := make([]*LexicalRebuildSession, 0, len(s.lexSessions))
	for _, sess := range s.lexSessions {
		list = append(list, sess)
	}
	s.lexSessionsMu.Unlock()
	for _, sess := range list {
		_ = sess.releasePhysicalAndBookkeep(context.Background(), false, false)
	}
}

func (s *Store) evictLexicalSessionsBeforeDelEpoch(ctx context.Context, minDelEpoch uint64) {
	s.lexSessionsMu.Lock()
	var targets []*LexicalRebuildSession
	for _, sess := range s.lexSessions {
		sess.mu.Lock()
		preBarrier := sess.hasEpoch && sess.startDelEpoch < minDelEpoch
		sess.mu.Unlock()
		if preBarrier {
			targets = append(targets, sess)
		}
	}
	s.lexSessionsMu.Unlock()
	for _, sess := range targets {
		sess.evictForForget(ctx)
	}
}

func (s *Store) hasAnyLexicalWorkspaceFileOnDisk() bool {
	if s.directory == "" {
		return false
	}
	entries, err := os.ReadDir(s.directory)
	if err != nil {
		return true
	}
	for _, entry := range entries {
		if entry.Type().IsRegular() && isLexicalWorkspaceFilename(entry.Name()) {
			return true
		}
	}
	return false
}

func (s *Store) hasPendingScratchCleanup() bool {
	s.lexSessionsMu.Lock()
	defer s.lexSessionsMu.Unlock()
	for _, sess := range s.lexSessions {
		sess.mu.Lock()
		pending := !sess.closed && !sess.evicted && sess.cleanupPending
		sess.mu.Unlock()
		if pending {
			return true
		}
	}
	return false
}

// hasBlockingDiskLexicalWorkspace reports whether any lexical-rebuild-* file on
// disk is unowned, belongs to a pre-barrier session (< curRunEpoch), or has an
// uncleaned transient scratch table write failure. Clean live post-barrier
// sessions (>= curRunEpoch) gate all scratch writes to authorized live payloads.
func (s *Store) hasBlockingDiskLexicalWorkspaceForDelEpoch(curRunEpoch, minDelEpoch uint64) bool {
	if s.hasPendingScratchCleanup() {
		return true
	}
	if s.directory == "" {
		return false
	}
	entries, err := os.ReadDir(s.directory)
	if err != nil {
		return true
	}
	s.lexSessionsMu.Lock()
	defer s.lexSessionsMu.Unlock()
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !isLexicalWorkspaceFilename(entry.Name()) {
			continue
		}
		sess := s.lexSessions[entry.Name()]
		if sess != nil {
			sess.mu.Lock()
			postBarrierClean := !sess.closed && !sess.evicted && !sess.cleanupPending && sess.hasEpoch && sess.startRunEpoch >= curRunEpoch && sess.startDelEpoch >= minDelEpoch
			sess.mu.Unlock()
			if postBarrierClean {
				continue
			}
		}
		return true
	}
	return false
}

func (s *Store) adoptOrphanLexicalWorkspaceFiles(ctx context.Context) error {
	if s.directory == "" {
		return nil
	}
	entries, err := os.ReadDir(s.directory)
	if err != nil {
		return err
	}
	var orphans []string
	s.lexSessionsMu.Lock()
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !isLexicalWorkspaceFilename(entry.Name()) {
			continue
		}
		if _, active := s.lexSessions[entry.Name()]; !active {
			orphans = append(orphans, entry.Name())
		}
	}
	s.lexSessionsMu.Unlock()
	if len(orphans) == 0 {
		return nil
	}
	var untracked []string
	if err := s.view(ctx, func(q queryer) error {
		for _, name := range orphans {
			var tracked bool
			if e := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM staging_owners WHERE kind='lexical_workspace' AND id=?) OR EXISTS(SELECT 1 FROM derived_reclaim WHERE kind='lexical_workspace' AND id=?)", name, name).Scan(&tracked); e != nil {
				return e
			}
			if !tracked {
				untracked = append(untracked, name)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if len(untracked) == 0 {
		return nil
	}
	cleanCtx := withBookkeepingSeq(workContext(ctx, controlWork))
	return s.write(cleanCtx, func(tx *sql.Tx) error {
		for _, name := range untracked {
			if _, e := tx.ExecContext(cleanCtx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) VALUES('lexical_workspace',?,'orphan_file')", name); e != nil {
				return e
			}
		}
		return nil
	})
}

func (s *Store) cleanLexicalWorkspaces(ctx context.Context) (bool, error) {
	var hasCleaningPurge bool
	var maxCleaningDelEpoch, curRunEpoch uint64
	if err := s.view(ctx, func(q queryer) error {
		if e := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM purge_operations WHERE state='cleaning'), coalesce((SELECT max(barrier_del_epoch) FROM purge_operations WHERE state='cleaning'),0)").Scan(&hasCleaningPurge, &maxCleaningDelEpoch); e != nil {
			return e
		}
		return q.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='run_epoch'").Scan(&curRunEpoch)
	}); err != nil {
		return false, err
	}
	if hasCleaningPurge {
		s.evictLexicalSessionsBeforeDelEpoch(ctx, maxCleaningDelEpoch)
	}
	if err := s.adoptOrphanLexicalWorkspaceFiles(ctx); err != nil {
		return false, err
	}

	type ownerEntry struct {
		id    string
		epoch uint64
	}
	const ownerBatchSize = 32
	var cursorEpoch uint64
	var cursorID string
	hasCursor := false
	for {
		owners := make([]ownerEntry, 0, ownerBatchSize)
		if err := s.view(ctx, func(q queryer) error {
			var rows *sql.Rows
			var e error
			if !hasCursor {
				rows, e = q.QueryContext(ctx, "SELECT id, epoch FROM staging_owners WHERE kind='lexical_workspace' ORDER BY epoch, id LIMIT ?", ownerBatchSize)
			} else {
				rows, e = q.QueryContext(ctx, "SELECT id, epoch FROM staging_owners WHERE kind='lexical_workspace' AND (epoch > ? OR (epoch = ? AND id > ?)) ORDER BY epoch, id LIMIT ?", cursorEpoch, cursorEpoch, cursorID, ownerBatchSize)
			}
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var o ownerEntry
				if sErr := rows.Scan(&o.id, &o.epoch); sErr != nil {
					return sErr
				}
				owners = append(owners, o)
			}
			return rows.Err()
		}); err != nil {
			return false, err
		}
		if len(owners) == 0 {
			break
		}
		last := owners[len(owners)-1]
		cursorEpoch, cursorID, hasCursor = last.epoch, last.id, true
		for _, o := range owners {
			s.lexSessionsMu.Lock()
			activeSess := s.lexSessions[o.id]
			s.lexSessionsMu.Unlock()
			if activeSess != nil {
				if hasCleaningPurge {
					activeSess.mu.Lock()
					preBarrier := activeSess.hasEpoch && activeSess.startDelEpoch < maxCleaningDelEpoch
					activeSess.mu.Unlock()
					if preBarrier {
						activeSess.evictForForget(ctx)
						return true, nil
					}
				}
				if activeSess.tryRetryScratchCleanup(ctx) {
					return true, nil
				}
				continue
			}
			removed := true
			if isLexicalWorkspaceFilename(o.id) {
				rmErr := os.Remove(filepath.Join(s.directory, o.id))
				removed = rmErr == nil || errors.Is(rmErr, os.ErrNotExist)
			}
			cleanCtx := withBookkeepingSeq(workContext(ctx, controlWork))
			if removed {
				if err := s.write(cleanCtx, func(tx *sql.Tx) error {
					if _, e := tx.ExecContext(cleanCtx, "DELETE FROM staging_owners WHERE kind='lexical_workspace' AND id=?", o.id); e != nil {
						return e
					}
					_, e := tx.ExecContext(cleanCtx, "DELETE FROM derived_reclaim WHERE kind='lexical_workspace' AND id=?", o.id)
					return e
				}); err != nil {
					return false, err
				}
				return true, nil
			}
			if err := s.write(cleanCtx, func(tx *sql.Tx) error {
				if _, e := tx.ExecContext(cleanCtx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) VALUES('lexical_workspace',?,'abandoned_locked')", o.id); e != nil {
					return e
				}
				_, e := tx.ExecContext(cleanCtx, "DELETE FROM staging_owners WHERE kind='lexical_workspace' AND id=?", o.id)
				return e
			}); err != nil {
				return false, err
			}
			return true, nil
		}
		if len(owners) < ownerBatchSize {
			break
		}
	}

	var reclaimIDs []string
	if err := s.view(ctx, func(q queryer) error {
		rows, e := q.QueryContext(ctx, "SELECT id FROM derived_reclaim WHERE kind='lexical_workspace' ORDER BY id LIMIT 16")
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if sErr := rows.Scan(&id); sErr != nil {
				return sErr
			}
			reclaimIDs = append(reclaimIDs, id)
		}
		return rows.Err()
	}); err != nil {
		return false, err
	}
	for _, id := range reclaimIDs {
		if isLexicalWorkspaceFilename(id) {
			s.lexSessionsMu.Lock()
			activeSess := s.lexSessions[id]
			s.lexSessionsMu.Unlock()
			if activeSess != nil {
				if hasCleaningPurge {
					activeSess.mu.Lock()
					preBarrier := activeSess.hasEpoch && activeSess.startDelEpoch < maxCleaningDelEpoch
					activeSess.mu.Unlock()
					if preBarrier {
						activeSess.evictForForget(ctx)
					} else {
						continue
					}
				} else {
					continue
				}
			}
			rmErr := os.Remove(filepath.Join(s.directory, id))
			if rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				continue
			}
		}
		cleanCtx := withBookkeepingSeq(workContext(ctx, controlWork))
		if err := s.write(cleanCtx, func(tx *sql.Tx) error {
			if _, e := tx.ExecContext(cleanCtx, "DELETE FROM staging_owners WHERE kind='lexical_workspace' AND id=?", id); e != nil {
				return e
			}
			_, e := tx.ExecContext(cleanCtx, "DELETE FROM derived_reclaim WHERE kind='lexical_workspace' AND id=?", id)
			return e
		}); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

func (s *Store) hasBlockingLexicalWorkspacesForDelEpoch(ctx context.Context, barrierDelEpoch uint64) (bool, error) {
	var curRunEpoch uint64
	if err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='run_epoch'").Scan(&curRunEpoch)
	}); err != nil {
		return true, err
	}
	s.evictLexicalSessionsBeforeDelEpoch(ctx, barrierDelEpoch)
	if err := s.adoptOrphanLexicalWorkspaceFiles(ctx); err != nil {
		return true, err
	}
	for {
		more, err := s.cleanLexicalWorkspaces(ctx)
		if err != nil {
			return true, err
		}
		if !more {
			break
		}
	}
	var dbBlocking bool
	if err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM staging_owners WHERE kind='lexical_workspace' AND epoch<?) OR EXISTS(SELECT 1 FROM derived_reclaim WHERE kind='lexical_workspace')", curRunEpoch).Scan(&dbBlocking)
	}); err != nil {
		return true, err
	}
	if dbBlocking || s.hasBlockingDiskLexicalWorkspaceForDelEpoch(curRunEpoch, barrierDelEpoch) {
		return true, nil
	}
	return false, nil
}

// A missing payload midway through a read can surface as a parser or EOF error.
func (s *Store) classifyLexicalRead(ctx context.Context, id string, revision uint64, payload string, cause error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var current bool
	err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM searchable_assets WHERE id=? AND revision=? AND payload=?)", id, revision, payload).Scan(&current)
	})
	if err != nil {
		return err
	}
	if !current {
		return ErrNotFound
	}
	if errors.Is(cause, ErrNotFound) {
		return errors.New("现行资产缺少应有载荷")
	}
	return cause
}

func (s *Store) extractAuthoritativeLexical(ctx context.Context, scratchDB *sql.DB, assetID string, revision uint64, payloadID string) (count int64, ctxRows []lexicalContextRow, termCounts map[[32]byte]int64, didSpill bool, failure error) {
	defer func(inputScratch *sql.DB) {
		if failure != nil {
			failure = s.classifyLexicalRead(ctx, assetID, revision, payloadID, failure)
			if inputScratch != nil {
				if _, err := inputScratch.ExecContext(context.WithoutCancel(ctx), "DELETE FROM doc_terms"); err != nil {
					failure = err
				}
			}
		}
	}(scratchDB)
	var detailsBytes int64
	err := s.view(ctx, func(q queryer) error {
		e := q.QueryRowContext(ctx, "SELECT details_bytes FROM payloads WHERE id=?", payloadID).Scan(&detailsBytes)
		if errors.Is(e, sql.ErrNoRows) {
			return ErrNotFound
		}
		return e
	})
	if err != nil {
		return 0, nil, nil, false, err
	}

	var length int64
	terms := make(map[[32]byte]int64, 256)
	spilled := false
	flushSpill := func() error {
		if len(terms) == 0 {
			return nil
		}
		tx, e := scratchDB.BeginTx(ctx, nil)
		if e != nil {
			return e
		}
		stmt, e := tx.PrepareContext(ctx, "INSERT INTO doc_terms(term,frequency) VALUES(?,?) ON CONFLICT(term) DO UPDATE SET frequency=frequency+excluded.frequency")
		if e != nil {
			_ = tx.Rollback()
			return e
		}
		for t, freq := range terms {
			tCopy := make([]byte, 32)
			copy(tCopy, t[:])
			if _, e = stmt.ExecContext(ctx, tCopy, freq); e != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				return e
			}
		}
		_ = stmt.Close()
		if e = tx.Commit(); e != nil {
			return e
		}
		clear(terms)
		return nil
	}

	var lazySess *LexicalRebuildSession
	defer func() {
		if lazySess != nil {
			_ = lazySess.Close()
		}
	}()

	visit := func(d [32]byte) error {
		if e := ctx.Err(); e != nil {
			return e
		}
		length++
		terms[d]++
		if len(terms) >= 4096 {
			if scratchDB == nil {
				var sErr error
				lazySess, sErr = s.NewLexicalRebuildSession(ctx)
				if sErr != nil {
					return sErr
				}
				scratchDB = lazySess.db
			}
			if !spilled {
				if _, e := scratchDB.ExecContext(ctx, "DELETE FROM doc_terms"); e != nil {
					return e
				}
				spilled = true
			}
			return flushSpill()
		}
		return nil
	}

	if err = retrieval.VisitTermDigests(strings.NewReader(assetID), visit); err != nil {
		return 0, nil, nil, false, err
	}
	r0, err := s.openSelectedPart(ctx, assetID, revision, payloadID, 0, true)
	if err != nil {
		return 0, nil, nil, false, err
	}
	err = retrieval.VisitTermDigests(r0, visit)
	_ = r0.Close()
	if err != nil {
		return 0, nil, nil, false, err
	}

	var contexts []lexicalContextRow
	if detailsBytes > 2 && detailsBytes <= 16*1024 {
		r1, oErr := s.openSelectedPart(ctx, assetID, revision, payloadID, 1, true)
		if oErr != nil {
			return 0, nil, nil, false, oErr
		}
		rawDetails, readErr := io.ReadAll(io.LimitReader(r1, 16*1024+1))
		_ = r1.Close()
		if readErr != nil {
			return 0, nil, nil, false, readErr
		}
		if int64(len(rawDetails)) <= 16*1024 {
			var parsed struct {
				Contexts          []domain.Context          `json:"contexts"`
				ExplicitRelations []domain.ExplicitRelation `json:"explicit_relations"`
			}
			if jErr := json.Unmarshal(rawDetails, &parsed); jErr == nil {
				contexts = make([]lexicalContextRow, 0, len(parsed.Contexts))
				for _, c := range parsed.Contexts {
					if e := retrieval.VisitTermDigests(strings.NewReader(c.Key), visit); e != nil {
						return 0, nil, nil, false, e
					}
					if e := retrieval.VisitTermDigests(strings.NewReader(c.Value), visit); e != nil {
						return 0, nil, nil, false, e
					}
					kd, e := foldDigest(strings.NewReader(c.Key))
					if e != nil {
						return 0, nil, nil, false, e
					}
					vd, e := foldDigest(strings.NewReader(c.Value))
					if e != nil {
						return 0, nil, nil, false, e
					}
					lk, e := lowerDigest(strings.NewReader(c.Key))
					if e != nil {
						return 0, nil, nil, false, e
					}
					lv, e := lowerDigest(strings.NewReader(c.Value))
					if e != nil {
						return 0, nil, nil, false, e
					}
					contexts = append(contexts, lexicalContextRow{key: kd, value: vd, lowerKey: lk, lowerValue: lv})
				}
				for _, rel := range parsed.ExplicitRelations {
					if e := retrieval.VisitTermDigests(strings.NewReader(rel.Type), visit); e != nil {
						return 0, nil, nil, false, e
					}
					if e := retrieval.VisitTermDigests(strings.NewReader(rel.TargetID), visit); e != nil {
						return 0, nil, nil, false, e
					}
				}
				if spilled {
					if err = flushSpill(); err != nil {
						return 0, nil, nil, false, err
					}
				}
				return length, contexts, terms, spilled, nil
			}
		}
	}

	if detailsBytes > 2 {
		r1, oErr := s.openSelectedPart(ctx, assetID, revision, payloadID, 1, true)
		if oErr != nil {
			return 0, nil, nil, false, oErr
		}
		doc, pErr := streamjson.Parse(ctx, s.directory, r1, resourcebudget.FromContext(ctx, s.budget), 256*resourcebudget.MiB)
		_ = r1.Close()
		if pErr != nil {
			return 0, nil, nil, false, pErr
		}
		defer doc.Close()
		for _, field := range []string{"contexts", "explicit_relations"} {
			node, ok, fErr := doc.Root().Field(field)
			if fErr != nil {
				return 0, nil, nil, false, fErr
			}
			if !ok || node.Kind == 'n' {
				continue
			}
			keys := []string{"key", "value"}
			if field == "explicit_relations" {
				keys = []string{"type", "target_id"}
			}
			cursor := node.Children()
			for {
				item, e := cursor.Next()
				if e == io.EOF {
					break
				}
				if e != nil {
					return 0, nil, nil, false, e
				}
				for _, key := range keys {
					n, kOK, kErr := item.Field(key)
					if kErr != nil {
						return 0, nil, nil, false, kErr
					}
					if !kOK {
						continue
					}
					nr, oErr := n.Open(ctx)
					if oErr != nil {
						return 0, nil, nil, false, oErr
					}
					vErr := retrieval.VisitTermDigests(nr, visit)
					_ = nr.Close()
					if vErr != nil {
						return 0, nil, nil, false, vErr
					}
				}
				if field == "contexts" {
					keyNode, _, _ := item.Field("key")
					valNode, _, _ := item.Field("value")
					kd, e := foldNode(ctx, keyNode)
					if e != nil {
						return 0, nil, nil, false, e
					}
					vd, e := foldNode(ctx, valNode)
					if e != nil {
						return 0, nil, nil, false, e
					}
					lk, e := lowerNode(ctx, keyNode)
					if e != nil {
						return 0, nil, nil, false, e
					}
					lv, e := lowerNode(ctx, valNode)
					if e != nil {
						return 0, nil, nil, false, e
					}
					contexts = append(contexts, lexicalContextRow{key: kd, value: vd, lowerKey: lk, lowerValue: lv})
				}
			}
		}
	}
	if spilled {
		if err = flushSpill(); err != nil {
			return 0, nil, nil, false, err
		}
	}
	return length, contexts, terms, spilled, nil
}

func (s *Store) acquireLexicalRebuildBudget(ctx context.Context, bytes int64) (func(), error) {
	b := resourcebudget.FromContext(ctx, s.budget)
	if rebuildWriteOwnerOf(ctx) != "" || ctx.Value(foregroundKey{}) == s {
		return b.Acquire(ctx, bytes, false)
	}
	return b.AcquireBackground(ctx, bytes)
}

func (s *Store) computePayloadExpectedDigest(ctx context.Context, scratchDB *sql.DB, assetID string, revision uint64, payloadID string) (lexicalExpectedDigest, error) {
	release, err := s.acquireLexicalRebuildBudget(ctx, 512*1024)
	if err != nil {
		return lexicalExpectedDigest{}, err
	}
	defer release()

	length, contexts, terms, spilled, err := s.extractAuthoritativeLexical(ctx, scratchDB, assetID, revision, payloadID)
	if err != nil {
		return lexicalExpectedDigest{}, err
	}
	var out lexicalExpectedDigest
	out.length = length
	out.ctxRows = int64(len(contexts))
	for i, c := range contexts {
		ch1, ch2 := hashContextEntry(i, c.key[:], c.value[:], c.lowerKey[:], c.lowerValue[:])
		out.ctxH1 += ch1
		out.ctxH2 += ch2
	}
	if !spilled {
		out.rows = int64(len(terms))
		for t, freq := range terms {
			h1, h2, h3, h4 := hashPostingEntry(t[:], freq)
			out.h1 += h1
			out.h2 += h2
			out.h3 += h3
			out.h4 += h4
		}
		return out, nil
	}
	rows, err := scratchDB.QueryContext(ctx, "SELECT term, frequency FROM doc_terms")
	if err != nil {
		return lexicalExpectedDigest{}, err
	}
	for rows.Next() {
		var t []byte
		var freq int64
		if err := rows.Scan(&t, &freq); err != nil {
			_ = rows.Close()
			return lexicalExpectedDigest{}, err
		}
		out.rows++
		h1, h2, h3, h4 := hashPostingEntry(t, freq)
		out.h1 += h1
		out.h2 += h2
		out.h3 += h3
		out.h4 += h4
	}
	rErr := rows.Err()
	_ = rows.Close()
	if rErr != nil {
		return lexicalExpectedDigest{}, rErr
	}
	if _, dErr := scratchDB.ExecContext(ctx, "DELETE FROM doc_terms"); dErr != nil {
		return lexicalExpectedDigest{}, dErr
	}
	return out, nil
}

// repairPayloadLexicalAtomic computes the authoritative lexical index for a live
// asset outside any write lock and swaps lexical_documents, lexical_contexts,
// and postings inside a SINGLE SQLite write transaction so mid-repair failures
// roll back completely without degrading preexisting live postings or length.
func (s *Store) repairPayloadLexicalAtomic(ctx context.Context, scratchDB *sql.DB, assetID string, revision uint64, payloadStr string) error {
	if err := s.CheckAccess(ctx); err != nil {
		return err
	}
	release, err := s.acquireLexicalRebuildBudget(ctx, 512*1024)
	if err != nil {
		return err
	}
	defer release()

	var ownSession *LexicalRebuildSession
	if scratchDB == nil {
		ownSession, err = s.NewLexicalRebuildSession(ctx)
		if err != nil {
			return err
		}
		defer ownSession.Close()
		scratchDB = ownSession.db
	}

	length, contexts, terms, spilled, err := s.extractAuthoritativeLexical(ctx, scratchDB, assetID, revision, payloadStr)
	if err != nil {
		return err
	}

	type termFreq struct {
		term [32]byte
		freq int64
	}
	var sortedTerms []termFreq
	if !spilled {
		sortedTerms = make([]termFreq, 0, len(terms))
		for t, freq := range terms {
			sortedTerms = append(sortedTerms, termFreq{term: t, freq: freq})
		}
		slices.SortFunc(sortedTerms, func(a, b termFreq) int {
			return bytes.Compare(a.term[:], b.term[:])
		})
	}

	wErr := s.write(ctx, func(tx *sql.Tx) error {
		if e := checkAccess(ctx, tx); e != nil {
			return e
		}
		var curPayload string
		if e := tx.QueryRowContext(ctx, "SELECT payload FROM searchable_assets WHERE id=? AND revision=?", assetID, revision).Scan(&curPayload); e != nil {
			if errors.Is(e, sql.ErrNoRows) {
				return ErrNotFound
			}
			return e
		}
		if curPayload != payloadStr {
			return ErrNotFound
		}

		var prevLength int64
		prevDocValid := false
		var prevAsset string
		if dErr := tx.QueryRowContext(ctx, "SELECT asset, length FROM lexical_documents WHERE payload=?", payloadStr).Scan(&prevAsset, &prevLength); dErr == nil {
			prevDocValid = prevAsset == assetID && prevLength >= 0
		} else if !errors.Is(dErr, sql.ErrNoRows) {
			return dErr
		}

		if _, e := tx.ExecContext(ctx, "INSERT INTO lexical_documents(payload,asset,length) VALUES(?,?,?) ON CONFLICT(payload) DO UPDATE SET asset=excluded.asset,length=excluded.length", payloadStr, assetID, length); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "INSERT INTO lexical_payload_ids(payload) VALUES(?) ON CONFLICT(payload) DO NOTHING", payloadStr); e != nil {
			return e
		}
		var pid int64
		if e := tx.QueryRowContext(ctx, "SELECT id FROM lexical_payload_ids WHERE payload=?", payloadStr).Scan(&pid); e != nil {
			return e
		}

		if _, e := tx.ExecContext(ctx, "DELETE FROM lexical_contexts WHERE payload=?", payloadStr); e != nil {
			return e
		}
		for ord, c := range contexts {
			if _, e := tx.ExecContext(ctx, "INSERT INTO lexical_contexts(payload,ordinal,key,value,lower_key,lower_value) VALUES(?,?,?,?,?,?)", payloadStr, ord, c.key[:], c.value[:], c.lowerKey[:], c.lowerValue[:]); e != nil {
				return e
			}
		}

		if _, e := tx.ExecContext(ctx, "DELETE FROM postings WHERE payload=?", pid); e != nil {
			return e
		}

		argsBuf := make([]any, 0, 64*3)
		flushSlice := func(items []termFreq) error {
			i := 0
			for i+64 <= len(items) {
				argsBuf = argsBuf[:0]
				for _, item := range items[i : i+64] {
					tCopy := make([]byte, 32)
					copy(tCopy, item.term[:])
					argsBuf = append(argsBuf, tCopy, pid, item.freq)
				}
				if _, e := tx.ExecContext(ctx, postingsReplace64SQL, argsBuf...); e != nil {
					return e
				}
				i += 64
			}
			rem := len(items) - i
			if rem > 0 {
				argsBuf = argsBuf[:0]
				for _, item := range items[i:] {
					tCopy := make([]byte, 32)
					copy(tCopy, item.term[:])
					argsBuf = append(argsBuf, tCopy, pid, item.freq)
				}
				if _, e := tx.ExecContext(ctx, buildPostingsInsertSQL("postings", rem, false), argsBuf...); e != nil {
					return e
				}
			}
			return nil
		}

		if !spilled {
			if e := flushSlice(sortedTerms); e != nil {
				return e
			}
		} else {
			rows, qErr := scratchDB.QueryContext(ctx, "SELECT term, frequency FROM doc_terms ORDER BY term")
			if qErr != nil {
				return qErr
			}
			chunk := make([]termFreq, 0, 64)
			for rows.Next() {
				var t []byte
				var freq int64
				if sErr := rows.Scan(&t, &freq); sErr != nil {
					_ = rows.Close()
					return sErr
				}
				var tf termFreq
				copy(tf.term[:], t)
				tf.freq = freq
				chunk = append(chunk, tf)
				if len(chunk) == 64 {
					if fErr := flushSlice(chunk); fErr != nil {
						_ = rows.Close()
						return fErr
					}
					chunk = chunk[:0]
				}
			}
			rErr := rows.Err()
			_ = rows.Close()
			if rErr != nil {
				return rErr
			}
			if len(chunk) > 0 {
				if fErr := flushSlice(chunk); fErr != nil {
					return fErr
				}
			}
		}

		if !prevDocValid {
			if _, e := tx.ExecContext(ctx, "UPDATE lexical_stats SET documents=documents+1, terms=max(0,terms+?) WHERE singleton=1", length); e != nil {
				return e
			}
		} else if prevLength != length {
			if _, e := tx.ExecContext(ctx, "UPDATE lexical_stats SET terms=max(0,terms+?) WHERE singleton=1", length-prevLength); e != nil {
				return e
			}
		}
		return nil
	})
	if spilled {
		if _, dErr := scratchDB.ExecContext(context.WithoutCancel(ctx), "DELETE FROM doc_terms"); dErr != nil && wErr == nil {
			wErr = dErr
		}
	}
	return wErr
}

func (s *Store) ensureAssetLexicalExact(ctx context.Context, scratchDB *sql.DB, assetID string, revision uint64, payloadStr string) error {
	exp, err := s.computePayloadExpectedDigest(ctx, scratchDB, assetID, revision, payloadStr)
	if err != nil {
		return err
	}
	var match bool
	err = s.view(ctx, func(q queryer) error {
		var dbAsset string
		var dbLen int64
		if e := q.QueryRowContext(ctx, "SELECT asset, length FROM lexical_documents WHERE payload=?", payloadStr).Scan(&dbAsset, &dbLen); e != nil {
			if errors.Is(e, sql.ErrNoRows) {
				return nil
			}
			return e
		}
		if dbAsset != assetID || dbLen != exp.length {
			return nil
		}
		var pid int64
		if e := q.QueryRowContext(ctx, "SELECT id FROM lexical_payload_ids WHERE payload=?", payloadStr).Scan(&pid); e != nil {
			if errors.Is(e, sql.ErrNoRows) {
				return nil
			}
			return e
		}
		cRows, e := q.QueryContext(ctx, "SELECT ordinal, key, value, lower_key, lower_value FROM lexical_contexts WHERE payload=? ORDER BY ordinal", payloadStr)
		if e != nil {
			return e
		}
		var actCtxRows, actCtxH1, actCtxH2 int64
		expectedOrd := 0
		ordMismatch := false
		for cRows.Next() {
			var ord int
			var k, v, lk, lv []byte
			if sErr := cRows.Scan(&ord, &k, &v, &lk, &lv); sErr != nil {
				_ = cRows.Close()
				return sErr
			}
			if ord != expectedOrd {
				ordMismatch = true
			}
			expectedOrd++
			actCtxRows++
			ch1, ch2 := hashContextEntry(ord, k, v, lk, lv)
			actCtxH1 += ch1
			actCtxH2 += ch2
		}
		cErr := cRows.Err()
		_ = cRows.Close()
		if cErr != nil {
			return cErr
		}
		if ordMismatch || actCtxRows != exp.ctxRows || actCtxH1 != exp.ctxH1 || actCtxH2 != exp.ctxH2 {
			return nil
		}

		pRows, e := q.QueryContext(ctx, "SELECT term, frequency FROM postings WHERE payload=?", pid)
		if e != nil {
			return e
		}
		var actRows, actSumFreq, actH1, actH2, actH3, actH4 int64
		for pRows.Next() {
			var term []byte
			var freq int64
			if sErr := pRows.Scan(&term, &freq); sErr != nil {
				_ = pRows.Close()
				return sErr
			}
			actRows++
			actSumFreq += freq
			h1, h2, h3, h4 := hashPostingEntry(term, freq)
			actH1 += h1
			actH2 += h2
			actH3 += h3
			actH4 += h4
		}
		pErr := pRows.Err()
		_ = pRows.Close()
		if pErr != nil {
			return pErr
		}
		if actRows == exp.rows && actSumFreq == exp.length && actH1 == exp.h1 && actH2 == exp.h2 && actH3 == exp.h3 && actH4 == exp.h4 {
			match = true
		}
		return nil
	})
	if err != nil || match {
		return err
	}
	return s.repairPayloadLexicalAtomic(ctx, scratchDB, assetID, revision, payloadStr)
}

func (l *LexicalRebuildSession) VerifyAndRepairOnline(parentCtx context.Context) (retErr error) {
	ctx, endOp, err := l.beginOp(parentCtx)
	if err != nil {
		return err
	}
	defer func() {
		endOp()
		retErr = l.normalizeErr(retErr)
	}()

	s := l.store
	if err := s.CheckAccess(ctx); err != nil {
		return err
	}
	if err := clearScratchTransientTables(ctx, l.db); err != nil {
		l.markScratchCleanupPending()
		return err
	}
	l.clearScratchCleanupPending()

	cleaned := false
	defer func() {
		if !cleaned {
			if cErr := clearScratchTransientTables(context.WithoutCancel(parentCtx), l.db); cErr != nil {
				l.markScratchCleanupPending()
				if retErr == nil {
					retErr = cErr
				}
			}
		}
	}()

	type liveAssetRow struct {
		id           string
		revision     uint64
		payload      string
		contentBytes int64
		detailsBytes int64
		digest       string
	}
	reusableTerms := make(map[[32]byte]int64, 512)
	computeInMemoryDigest := func(assetID string, part0, part1 []byte) (lexicalExpectedDigest, bool, error) {
		clear(reusableTerms)
		var out lexicalExpectedDigest
		visit := func(d [32]byte) error {
			out.length++
			reusableTerms[d]++
			return nil
		}
		if err := retrieval.VisitTermDigests(strings.NewReader(assetID), visit); err != nil {
			return out, false, err
		}
		if err := retrieval.VisitTermDigests(bytes.NewReader(part0), visit); err != nil {
			return out, false, err
		}
		if len(part1) > 2 {
			var parsed struct {
				Contexts          []domain.Context          `json:"contexts"`
				ExplicitRelations []domain.ExplicitRelation `json:"explicit_relations"`
			}
			if jErr := json.Unmarshal(part1, &parsed); jErr != nil {
				return out, false, nil
			}
			out.ctxRows = int64(len(parsed.Contexts))
			for ord, c := range parsed.Contexts {
				if err := retrieval.VisitTermDigests(strings.NewReader(c.Key), visit); err != nil {
					return out, false, err
				}
				if err := retrieval.VisitTermDigests(strings.NewReader(c.Value), visit); err != nil {
					return out, false, err
				}
				kd, err := foldDigest(strings.NewReader(c.Key))
				if err != nil {
					return out, false, err
				}
				vd, err := foldDigest(strings.NewReader(c.Value))
				if err != nil {
					return out, false, err
				}
				lk, err := lowerDigest(strings.NewReader(c.Key))
				if err != nil {
					return out, false, err
				}
				lv, err := lowerDigest(strings.NewReader(c.Value))
				if err != nil {
					return out, false, err
				}
				ch1, ch2 := hashContextEntry(ord, kd[:], vd[:], lk[:], lv[:])
				out.ctxH1 += ch1
				out.ctxH2 += ch2
			}
			for _, rel := range parsed.ExplicitRelations {
				if err := retrieval.VisitTermDigests(strings.NewReader(rel.Type), visit); err != nil {
					return out, false, err
				}
				if err := retrieval.VisitTermDigests(strings.NewReader(rel.TargetID), visit); err != nil {
					return out, false, err
				}
			}
		}
		out.rows = int64(len(reusableTerms))
		for t, freq := range reusableTerms {
			h1, h2, h3, h4 := hashPostingEntry(t[:], freq)
			out.h1 += h1
			out.h2 += h2
			out.h3 += h3
			out.h4 += h4
		}
		return out, true, nil
	}

	cursor := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var batch []liveAssetRow
		err := s.view(ctx, func(q queryer) error {
			rows, e := q.QueryContext(ctx, `SELECT a.id, a.revision, a.payload, p.content_bytes, p.details_bytes,p.digest
				FROM searchable_assets a
				JOIN payloads p ON p.id = a.payload
				WHERE a.id>? ORDER BY a.id LIMIT 64`, cursor)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var r liveAssetRow
				if sErr := rows.Scan(&r.id, &r.revision, &r.payload, &r.contentBytes, &r.detailsBytes, &r.digest); sErr != nil {
					return sErr
				}
				batch = append(batch, r)
			}
			return rows.Err()
		})
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			break
		}
		type computedRow struct {
			liveAssetRow
			exp lexicalExpectedDigest
		}
		computed := make([]computedRow, 0, len(batch))

		// Group small payloads (<=32 KiB content, <=16 KiB details) in sub-batches of 16 (< 768 KiB total).
		var smallGroup []liveAssetRow
		flushSmallGroup := func() error {
			if len(smallGroup) == 0 {
				return nil
			}
			rel, aErr := s.acquireLexicalRebuildBudget(ctx, 1024*1024)
			if aErr != nil {
				return aErr
			}
			defer rel()
			type partsBuf struct {
				part0 []byte
				part1 []byte
			}
			byPayload := make(map[string]*partsBuf, len(smallGroup))
			args := make([]any, len(smallGroup))
			var ph strings.Builder
			for i, item := range smallGroup {
				if i > 0 {
					ph.WriteByte(',')
				}
				ph.WriteByte('?')
				args[i] = item.payload
				byPayload[item.payload] = &partsBuf{}
			}
			qErr := s.view(ctx, func(q queryer) error {
				rows, e := q.QueryContext(ctx, "SELECT payload, part, bytes FROM content_chunks WHERE payload IN ("+ph.String()+") ORDER BY payload, part, ordinal", args...)
				if e != nil {
					return e
				}
				defer rows.Close()
				for rows.Next() {
					var p string
					var part int
					var b []byte
					if sErr := rows.Scan(&p, &part, &b); sErr != nil {
						return sErr
					}
					if buf := byPayload[p]; buf != nil {
						if part == 0 {
							buf.part0 = append(buf.part0, b...)
						} else if part == 1 {
							buf.part1 = append(buf.part1, b...)
						}
					}
				}
				return rows.Err()
			})
			if qErr != nil {
				return qErr
			}
			for _, r := range smallGroup {
				buf := byPayload[r.payload]
				if buf != nil && int64(len(buf.part0)) == r.contentBytes && int64(len(buf.part1)) == r.detailsBytes {
					if len(r.digest) == 64 && !strings.EqualFold(fmt.Sprintf("%x", sha256.Sum256(buf.part0)), r.digest) {
						e := s.classifyLexicalRead(ctx, r.id, r.revision, r.payload, errors.New("现行内容摘要不符"))
						if errors.Is(e, ErrNotFound) {
							continue
						}
						return e
					}
					exp, ok, dErr := computeInMemoryDigest(r.id, buf.part0, buf.part1)
					if dErr != nil {
						dErr = s.classifyLexicalRead(ctx, r.id, r.revision, r.payload, dErr)
						if errors.Is(dErr, ErrNotFound) {
							continue
						}
						return dErr
					}
					if ok {
						computed = append(computed, computedRow{liveAssetRow: r, exp: exp})
						continue
					}
				}
				exp, cErr := s.computePayloadExpectedDigest(ctx, l.db, r.id, r.revision, r.payload)
				if errors.Is(cErr, ErrNotFound) {
					continue
				}
				if cErr != nil {
					return cErr
				}
				computed = append(computed, computedRow{liveAssetRow: r, exp: exp})
			}
			smallGroup = smallGroup[:0]
			return nil
		}

		for _, r := range batch {
			if err := ctx.Err(); err != nil {
				return err
			}
			if r.contentBytes <= 32*1024 && r.detailsBytes <= 16*1024 {
				smallGroup = append(smallGroup, r)
				if len(smallGroup) == 16 {
					if err := flushSmallGroup(); err != nil {
						return err
					}
				}
				continue
			}
			if err := flushSmallGroup(); err != nil {
				return err
			}
			exp, cErr := s.computePayloadExpectedDigest(ctx, l.db, r.id, r.revision, r.payload)
			if errors.Is(cErr, ErrNotFound) {
				continue
			}
			if cErr != nil {
				return cErr
			}
			computed = append(computed, computedRow{liveAssetRow: r, exp: exp})
		}
		if err := flushSmallGroup(); err != nil {
			return err
		}
		if len(computed) > 0 {
			tx, bErr := l.db.BeginTx(ctx, nil)
			if bErr != nil {
				return bErr
			}
			stmt, pErr := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO expected_payloads(
				payload, asset, revision, exp_len, exp_rows, exp_h1, exp_h2, exp_h3, exp_h4, exp_ctx_rows, exp_ctx_h1, exp_ctx_h2
			) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`)
			if pErr != nil {
				_ = tx.Rollback()
				return pErr
			}
			for _, c := range computed {
				if _, e := stmt.ExecContext(ctx, c.payload, c.id, c.revision, c.exp.length, c.exp.rows, c.exp.h1, c.exp.h2, c.exp.h3, c.exp.h4, c.exp.ctxRows, c.exp.ctxH1, c.exp.ctxH2); e != nil {
					_ = stmt.Close()
					_ = tx.Rollback()
					return e
				}
			}
			_ = stmt.Close()
			if cErr := tx.Commit(); cErr != nil {
				return cErr
			}
		}
		cursor = batch[len(batch)-1].id
	}

	// Sequential scan of lexical_documents + lexical_payload_ids.
	docCursor := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		type docRow struct {
			payload string
			asset   string
			length  int64
			pid     int64
		}
		var docs []docRow
		err := s.view(ctx, func(q queryer) error {
			rows, e := q.QueryContext(ctx, `SELECT d.payload, d.asset, d.length, coalesce(i.id, 0)
				FROM lexical_documents d
				LEFT JOIN lexical_payload_ids i ON i.payload = d.payload
				WHERE d.payload > ? ORDER BY d.payload LIMIT 2048`, docCursor)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var dr docRow
				if sErr := rows.Scan(&dr.payload, &dr.asset, &dr.length, &dr.pid); sErr != nil {
					return sErr
				}
				docs = append(docs, dr)
			}
			return rows.Err()
		})
		if err != nil {
			return err
		}
		if len(docs) == 0 {
			break
		}
		tx, bErr := l.db.BeginTx(ctx, nil)
		if bErr != nil {
			return bErr
		}
		stmt, pErr := tx.PrepareContext(ctx, "UPDATE expected_payloads SET pid=(CASE WHEN asset=? AND exp_len=? AND ?>0 THEN ? ELSE 0 END), doc_ok=(CASE WHEN asset=? AND exp_len=? AND ?>0 THEN 1 ELSE 0 END) WHERE payload=?")
		if pErr != nil {
			_ = tx.Rollback()
			return pErr
		}
		for _, dr := range docs {
			if _, e := stmt.ExecContext(ctx, dr.asset, dr.length, dr.pid, dr.pid, dr.asset, dr.length, dr.pid, dr.payload); e != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				return e
			}
		}
		_ = stmt.Close()
		if cErr := tx.Commit(); cErr != nil {
			return cErr
		}
		docCursor = docs[len(docs)-1].payload
	}

	var maxPID, authPIDCount int64
	if err := l.db.QueryRowContext(ctx, "SELECT coalesce(max(pid),0), count(*) FROM expected_payloads WHERE pid > 0").Scan(&maxPID, &authPIDCount); err != nil {
		return err
	}
	const maxFastFlatPID = 32768
	useFlatAcc := authPIDCount > 0 && maxPID > 0 && maxPID <= maxFastFlatPID
	if !useFlatAcc {
		// Seed pid_accum strictly from authorized live payloads in expected_payloads so
		// flushPostAcc updates ONLY permitted live pids and NEVER writes posting stats
		// or digests of retired/forgotten payloads to the scratch SQLite database.
		if _, err := l.db.ExecContext(ctx, `INSERT OR IGNORE INTO pid_accum(pid, rows, sum_freq, h1, h2, h3, h4)
			SELECT pid, 0, 0, 0, 0, 0, 0 FROM expected_payloads WHERE pid > 0`); err != nil {
			return err
		}
	}

	// Sequential scan of lexical_contexts in primary key (payload, ordinal) order.
	ctxPayloadCursor := ""
	ctxOrdCursor := -1
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		type ctxScanRow struct {
			payload string
			ord     int
			k, v    []byte
			lk, lv  []byte
		}
		var rowsBatch []ctxScanRow
		err := s.view(ctx, func(q queryer) error {
			rows, e := q.QueryContext(ctx, `SELECT payload, ordinal, key, value, lower_key, lower_value
				FROM lexical_contexts
				WHERE (payload, ordinal) > (?, ?)
				ORDER BY payload, ordinal LIMIT 2048`, ctxPayloadCursor, ctxOrdCursor)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var r ctxScanRow
				if sErr := rows.Scan(&r.payload, &r.ord, &r.k, &r.v, &r.lk, &r.lv); sErr != nil {
					return sErr
				}
				rowsBatch = append(rowsBatch, r)
			}
			return rows.Err()
		})
		if err != nil {
			return err
		}
		if len(rowsBatch) == 0 {
			break
		}
		tx, bErr := l.db.BeginTx(ctx, nil)
		if bErr != nil {
			return bErr
		}
		stmt, pErr := tx.PrepareContext(ctx, "UPDATE expected_payloads SET act_ctx_rows=act_ctx_rows+?, act_ctx_h1=act_ctx_h1+?, act_ctx_h2=act_ctx_h2+? WHERE payload=?")
		if pErr != nil {
			_ = tx.Rollback()
			return pErr
		}
		curP := ""
		var cCount, cH1, cH2 int64
		flushCtx := func() error {
			if curP == "" {
				return nil
			}
			_, e := stmt.ExecContext(ctx, cCount, cH1, cH2, curP)
			return e
		}
		for _, r := range rowsBatch {
			if r.payload != curP {
				if e := flushCtx(); e != nil {
					_ = stmt.Close()
					_ = tx.Rollback()
					return e
				}
				curP = r.payload
				cCount, cH1, cH2 = 0, 0, 0
			}
			h1, h2 := hashContextEntry(r.ord, r.k, r.v, r.lk, r.lv)
			cCount++
			cH1 += h1
			cH2 += h2
		}
		if e := flushCtx(); e != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			return e
		}
		_ = stmt.Close()
		if cErr := tx.Commit(); cErr != nil {
			return cErr
		}
		last := rowsBatch[len(rowsBatch)-1]
		ctxPayloadCursor = last.payload
		ctxOrdCursor = last.ord
	}

	if useFlatAcc {
		postRelease, err := s.acquireLexicalRebuildBudget(ctx, 2048*1024)
		if err != nil {
			return err
		}
		type flatPostAcc struct {
			rows, sumFreq  int64
			h1, h2, h3, h4 int64
			permitted      bool
		}
		flatAcc := make([]flatPostAcc, int(maxPID)+1)
		pRows, pErr := l.db.QueryContext(ctx, "SELECT pid FROM expected_payloads WHERE pid > 0")
		if pErr != nil {
			postRelease()
			return pErr
		}
		for pRows.Next() {
			var pid int64
			if sErr := pRows.Scan(&pid); sErr != nil {
				_ = pRows.Close()
				postRelease()
				return sErr
			}
			if pid > 0 && pid <= maxPID {
				flatAcc[pid].permitted = true
			}
		}
		if rErr := pRows.Err(); rErr != nil {
			_ = pRows.Close()
			postRelease()
			return rErr
		}
		_ = pRows.Close()

		var lastTerm []byte
		var lastPID int64
		hasCursor := false
		for {
			if err := ctx.Err(); err != nil {
				postRelease()
				return err
			}
			batchRows := 0
			var nextTerm []byte
			var nextPID int64
			err := s.view(ctx, func(q queryer) error {
				var rows *sql.Rows
				var e error
				if !hasCursor {
					rows, e = q.QueryContext(ctx, "SELECT term, payload, frequency FROM postings ORDER BY term, payload LIMIT 32768")
				} else {
					rows, e = q.QueryContext(ctx, "SELECT term, payload, frequency FROM postings WHERE (term, payload) > (?, ?) ORDER BY term, payload LIMIT 32768", lastTerm, lastPID)
				}
				if e != nil {
					return e
				}
				defer rows.Close()
				for rows.Next() {
					var term []byte
					var pid, freq int64
					if sErr := rows.Scan(&term, &pid, &freq); sErr != nil {
						return sErr
					}
					batchRows++
					nextTerm = append(nextTerm[:0], term...)
					nextPID = pid
					if pid > 0 && pid <= maxPID && flatAcc[pid].permitted {
						h1, h2, h3, h4 := hashPostingEntry(term, freq)
						acc := &flatAcc[pid]
						acc.rows++
						acc.sumFreq += freq
						acc.h1 += h1
						acc.h2 += h2
						acc.h3 += h3
						acc.h4 += h4
					}
				}
				return rows.Err()
			})
			if err != nil {
				postRelease()
				return err
			}
			if batchRows == 0 {
				break
			}
			lastTerm = append(lastTerm[:0], nextTerm...)
			lastPID = nextPID
			hasCursor = true
		}

		tx, bErr := l.db.BeginTx(ctx, nil)
		if bErr != nil {
			postRelease()
			return bErr
		}
		stmt, pErr := tx.PrepareContext(ctx, "INSERT INTO pid_accum(pid, rows, sum_freq, h1, h2, h3, h4) VALUES(?,?,?,?,?,?,?)")
		if pErr != nil {
			_ = tx.Rollback()
			postRelease()
			return pErr
		}
		for pid := int64(1); pid <= maxPID; pid++ {
			acc := &flatAcc[pid]
			if !acc.permitted {
				continue
			}
			if _, e := stmt.ExecContext(ctx, pid, acc.rows, acc.sumFreq, acc.h1, acc.h2, acc.h3, acc.h4); e != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				postRelease()
				return e
			}
		}
		_ = stmt.Close()
		if cErr := tx.Commit(); cErr != nil {
			postRelease()
			return cErr
		}
		flatAcc = nil
		postRelease()
	} else if authPIDCount > 0 {
		// Sequential scan of postings in primary key (term, payload) order — keeps up to
		// 4,096 INTEGER PRIMARY KEY accumulators (~320 KiB within 512 KiB budget) in memory
		// before spilling to pid_accum, eliminating per-batch secondary index updates.
		postRelease, err := s.acquireLexicalRebuildBudget(ctx, 512*1024)
		if err != nil {
			return err
		}
		var lastTerm []byte
		var lastPID int64
		hasCursor := false
		type postAcc struct {
			rows, sumFreq  int64
			h1, h2, h3, h4 int64
		}
		accByPID := make(map[int64]*postAcc, 1024)
		flushPostAcc := func() error {
			if len(accByPID) == 0 {
				return nil
			}
			tx, bErr := l.db.BeginTx(ctx, nil)
			if bErr != nil {
				return bErr
			}
			stmt, pErr := tx.PrepareContext(ctx, `UPDATE pid_accum SET
				rows = rows + ?,
				sum_freq = sum_freq + ?,
				h1 = h1 + ?,
				h2 = h2 + ?,
				h3 = h3 + ?,
				h4 = h4 + ?
				WHERE pid = ?`)
			if pErr != nil {
				_ = tx.Rollback()
				return pErr
			}
			for pid, acc := range accByPID {
				if _, e := stmt.ExecContext(ctx, acc.rows, acc.sumFreq, acc.h1, acc.h2, acc.h3, acc.h4, pid); e != nil {
					_ = stmt.Close()
					_ = tx.Rollback()
					return e
				}
			}
			_ = stmt.Close()
			if cErr := tx.Commit(); cErr != nil {
				return cErr
			}
			clear(accByPID)
			return nil
		}
		for {
			if err := ctx.Err(); err != nil {
				postRelease()
				return err
			}
			batchRows := 0
			var nextTerm []byte
			var nextPID int64
			err := s.view(ctx, func(q queryer) error {
				var rows *sql.Rows
				var e error
				if !hasCursor {
					rows, e = q.QueryContext(ctx, "SELECT term, payload, frequency FROM postings ORDER BY term, payload LIMIT 4096")
				} else {
					rows, e = q.QueryContext(ctx, "SELECT term, payload, frequency FROM postings WHERE (term, payload) > (?, ?) ORDER BY term, payload LIMIT 4096", lastTerm, lastPID)
				}
				if e != nil {
					return e
				}
				defer rows.Close()
				for rows.Next() {
					var term []byte
					var pid, freq int64
					if sErr := rows.Scan(&term, &pid, &freq); sErr != nil {
						return sErr
					}
					batchRows++
					nextTerm = append(nextTerm[:0], term...)
					nextPID = pid
					h1, h2, h3, h4 := hashPostingEntry(term, freq)
					acc := accByPID[pid]
					if acc == nil {
						acc = &postAcc{}
						accByPID[pid] = acc
					}
					acc.rows++
					acc.sumFreq += freq
					acc.h1 += h1
					acc.h2 += h2
					acc.h3 += h3
					acc.h4 += h4
				}
				return rows.Err()
			})
			if err != nil {
				postRelease()
				return err
			}
			if batchRows == 0 {
				break
			}
			if len(accByPID) >= 4096 {
				if fErr := flushPostAcc(); fErr != nil {
					postRelease()
					return fErr
				}
			}
			lastTerm = append(lastTerm[:0], nextTerm...)
			lastPID = nextPID
			hasCursor = true
		}
		if fErr := flushPostAcc(); fErr != nil {
			postRelease()
			return fErr
		}
		postRelease()
	}

	if hook := testLexicalWorkspaceAfterAggregateHook; hook != nil {
		hook()
	}

	const cleanCondSQL = `e.doc_ok=1 AND e.pid>0
		AND coalesce(a.rows,0)=e.exp_rows AND coalesce(a.sum_freq,0)=e.exp_len
		AND coalesce(a.h1,0)=e.exp_h1 AND coalesce(a.h2,0)=e.exp_h2 AND coalesce(a.h3,0)=e.exp_h3 AND coalesce(a.h4,0)=e.exp_h4
		AND e.act_ctx_rows=e.exp_ctx_rows AND e.act_ctx_h1=e.exp_ctx_h1 AND e.act_ctx_h2=e.exp_ctx_h2`

	if _, err := l.db.ExecContext(ctx, `INSERT OR IGNORE INTO verified_assets(asset, revision, payload)
		SELECT e.asset, e.revision, e.payload
		FROM expected_payloads e
		LEFT JOIN pid_accum a ON a.pid = e.pid
		WHERE `+cleanCondSQL); err != nil {
		return err
	}

	// Consume dirty assets in bounded 128-row pages from scratch SQLite (O(1) heap).
	dirtyCursor := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		dirtyRows, qErr := l.db.QueryContext(ctx, `SELECT e.asset, e.revision, e.payload
			FROM expected_payloads e
			LEFT JOIN pid_accum a ON a.pid = e.pid
			WHERE NOT (`+cleanCondSQL+`) AND e.asset > ?
			ORDER BY e.asset LIMIT 128`, dirtyCursor)
		if qErr != nil {
			return qErr
		}
		var dirtyPage []liveAssetRow
		for dirtyRows.Next() {
			var r liveAssetRow
			if sErr := dirtyRows.Scan(&r.id, &r.revision, &r.payload); sErr != nil {
				_ = dirtyRows.Close()
				return sErr
			}
			dirtyPage = append(dirtyPage, r)
		}
		dErr := dirtyRows.Err()
		_ = dirtyRows.Close()
		if dErr != nil {
			return dErr
		}
		if len(dirtyPage) == 0 {
			break
		}
		for _, r := range dirtyPage {
			if err := ctx.Err(); err != nil {
				return err
			}
			if rErr := s.repairPayloadLexicalAtomic(parentCtx, l.db, r.id, r.revision, r.payload); rErr != nil {
				if l.WasEvicted() {
					return fmt.Errorf("%w: 词法重建工作库已让出以完成遗忘清理", ErrRebuildBusyRetryable)
				}
				if errors.Is(rErr, ErrNotFound) {
					continue
				}
				return rErr
			}
			if _, iErr := l.db.ExecContext(ctx, "INSERT OR IGNORE INTO verified_assets(asset, revision, payload) VALUES(?,?,?)", r.id, r.revision, r.payload); iErr != nil {
				return iErr
			}
		}
		dirtyCursor = dirtyPage[len(dirtyPage)-1].id
	}

	cleaned = true
	if err := clearScratchTransientTables(ctx, l.db); err != nil {
		l.markScratchCleanupPending()
		return err
	}
	l.clearScratchCleanupPending()
	return s.pruneOrphanLexicalData(parentCtx)
}

type lexicalAssetVersion struct {
	id       string
	revision uint64
	payload  string
}

func (l *LexicalRebuildSession) scanUnverifiedLiveAssets(ctx context.Context, limit int) ([]lexicalAssetVersion, int, error) {
	var out []lexicalAssetVersion
	total := 0
	cursor := ""
	checkStmt, err := l.db.PrepareContext(ctx, "SELECT EXISTS(SELECT 1 FROM verified_assets WHERE asset=? AND revision=? AND payload=?)")
	if err != nil {
		return nil, 0, err
	}
	defer checkStmt.Close()

	for {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		var page []lexicalAssetVersion
		err := l.store.view(ctx, func(q queryer) error {
			rows, e := q.QueryContext(ctx, `SELECT id, revision, payload FROM searchable_assets a
				WHERE a.id>? ORDER BY a.id LIMIT 2048`, cursor)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var it lexicalAssetVersion
				if sErr := rows.Scan(&it.id, &it.revision, &it.payload); sErr != nil {
					return sErr
				}
				page = append(page, it)
			}
			return rows.Err()
		})
		if err != nil {
			return nil, 0, err
		}
		if len(page) == 0 {
			break
		}
		for _, it := range page {
			var ok bool
			if qErr := checkStmt.QueryRowContext(ctx, it.id, it.revision, it.payload).Scan(&ok); qErr != nil {
				return nil, 0, qErr
			}
			if !ok {
				total++
				if len(out) < limit {
					out = append(out, it)
				}
			}
		}
		cursor = page[len(page)-1].id
	}
	return out, total, nil
}

// CatchUpOnline verifies at most one bounded batch and counts the remaining
// work against current payload identities. Concurrent replacements are seen on the next pass.
func (l *LexicalRebuildSession) CatchUpOnline(parentCtx context.Context) (rem int, retErr error) {
	ctx, endOp, err := l.beginOp(parentCtx)
	if err != nil {
		return 0, err
	}
	defer func() {
		endOp()
		retErr = l.normalizeErr(retErr)
	}()

	items, total, err := l.scanUnverifiedLiveAssets(ctx, 256)
	if err != nil {
		return 0, err
	}
	if total == 0 {
		return 0, l.store.pruneOrphanLexicalDataMode(ctx, false)
	}
	for _, it := range items {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if err := l.verifySelectedVersion(ctx, it); err != nil {
			return 0, err
		}
	}
	_, remaining, err := l.scanUnverifiedLiveAssets(ctx, 1)
	if err == nil && remaining == 0 {
		err = l.store.pruneOrphanLexicalDataMode(ctx, false)
	}
	return remaining, err
}

func (l *LexicalRebuildSession) verifySelectedVersion(ctx context.Context, it lexicalAssetVersion) error {
	if e := l.store.ensureAssetLexicalExact(ctx, l.db, it.id, it.revision, it.payload); e != nil {
		if l.WasEvicted() {
			return fmt.Errorf("%w: 词法重建工作库已让出以完成遗忘清理", ErrRebuildBusyRetryable)
		}
		if errors.Is(e, ErrNotFound) {
			return nil
		}
		if _, dErr := l.db.ExecContext(context.WithoutCancel(ctx), "DELETE FROM doc_terms"); dErr != nil {
			l.markScratchCleanupPending()
		}
		return e
	}
	if _, e := l.db.ExecContext(ctx, "INSERT OR IGNORE INTO verified_assets(asset, revision, payload) VALUES(?,?,?)", it.id, it.revision, it.payload); e != nil {
		return e
	}
	return nil
}
