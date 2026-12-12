package boundedstore

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/retrieval"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

var postingsInsert64SQL = buildPostingsInsertSQL("postings", 64, true)
var postingsStageInsert64SQL = buildPostingsInsertSQL("seed_postings_stage", 64, false)

func buildPostingsInsertSQL(table string, rows int, upsert bool) string {
	var b strings.Builder
	b.Grow(96 + rows*8)
	b.WriteString("INSERT INTO ")
	b.WriteString(table)
	b.WriteString(" VALUES")
	for i := 0; i < rows; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString("(?,?,?)")
	}
	if upsert {
		b.WriteString(" ON CONFLICT(term,payload) DO UPDATE SET frequency=frequency+excluded.frequency")
	}
	return b.String()
}

type Ranked struct {
	ID      string
	Score   float64
	Signals []string
}

func (s *Store) openPayloadPart(ctx context.Context, payload string, part int) (io.ReadCloser, error) {
	return &stagedPartReader{store: s, ctx: ctx, payload: payload, part: part}, nil
}

// Staged payloads are immutable while their caller builds postings. Release
// each short read before posting writes, so WAL draining cannot wait on itself.
type stagedPartReader struct {
	store   *Store
	ctx     context.Context
	payload string
	part    int
	ordinal int64
	buffer  []byte
	closed  bool
}

func (r *stagedPartReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.closed {
		return 0, io.EOF
	}
	if e := r.ctx.Err(); e != nil {
		return 0, e
	}
	if len(r.buffer) == 0 {
		e := r.store.view(r.ctx, func(q queryer) error {
			return q.QueryRowContext(r.ctx, "SELECT bytes FROM content_chunks WHERE payload=? AND part=? AND ordinal=?", r.payload, r.part, r.ordinal).Scan(&r.buffer)
		})
		if errors.Is(e, sql.ErrNoRows) {
			return 0, io.EOF
		}
		if e != nil {
			return 0, e
		}
		r.ordinal++
	}
	n := copy(p, r.buffer)
	r.buffer = r.buffer[n:]
	return n, nil
}
func (r *stagedPartReader) Close() error { r.closed = true; r.buffer = nil; return nil }

// prepareLexical builds an invisible posting version. Publish switches its
// pointer and corpus statistics in the same transaction as the source asset.
func (s *Store) prepareLexical(ctx context.Context, p Staged, id string) error {
	intact, err := s.isPayloadLexicalIntact(ctx, p.ID, id, true)
	if err != nil || intact {
		return err
	}
	return s.buildPayloadLexical(ctx, p.ID, id, false)
}

func (s *Store) countPayloadContexts(ctx context.Context, payloadID string) (int, error) {
	r, err := s.openPayloadPart(ctx, payloadID, 1)
	if err != nil {
		return 0, err
	}
	doc, err := streamjson.Parse(ctx, s.directory, r, resourcebudget.FromContext(ctx, s.budget), 256*resourcebudget.MiB)
	r.Close()
	if err != nil {
		return 0, err
	}
	defer doc.Close()
	node, ok, err := doc.Root().Field("contexts")
	if err != nil || !ok || node.Kind == 'n' {
		return 0, err
	}
	cursor := node.Children()
	count := 0
	for {
		_, e := cursor.Next()
		if e == io.EOF {
			return count, nil
		}
		if e != nil {
			return 0, e
		}
		count++
	}
}

func (s *Store) isPayloadLexicalIntact(ctx context.Context, payloadID, assetID string, strictAssetMismatch bool) (bool, error) {
	var intact bool
	var detailsBytes int64
	var actualCtxCount int
	var needsCtxParse bool
	err := s.view(ctx, func(q queryer) error {
		var asset string
		var length int64
		e := q.QueryRowContext(ctx, "SELECT asset,length FROM lexical_documents WHERE payload=?", payloadID).Scan(&asset, &length)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		if asset != assetID {
			if strictAssetMismatch {
				return errors.New("词法版本与资产不一致")
			}
			return nil
		}
		if length < 0 {
			return nil
		}
		var pid int64
		if e = q.QueryRowContext(ctx, "SELECT id FROM lexical_payload_ids WHERE payload=?", payloadID).Scan(&pid); e != nil {
			if errors.Is(e, sql.ErrNoRows) {
				return nil
			}
			return e
		}
		var sumFreq, rowCount int64
		var hasInvalid bool
		if e = q.QueryRowContext(ctx, "SELECT coalesce(sum(frequency),0), count(*), EXISTS(SELECT 1 FROM postings WHERE payload=? AND (length(term)<>32 OR frequency<=0)) FROM postings WHERE payload=?", pid, pid).Scan(&sumFreq, &rowCount, &hasInvalid); e != nil {
			return e
		}
		if hasInvalid || sumFreq != length || (length > 0 && rowCount == 0) || (length == 0 && rowCount > 0) {
			return nil
		}
		if e = q.QueryRowContext(ctx, "SELECT details_bytes FROM payloads WHERE id=?", payloadID).Scan(&detailsBytes); e != nil {
			if errors.Is(e, sql.ErrNoRows) {
				return nil
			}
			return e
		}
		if e = q.QueryRowContext(ctx, "SELECT count(*) FROM lexical_contexts WHERE payload=?", payloadID).Scan(&actualCtxCount); e != nil {
			return e
		}
		if detailsBytes <= 2 {
			intact = actualCtxCount == 0
			return nil
		}
		needsCtxParse = true
		return nil
	})
	if err != nil || !needsCtxParse {
		return intact, err
	}
	expectedCtx, err := s.countPayloadContexts(ctx, payloadID)
	if err != nil {
		return false, err
	}
	return actualCtxCount == expectedCtx, nil
}

// EnsureAssetLexical verifies and, if missing or mismatched, atomically rebuilds
// the deterministic lexical index for a single live authoritative asset. Corpus-wide
// rebuilds use LexicalRebuildSession so online sequential scans avoid repeating
// per-document postings lookups inside the write-pause barrier.
func (s *Store) EnsureAssetLexical(ctx context.Context, assetID string, revision uint64) error {
	if err := s.CheckAccess(ctx); err != nil {
		return err
	}
	var payloadID string
	if err := s.view(ctx, func(q queryer) error {
		e := q.QueryRowContext(ctx, "SELECT payload FROM searchable_assets WHERE id=? AND revision=?", assetID, revision).Scan(&payloadID)
		if errors.Is(e, sql.ErrNoRows) {
			return ErrNotFound
		}
		return e
	}); err != nil {
		return err
	}
	return s.ensureAssetLexicalExact(ctx, nil, assetID, revision, payloadID)
}

func (s *Store) buildPayloadLexical(ctx context.Context, payloadStr, id string, checkPurgeAndAccess bool) error {
	release, err := resourcebudget.FromContext(ctx, s.budget).Acquire(ctx, 512*1024, false)
	if err != nil {
		return err
	}
	defer release()
	var payloadID int64
	var newlyInsertedPayload bool
	if err = s.write(ctx, func(tx *sql.Tx) error {
		if checkPurgeAndAccess {
			if e := checkAccess(ctx, tx); e != nil {
				return e
			}
			var purged bool
			if e := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM purge_targets t JOIN purge_operations o ON o.id=t.operation WHERE t.asset=? AND o.scope='asset' AND o.state IN ('cleaning','completed'))", id).Scan(&purged); e != nil {
				return e
			}
			if purged {
				return ErrNotFound
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM lexical_contexts WHERE payload=?", payloadStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO lexical_documents VALUES(?,?,-1) ON CONFLICT(payload) DO UPDATE SET asset=excluded.asset,length=-1", payloadStr, id); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, "INSERT INTO lexical_payload_ids(payload) VALUES(?) ON CONFLICT(payload) DO NOTHING", payloadStr)
		if err != nil {
			return err
		}
		if n, rErr := res.RowsAffected(); rErr == nil && n > 0 {
			newlyInsertedPayload = true
		}
		return tx.QueryRowContext(ctx, "SELECT id FROM lexical_payload_ids WHERE payload=?", payloadStr).Scan(&payloadID)
	}); err != nil {
		return err
	}
	if !newlyInsertedPayload {
		for {
			var removed int64
			if err = s.write(ctx, func(tx *sql.Tx) error {
				r, e := tx.ExecContext(ctx, "DELETE FROM postings WHERE (term,payload) IN (SELECT term,payload FROM postings WHERE payload=? LIMIT 64)", payloadID)
				if e != nil {
					return e
				}
				removed, e = r.RowsAffected()
				return e
			}); err != nil {
				return err
			}
			if removed == 0 {
				break
			}
		}
	}
	var length int64
	batch := make(map[[32]byte]int64, 256)
	type termFreq struct {
		term [32]byte
		freq int64
	}
	var sortedBuf []termFreq
	argsBuf := make([]any, 0, 64*3)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		sortedBuf = sortedBuf[:0]
		for term, n := range batch {
			sortedBuf = append(sortedBuf, termFreq{term: term, freq: n})
		}
		slices.SortFunc(sortedBuf, func(a, b termFreq) int {
			return bytes.Compare(a.term[:], b.term[:])
		})
		err := s.write(ctx, func(tx *sql.Tx) error {
			if checkPurgeAndAccess {
				if e := checkAccess(ctx, tx); e != nil {
					return e
				}
			}
			i := 0
			for i+64 <= len(sortedBuf) {
				argsBuf = argsBuf[:0]
				for _, item := range sortedBuf[i : i+64] {
					tCopy := make([]byte, 32)
					copy(tCopy, item.term[:])
					argsBuf = append(argsBuf, tCopy, payloadID, item.freq)
				}
				if _, e := tx.ExecContext(ctx, postingsInsert64SQL, argsBuf...); e != nil {
					return e
				}
				i += 64
			}
			rem := len(sortedBuf) - i
			if rem > 0 {
				argsBuf = argsBuf[:0]
				for _, item := range sortedBuf[i:] {
					tCopy := make([]byte, 32)
					copy(tCopy, item.term[:])
					argsBuf = append(argsBuf, tCopy, payloadID, item.freq)
				}
				if _, e := tx.ExecContext(ctx, buildPostingsInsertSQL("postings", rem, true), argsBuf...); e != nil {
					return e
				}
			}
			return nil
		})
		clear(batch)
		return err
	}
	visit := func(d [32]byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		length++
		batch[d]++
		// Accumulate up to 2048 unique terms (~96 KiB within the 512 KiB budget)
		// and sort before multi-row insert to minimize SQL parses and random B-tree churn.
		if len(batch) >= 2048 {
			return flush()
		}
		return nil
	}
	if err = retrieval.VisitTermDigests(strings.NewReader(id), visit); err != nil {
		return err
	}
	r, err := s.openPayloadPart(ctx, payloadStr, 0)
	if err != nil {
		return err
	}
	err = retrieval.VisitTermDigests(r, visit)
	r.Close()
	if err != nil {
		return err
	}
	r, err = s.openPayloadPart(ctx, payloadStr, 1)
	if err != nil {
		return err
	}
	doc, err := streamjson.Parse(ctx, s.directory, r, resourcebudget.FromContext(ctx, s.budget), 256*resourcebudget.MiB)
	r.Close()
	if err != nil {
		return err
	}
	defer doc.Close()
	for _, field := range []string{"contexts", "explicit_relations"} {
		node, ok, err := doc.Root().Field(field)
		if err != nil {
			return err
		}
		if !ok || node.Kind == 'n' {
			continue
		}
		keys := []string{"key", "value"}
		if field == "explicit_relations" {
			keys = []string{"type", "target_id"}
		}
		cursor := node.Children()
		ordinal := 0
		for {
			item, e := cursor.Next()
			if e == io.EOF {
				break
			}
			if e != nil {
				return e
			}
			for _, key := range keys {
				n, ok, e := item.Field(key)
				if e != nil {
					return e
				}
				if !ok {
					continue
				}
				r, e := n.Open(ctx)
				if e != nil {
					return e
				}
				e = retrieval.VisitTermDigests(r, visit)
				r.Close()
				if e != nil {
					return e
				}
			}
			if field == "contexts" {
				key, _, _ := item.Field("key")
				value, _, _ := item.Field("value")
				kd, e := ContextDigest(ctx, key)
				if e != nil {
					return e
				}
				vd, e := ContextDigest(ctx, value)
				if e != nil {
					return e
				}
				if e = s.write(ctx, func(tx *sql.Tx) error {
					_, e := tx.ExecContext(ctx, "INSERT INTO lexical_contexts VALUES(?,?,?,?)", payloadStr, ordinal, kd[:], vd[:])
					return e
				}); e != nil {
					return e
				}
			}
			ordinal++
		}
	}
	if err = flush(); err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		if checkPurgeAndAccess {
			if e := checkAccess(ctx, tx); e != nil {
				return e
			}
			var purged bool
			if e := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM purge_targets t JOIN purge_operations o ON o.id=t.operation WHERE t.asset=? AND o.scope='asset' AND o.state IN ('cleaning','completed'))", id).Scan(&purged); e != nil {
				return e
			}
			if purged {
				_, _ = tx.ExecContext(ctx, "DELETE FROM postings WHERE payload=?", payloadID)
				_, _ = tx.ExecContext(ctx, "DELETE FROM lexical_contexts WHERE payload=?", payloadStr)
				_, _ = tx.ExecContext(ctx, "DELETE FROM lexical_documents WHERE payload=?", payloadStr)
				_, _ = tx.ExecContext(ctx, "DELETE FROM lexical_payload_ids WHERE payload=?", payloadStr)
				return ErrNotFound
			}
		}
		_, err := tx.ExecContext(ctx, "UPDATE lexical_documents SET length=? WHERE payload=?", length, payloadStr)
		return err
	})
}

func (s *Store) pruneOrphanLexicalData(ctx context.Context) error {
	return s.pruneOrphanLexicalDataMode(ctx, true)
}

func (s *Store) pruneOrphanLexicalDataMode(ctx context.Context, includeRawSkipScan bool) error {
	const allowedPayloadsSQL = `SELECT payload FROM searchable_assets
		UNION SELECT payload FROM reclaim_jobs
		UNION SELECT payload FROM scrub_payloads
		UNION SELECT id FROM payloads WHERE state IN ('staging','ready')`

	// Identify orphan payload IDs via lexical_payload_ids (+ optional O(#payloads)
	// postings_document index skip-scan online for foreign_keys=OFF corruption).
	for {
		var orphanPIDs []int64
		if err := s.view(ctx, func(q queryer) error {
			query := `SELECT id FROM lexical_payload_ids WHERE payload NOT IN (` + allowedPayloadsSQL + `) LIMIT 64`
			if includeRawSkipScan {
				query = `
				SELECT id FROM lexical_payload_ids WHERE payload NOT IN (` + allowedPayloadsSQL + `)
				UNION
				SELECT pids.p FROM (
					WITH RECURSIVE pids(p) AS (
						SELECT min(payload) FROM postings INDEXED BY postings_document
						UNION ALL
						SELECT (SELECT min(payload) FROM postings INDEXED BY postings_document WHERE payload > pids.p)
						FROM pids WHERE pids.p IS NOT NULL
					)
					SELECT p FROM pids WHERE p IS NOT NULL
				) pids
				LEFT JOIN lexical_payload_ids i ON i.id = pids.p
				WHERE i.id IS NULL
				LIMIT 64`
			}
			rows, e := q.QueryContext(ctx, query)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var pid int64
				if sErr := rows.Scan(&pid); sErr != nil {
					return sErr
				}
				orphanPIDs = append(orphanPIDs, pid)
			}
			return rows.Err()
		}); err != nil {
			return err
		}
		if len(orphanPIDs) == 0 {
			break
		}
		for _, pid := range orphanPIDs {
			for {
				var removed int64
				if err := s.write(ctx, func(tx *sql.Tx) error {
					if e := checkAccess(ctx, tx); e != nil {
						return e
					}
					r, e := tx.ExecContext(ctx, `DELETE FROM postings WHERE (term,payload) IN (
						SELECT term, payload FROM postings INDEXED BY postings_document WHERE payload=? LIMIT 256)`, pid)
					if e != nil {
						return e
					}
					removed, e = r.RowsAffected()
					return e
				}); err != nil {
					return err
				}
				if removed == 0 {
					break
				}
			}
			if err := s.write(ctx, func(tx *sql.Tx) error {
				if e := checkAccess(ctx, tx); e != nil {
					return e
				}
				_, e := tx.ExecContext(ctx, "DELETE FROM lexical_payload_ids WHERE id=? AND payload NOT IN ("+allowedPayloadsSQL+")", pid)
				return e
			}); err != nil {
				return err
			}
		}
	}

	if includeRawSkipScan {
		for {
			var orphanCtxPayloads []string
			if err := s.view(ctx, func(q queryer) error {
				rows, e := q.QueryContext(ctx, `
					WITH RECURSIVE cpayloads(p) AS (
						SELECT min(payload) FROM lexical_contexts
						UNION ALL
						SELECT (SELECT min(payload) FROM lexical_contexts WHERE payload > cpayloads.p)
						FROM cpayloads WHERE cpayloads.p IS NOT NULL
					)
					SELECT p FROM cpayloads WHERE p IS NOT NULL AND p NOT IN (`+allowedPayloadsSQL+`) LIMIT 64`)
				if e != nil {
					return e
				}
				defer rows.Close()
				for rows.Next() {
					var p string
					if sErr := rows.Scan(&p); sErr != nil {
						return sErr
					}
					orphanCtxPayloads = append(orphanCtxPayloads, p)
				}
				return rows.Err()
			}); err != nil {
				return err
			}
			if len(orphanCtxPayloads) == 0 {
				break
			}
			for _, p := range orphanCtxPayloads {
				for {
					var removed int64
					if err := s.write(ctx, func(tx *sql.Tx) error {
						if e := checkAccess(ctx, tx); e != nil {
							return e
						}
						r, e := tx.ExecContext(ctx, `DELETE FROM lexical_contexts WHERE (payload,ordinal) IN (
							SELECT payload, ordinal FROM lexical_contexts WHERE payload=? AND payload NOT IN (`+allowedPayloadsSQL+`) LIMIT 256)`, p)
						if e != nil {
							return e
						}
						removed, e = r.RowsAffected()
						return e
					}); err != nil {
						return err
					}
					if removed == 0 {
						break
					}
				}
			}
		}
	} else {
		for {
			var removed int64
			if err := s.write(ctx, func(tx *sql.Tx) error {
				if e := checkAccess(ctx, tx); e != nil {
					return e
				}
				r, e := tx.ExecContext(ctx, `DELETE FROM lexical_contexts WHERE (payload,ordinal) IN (
					SELECT c.payload, c.ordinal FROM lexical_contexts c
					JOIN lexical_documents d ON d.payload = c.payload
					WHERE d.payload NOT IN (`+allowedPayloadsSQL+`) LIMIT 256)`)
				if e != nil {
					return e
				}
				removed, e = r.RowsAffected()
				return e
			}); err != nil {
				return err
			}
			if removed == 0 {
				break
			}
		}
	}

	for {
		var removed int64
		if err := s.write(ctx, func(tx *sql.Tx) error {
			if e := checkAccess(ctx, tx); e != nil {
				return e
			}
			r, e := tx.ExecContext(ctx, "DELETE FROM lexical_documents WHERE payload IN (SELECT payload FROM lexical_documents WHERE payload NOT IN ("+allowedPayloadsSQL+") LIMIT 64)")
			if e != nil {
				return e
			}
			removed, e = r.RowsAffected()
			return e
		}); err != nil {
			return err
		}
		if removed == 0 {
			break
		}
	}
	return nil
}

func (s *Store) LexicalRebuildTotals(ctx context.Context) (documents, terms int64, err error) {
	err = s.view(ctx, func(q queryer) error {
		var missing int64
		err := q.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(d.length),0),
          coalesce(sum(CASE WHEN d.payload IS NULL OR d.asset<>a.id OR d.length<0 THEN 1 ELSE 0 END),0)
          FROM searchable_assets a LEFT JOIN lexical_documents d ON d.payload=a.payload`).Scan(&documents, &terms, &missing)
		if err == nil && missing != 0 {
			return ErrRebuildBusyRetryable
		}
		return err
	})
	return
}
func writeLexicalTotals(ctx context.Context, tx *sql.Tx, docs, terms int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO lexical_stats(singleton,documents,terms) VALUES(1,?,?)
    ON CONFLICT(singleton) DO UPDATE SET documents=excluded.documents,terms=excluded.terms`, docs, terms)
	return err
}

// RebuildLexicalOnly rebuilds missing or damaged deterministic lexical indexes
// when running in vector-less Basic mode (where generation rebuild is inactive).
func (s *Store) RebuildLexicalOnly(ctx context.Context) error {
	if err := s.CheckAccess(ctx); err != nil {
		return err
	}
	var lexSession *LexicalRebuildSession
	defer func() {
		if lexSession != nil {
			_ = lexSession.Close()
		}
	}()

	ensureSession := func() error {
		if lexSession != nil && !lexSession.WasEvicted() {
			return nil
		}
		if lexSession != nil {
			_ = lexSession.Close()
			lexSession = nil
		}
		var err error
		lexSession, err = s.NewLexicalRebuildSession(ctx)
		if err != nil {
			return err
		}
		if err = lexSession.VerifyAndRepairOnline(ctx); err != nil {
			closeErr := lexSession.Close()
			lexSession = nil
			return errors.Join(err, closeErr)
		}
		return nil
	}

	barrierRetries := 0
	for {
		if err := ensureSession(); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, ErrRebuildBusyRetryable) || errors.Is(err, ErrSnapshotInterrupted) {
				barrierRetries++
				if barrierRetries <= 2 {
					continue
				}
			}
			return err
		}

		var before RetrievalStamp
		var stamp StoreStamp
		var err error
		converged := false
		evictedDuringCatchUp := false
		for round := 1; round <= 8; round++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			before, err = s.RetrievalStamp(ctx)
			if err != nil {
				return err
			}
			stamp, err = s.StoreStamp(ctx)
			if err != nil {
				return err
			}
			rem, cErr := lexSession.CatchUpOnline(ctx)
			if cErr != nil {
				if (lexSession.WasEvicted() && errors.Is(cErr, ErrRebuildBusyRetryable)) || (ctx.Err() == nil && errors.Is(cErr, ErrSnapshotInterrupted)) {
					evictedDuringCatchUp = true
					break
				}
				return cErr
			}
			if rem == 0 {
				converged = true
				break
			}
		}
		if evictedDuringCatchUp {
			barrierRetries++
			if barrierRetries > 2 {
				return fmt.Errorf("%w: lexical workspace yielded retries exceeded", ErrRebuildBusyRetryable)
			}
			continue
		}
		if !converged {
			return fmt.Errorf("%w: lexical catchup rounds reached", ErrRebuildBusyRetryable)
		}

		docs, terms, err := s.LexicalRebuildTotals(ctx)
		if err != nil {
			return err
		}
		timeoutCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		barrierCtx, releaseBarrier, bErr := s.BeginRebuildBarrier(timeoutCtx, "lexical-only")
		if bErr != nil {
			cancel()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("%w: barrier acquire: %v", ErrRebuildBusyRetryable, bErr)
		}

		switchErr := func() error {

			return contract.Commit(barrierCtx, func() error {
				return s.write(barrierCtx, func(tx *sql.Tx) error {
					if e := checkAccess(barrierCtx, tx); e != nil {
						return e
					}
					if err := checkRebuildBasis(barrierCtx, tx, before, stamp.DeletionEpoch); err != nil {
						return err
					}
					return writeLexicalTotals(barrierCtx, tx, docs, terms)
				})
			})
		}()
		releaseBarrier()
		cancel()

		if switchErr == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(switchErr, ErrRebuildBusyRetryable) || errors.Is(switchErr, context.Canceled) || errors.Is(switchErr, context.DeadlineExceeded) {
			barrierRetries++
			if barrierRetries > 2 {
				return fmt.Errorf("%w: lexical barrier retries exceeded: %v", ErrRebuildBusyRetryable, switchErr)
			}
			continue
		}
		return switchErr
	}
}

func (s *Store) LexicalSearch(ctx context.Context, query string, contexts []domain.Context, limit int) ([]Ranked, error) {
	return s.LexicalSourceScope(ctx, StringSource(query), strings.TrimSpace(query), contexts, contract.LifecycleActive, limit)
}

func (s *Store) LexicalSearchScope(ctx context.Context, query string, contexts []domain.Context, scope string, limit int) ([]Ranked, error) {
	return s.LexicalSourceScope(ctx, StringSource(query), strings.TrimSpace(query), contexts, scope, limit)
}

// LexicalSource is also used for source-sized semantic candidate queries.
// Query terms, ordering and scores spill to connection-local SQLite tables.
func (s *Store) LexicalSource(ctx context.Context, source contract.ContentSource, identity string, contexts []domain.Context, limit int) ([]Ranked, error) {
	return s.LexicalSourceScope(ctx, source, identity, contexts, contract.LifecycleActive, limit)
}

func assetJoinFilterForScope(scope string, hasPurgeBarrier bool) (string, string) {
	switch scope {
	case contract.LifecycleArchived:
		if hasPurgeBarrier {
			return "searchable_assets", "a.lifecycle_state=1"
		}
		return "assets", "a.lifecycle_state=1"
	case "all":
		if hasPurgeBarrier {
			return "searchable_assets", "a.lifecycle_state IN (0,1)"
		}
		return "assets", "a.lifecycle_state IN (0,1)"
	default:
		if hasPurgeBarrier {
			return "live_assets", "1=1"
		}
		return "assets", "a.lifecycle_state=0"
	}
}

func (s *Store) LexicalSourceScope(ctx context.Context, source contract.ContentSource, identity string, contexts []domain.Context, scope string, limit int) ([]Ranked, error) {
	if limit <= 0 {
		limit = 10
	}
	if limit > 400 {
		return nil, errors.New("检索数量超过工具候选预算")
	}
	if _, ok := ctx.Value(snapshotKey{}).(snapshot); !ok {
		var out []Ranked
		e := s.WithSnapshot(ctx, func(ctx context.Context) error {
			var e error
			out, e = s.LexicalSourceScope(ctx, source, identity, contexts, scope, limit)
			return e
		})
		return out, e
	}
	if scope == contract.LifecycleArchived || scope == "all" {
		recordDeliveryAllowArchived(ctx)
	}
	var result []Ranked
	err := s.view(ctx, func(q queryer) error {
		var hasPurgeBarrier bool
		if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM purge_operations WHERE scope='asset' AND state IN ('cleaning','completed') LIMIT 1)").Scan(&hasPurgeBarrier); err != nil {
			return err
		}
		var hasArchived bool
		if scope != "all" {
			if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM assets WHERE lifecycle_state=1 LIMIT 1)").Scan(&hasArchived); err != nil {
				return err
			}
		}
		useFastRawFreq := !hasPurgeBarrier && (scope == "all" || (scope != contract.LifecycleArchived && !hasArchived))
		assetTable, assetCond := assetJoinFilterForScope(scope, hasPurgeBarrier)
		rawFreqQuery := "SELECT count(*) FROM (SELECT 1 FROM postings WHERE term=? LIMIT ?)"
		freqQuery := "SELECT count(*) FROM (SELECT 1 FROM postings p CROSS JOIN lexical_payload_ids i ON i.id=p.payload CROSS JOIN " + assetTable + " a ON a.payload=i.payload AND " + assetCond + " WHERE p.term=? LIMIT ?)"
		scoreJoinQuery := "SELECT a.id,a.payload,d.length,p.frequency,t.weight FROM query_terms t CROSS JOIN postings p ON p.term=t.term CROSS JOIN lexical_payload_ids i ON i.id=p.payload CROSS JOIN " + assetTable + " a ON a.payload=i.payload AND " + assetCond + " CROSS JOIN lexical_documents d ON d.payload=a.payload WHERE t.weight>0 ORDER BY a.id"
		var count, total int64
		if err := q.QueryRowContext(ctx, "SELECT documents,terms FROM lexical_stats WHERE singleton=1").Scan(&count, &total); err != nil {
			return err
		}
		var totalPayloadIDs int64
		if err := q.QueryRowContext(ctx, "SELECT count(*) FROM lexical_payload_ids").Scan(&totalPayloadIDs); err != nil {
			return err
		}
		orphanUpperBound := max(int64(0), totalPayloadIDs-count)
		average := 1.0
		if count > 0 && total > 0 {
			average = float64(total) / float64(count)
		}
		_, err := q.ExecContext(ctx, `CREATE TEMP TABLE IF NOT EXISTS query_terms(term BLOB PRIMARY KEY, run INTEGER, plane INTEGER, ordinal INTEGER, weight REAL) WITHOUT ROWID;
CREATE TEMP TABLE IF NOT EXISTS query_scores(id TEXT PRIMARY KEY,score REAL NOT NULL) WITHOUT ROWID;
DELETE FROM query_terms; DELETE FROM query_scores;`)
		if err != nil {
			return err
		}
		r, err := source.Open(ctx)
		if err != nil {
			return err
		}
		err = retrieval.VisitQueryTerms(r, func(term retrieval.TermPosition) error {
			_, err := q.ExecContext(ctx, "INSERT OR IGNORE INTO query_terms VALUES(?,?,?,?,?)", term.Digest[:], term.Group, term.Plane, term.Position, term.Weight)
			return err
		})
		r.Close()
		if err != nil {
			return err
		}
		const termBatchSize = 128
		type qTerm struct {
			digest [32]byte
			n      int
			weight float64
		}
		var termBatch [termBatchSize]qTerm
		var lastTerm []byte
		maxTermFreq := max(count/4, 16)
		limitFreq := maxTermFreq + 1
		rawLimitFreq := limitFreq + orphanUpperBound
		activeTerms := 0
		for {
			batchCount := 0
			var terms *sql.Rows
			if lastTerm == nil {
				terms, err = q.QueryContext(ctx, "SELECT term,weight FROM query_terms ORDER BY term LIMIT ?", termBatchSize)
			} else {
				terms, err = q.QueryContext(ctx, "SELECT term,weight FROM query_terms WHERE term>? ORDER BY term LIMIT ?", lastTerm, termBatchSize)
			}
			if err != nil {
				return err
			}
			for terms.Next() {
				var d []byte
				var weight float64
				if err = terms.Scan(&d, &weight); err != nil {
					terms.Close()
					return err
				}
				nCopied := copy(termBatch[batchCount].digest[:], d)
				termBatch[batchCount].n = nCopied
				termBatch[batchCount].weight = weight
				batchCount++
			}
			err = terms.Err()
			terms.Close()
			if err != nil {
				return err
			}
			if batchCount == 0 {
				break
			}
			lastItem := termBatch[batchCount-1]
			lastTerm = append(lastTerm[:0], lastItem.digest[:lastItem.n]...)
			for bi := 0; bi < batchCount; bi++ {
				qt := termBatch[bi]
				td := qt.digest[:qt.n]
				idf := 0.0
				if qt.weight > 0 {
					var rawFreq int64
					if err = q.QueryRowContext(ctx, rawFreqQuery, td, rawLimitFreq).Scan(&rawFreq); err != nil {
						return err
					}
					var frequency int64
					if rawFreq == 0 {
						frequency = 0
					} else if useFastRawFreq && orphanUpperBound == 0 {
						frequency = min(rawFreq, limitFreq)
					} else if useFastRawFreq && rawFreq-orphanUpperBound > maxTermFreq {
						frequency = limitFreq
					} else {
						if err = q.QueryRowContext(ctx, freqQuery, td, limitFreq).Scan(&frequency); err != nil {
							return err
						}
					}
					if frequency > 0 && frequency <= maxTermFreq {
						idf = math.Log(1+(float64(count-frequency)+0.5)/(float64(frequency)+0.5)) * qt.weight
					}
				}
				if idf > 0 {
					activeTerms++
				}
				if _, err = q.ExecContext(ctx, "UPDATE query_terms SET weight=? WHERE term=?", idf, td); err != nil {
					return err
				}
			}
			if batchCount < termBatchSize {
				break
			}
		}

		hasCtxFilter := hasRequiredContexts(ctx, contexts)
		var generation string
		if hasCtxFilter {
			err = q.QueryRowContext(ctx, "SELECT coalesce((SELECT generation FROM derived_state WHERE singleton=1),'')").Scan(&generation)
			if err != nil {
				return err
			}
		}
		var payload string
		id := identity
		hasIdentityMatch := false
		if id != "" {
			err = q.QueryRowContext(ctx, "SELECT payload FROM "+assetTable+" a WHERE a.id=? AND "+assetCond, id).Scan(&payload)
			if err == nil {
				ok, e := s.matchVisiblePayloadContexts(ctx, q, generation, id, payload, contexts, scope != contract.LifecycleActive, false)
				if e != nil {
					return e
				}
				hasIdentityMatch = ok
			} else if errors.Is(err, sql.ErrNoRows) {
				err = nil
			}
			if err != nil {
				return err
			}
		}

		if activeTerms == 0 && !hasIdentityMatch {
			return nil
		}

		lengthScale := 0.9 / average
		if !hasCtxFilter && !hasIdentityMatch {
			// Exact MaxScore pruning: when selective query terms (weight >= 1.8) establish a
			// top-limit lower bound `theta` strictly exceeding the maximum possible BM25 sum
			// `tailMax = sum(2.2 * w_tail)` of noisy high-DF tail terms (weight < 1.8), only
			// essential-term matches with `base_score + tailMax >= theta` can mathematically
			// enter top-limit. Evaluate tail terms via covering PK point lookups on postings.
			usedMaxScore := false
			if activeTerms >= 2 && activeTerms <= 64 {
				var hasNegLen bool
				if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM lexical_documents WHERE length<0 LIMIT 1)").Scan(&hasNegLen); err != nil {
					return err
				}
				if !hasNegLen {
					type activeQTerm struct {
						digest [32]byte
						n      int
						weight float64
					}
					var aTerms []activeQTerm
					tRows, tErr := q.QueryContext(ctx, "SELECT term,weight FROM query_terms WHERE weight>0 ORDER BY weight DESC,term")
					if tErr != nil {
						return tErr
					}
					for tRows.Next() {
						var d []byte
						var w float64
						if sErr := tRows.Scan(&d, &w); sErr != nil {
							tRows.Close()
							return sErr
						}
						var qt activeQTerm
						qt.n = copy(qt.digest[:], d)
						qt.weight = w
						aTerms = append(aTerms, qt)
					}
					tErr = tRows.Err()
					tRows.Close()
					if tErr != nil {
						return tErr
					}
					splitIdx := len(aTerms)
					for k := 1; k < len(aTerms); k++ {
						if aTerms[k].weight < 1.8 {
							splitIdx = k
							break
						}
					}
					if splitIdx < len(aTerms) {
						minEssWeight := aTerms[splitIdx-1].weight
						// Ensure exact partition if tied at boundary
						for splitIdx < len(aTerms) && aTerms[splitIdx].weight == minEssWeight {
							splitIdx++
						}
					}
					if splitIdx < len(aTerms) {
						minEssWeight := aTerms[splitIdx-1].weight
						tailMax := 1e-9
						for k := splitIdx; k < len(aTerms); k++ {
							tailMax += 2.2 * aTerms[k].weight
						}
						type essCand struct {
							id        string
							payloadID int64
							docLen    int64
							score     float64
						}
						candCap := max(limit*4, 512)
						candQuery := "SELECT a.id, s.pid, s.dlen, s.score FROM (SELECT p.payload AS pid, i.payload AS ptext, d.length AS dlen, sum(t.weight * (p.frequency * 2.2) / (p.frequency + 0.3 + ? * d.length)) AS score FROM query_terms t CROSS JOIN postings p ON p.term=t.term CROSS JOIN lexical_payload_ids i ON i.id=p.payload CROSS JOIN lexical_documents d ON d.payload=i.payload WHERE t.weight>=? GROUP BY p.payload) s CROSS JOIN " + assetTable + " a ON a.payload=s.ptext AND " + assetCond + " ORDER BY s.score DESC,a.id LIMIT ?"
						cRows, cErr := q.QueryContext(ctx, candQuery, lengthScale, minEssWeight, candCap+1)
						if cErr != nil {
							return cErr
						}
						var cands []essCand
						for cRows.Next() {
							var c essCand
							if sErr := cRows.Scan(&c.id, &c.payloadID, &c.docLen, &c.score); sErr != nil {
								cRows.Close()
								return sErr
							}
							cands = append(cands, c)
						}
						cErr = cRows.Err()
						cRows.Close()
						if cErr != nil {
							return cErr
						}
						if len(cands) >= limit {
							theta := cands[limit-1].score
							if theta > tailMax && (len(cands) <= candCap || cands[candCap].score+tailMax < theta) {
								cut := len(cands)
								for idx := limit; idx < len(cands); idx++ {
									if cands[idx].score+tailMax < theta {
										cut = idx
										break
									}
								}
								cands = cands[:cut]
								for k := splitIdx; k < len(aTerms); k++ {
									td := aTerms[k].digest[:aTerms[k].n]
									tw := aTerms[k].weight
									for ci := range cands {
										var freq int64
										pErr := q.QueryRowContext(ctx, "SELECT frequency FROM postings WHERE term=? AND payload=?", td, cands[ci].payloadID).Scan(&freq)
										if pErr == nil && freq > 0 {
											f := float64(freq)
											cands[ci].score += tw * (f * 2.2) / (f + 0.3 + lengthScale*float64(cands[ci].docLen))
										} else if pErr != nil && !errors.Is(pErr, sql.ErrNoRows) {
											return pErr
										}
									}
								}
								slices.SortFunc(cands, func(a, b essCand) int {
									if a.score != b.score {
										if a.score > b.score {
											return -1
										}
										return 1
									}
									return strings.Compare(a.id, b.id)
								})
								if len(cands) > limit {
									cands = cands[:limit]
								}
								for _, c := range cands {
									if c.score > 0 {
										result = append(result, Ranked{ID: c.id, Score: c.score, Signals: []string{"lexical"}})
									}
								}
								usedMaxScore = true
							}
						}
					}
				}
			}
			if usedMaxScore {
				return nil
			}
			directScoreQuery := "SELECT a.id, s.score FROM (SELECT p.payload AS pid, i.payload AS ptext, sum(t.weight * (p.frequency * 2.2) / (p.frequency + 0.3 + ? * d.length)) AS score FROM query_terms t CROSS JOIN postings p ON p.term=t.term CROSS JOIN lexical_payload_ids i ON i.id=p.payload CROSS JOIN lexical_documents d ON d.payload=i.payload WHERE t.weight>0 GROUP BY p.payload HAVING score>0) s CROSS JOIN " + assetTable + " a ON a.payload=s.ptext AND " + assetCond + " ORDER BY s.score DESC,a.id LIMIT ?"
			rows, err := q.QueryContext(ctx, directScoreQuery, lengthScale, limit)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var hit Ranked
				if err = rows.Scan(&hit.ID, &hit.Score); err != nil {
					return err
				}
				hit.Signals = []string{"lexical"}
				result = append(result, hit)
			}
			return rows.Err()
		}

		if activeTerms > 0 && !hasCtxFilter {
			insertScoreQuery := "INSERT INTO query_scores(id,score) SELECT a.id, sum(t.weight * (p.frequency * 2.2) / (p.frequency + 0.3 + ? * d.length)) FROM query_terms t CROSS JOIN postings p ON p.term=t.term CROSS JOIN lexical_payload_ids i ON i.id=p.payload CROSS JOIN " + assetTable + " a ON a.payload=i.payload AND " + assetCond + " CROSS JOIN lexical_documents d ON d.payload=a.payload WHERE t.weight>0 GROUP BY a.id"
			if _, err = q.ExecContext(ctx, insertScoreQuery, lengthScale); err != nil {
				return err
			}
		} else if activeTerms > 0 {
			rows, err := q.QueryContext(ctx, scoreJoinQuery)
			if err != nil {
				return err
			}
			var last string
			score := 0.0
			var batchArgs []any
			flushBatch := func() error {
				if len(batchArgs) == 0 {
					return nil
				}
				var sb strings.Builder
				sb.WriteString("INSERT INTO query_scores VALUES")
				for idx := 0; idx < len(batchArgs); idx += 2 {
					if idx > 0 {
						sb.WriteByte(',')
					}
					sb.WriteString("(?,?)")
				}
				_, bErr := q.ExecContext(ctx, sb.String(), batchArgs...)
				batchArgs = batchArgs[:0]
				return bErr
			}
			put := func() error {
				if last == "" {
					return nil
				}
				ok, err := s.matchVisiblePayloadContexts(ctx, q, generation, last, payload, contexts, scope != contract.LifecycleActive, false)
				if err != nil || !ok {
					return err
				}
				batchArgs = append(batchArgs, last, score)
				if len(batchArgs) >= 128 {
					return flushBatch()
				}
				return nil
			}
			for rows.Next() {
				var curID, p string
				var length, f int64
				var weight float64
				if err = rows.Scan(&curID, &p, &length, &f, &weight); err != nil {
					rows.Close()
					return err
				}
				if curID != last {
					if err = put(); err != nil {
						rows.Close()
						return err
					}
					last, payload, score = curID, p, 0
				}
				freq := float64(f)
				score += weight * (freq * 2.2) / (freq + 1.2*(1-0.75+0.75*float64(length)/average))
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
			if err = put(); err != nil {
				return err
			}
			if err = flushBatch(); err != nil {
				return err
			}
		}
		if hasIdentityMatch {
			if _, err = q.ExecContext(ctx, "INSERT INTO query_scores VALUES(?,1000) ON CONFLICT(id) DO UPDATE SET score=score+1000", id); err != nil {
				return err
			}
		}
		rows, err := q.QueryContext(ctx, "SELECT id,score FROM query_scores WHERE score>0 ORDER BY score DESC,id LIMIT ?", limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var hit Ranked
			if err = rows.Scan(&hit.ID, &hit.Score); err != nil {
				return err
			}
			identity := strings.EqualFold(id, hit.ID)
			if identity {
				hit.Signals = append(hit.Signals, "identity")
			}
			if !identity || hit.Score > 1000 {
				hit.Signals = append(hit.Signals, "lexical")
			}
			result = append(result, hit)
		}
		return rows.Err()
	})
	return result, err
}

// 仅降噪命中需要区分泛查与唯一完整匹配。沿用本次快照中的查询词和倒排索引。
func (s *Store) UniqueLexicalMatch(ctx context.Context, generation, scope string) (string, error) {
	var match string
	err := s.view(ctx, func(q queryer) error {
		rows, err := q.QueryContext(ctx, `SELECT a.id,a.payload
 FROM query_terms t JOIN postings p ON p.term=t.term
 JOIN lexical_payload_ids i ON i.id=p.payload JOIN searchable_assets a ON a.payload=i.payload
 WHERE t.term=(SELECT term FROM query_terms ORDER BY weight DESC,term LIMIT 1)
 AND (?='all' OR a.lifecycle_state=?) AND NOT EXISTS(
  SELECT 1 FROM query_terms u WHERE NOT EXISTS(SELECT 1 FROM postings other WHERE other.payload=p.payload AND other.term=u.term))`, scope, scope == contract.LifecycleArchived)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, payload string
			if err = rows.Scan(&id, &payload); err != nil {
				return err
			}
			ok, e := s.matchVisiblePayloadContexts(ctx, q, generation, id, payload, nil, scope != contract.LifecycleActive, false)
			if e != nil {
				return e
			}
			if !ok {
				continue
			}
			if match != "" {
				match = ""
				break
			}
			match = id
		}
		return rows.Err()
	})
	return match, err
}
