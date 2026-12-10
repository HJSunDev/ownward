package boundedstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"modernc.org/sqlite"
)

func (s *Store) freezeCopy(v bool) {
	s.readerMu.Lock()
	s.copyFrozen = v
	s.signalReadersLocked()
	s.readerMu.Unlock()
}

func (s *Store) copyPath(id string) (string, error) {
	if len(id) != 48 {
		return "", errors.New("快照身份无效")
	}
	for _, v := range id {
		if !(v >= '0' && v <= '9' || v >= 'a' && v <= 'f') {
			return "", errors.New("快照身份无效")
		}
	}
	return filepath.Join(s.directory, "snapshots", id+".sqlite"), nil
}

type StorageSnapshot struct {
	Path            string
	SHA256          string
	ControlRevision uint64
	Stamp           StoreStamp
}

func (s *Store) Snapshot(ctx context.Context) (StorageSnapshot, error) {
	if e := s.workAdmission.acquire(ctx, controlWork); e != nil {
		return StorageSnapshot{}, e
	}
	defer s.workAdmission.Unlock()
	s.copyMu.Lock()
	defer func() { s.copyMu.Unlock(); s.wakeMaintenance() }()
	ctx = workContext(ctx, controlWork)
	id, e := newID()
	if e != nil {
		return StorageSnapshot{}, e
	}
	path, e := s.copyPath(id)
	if e != nil {
		return StorageSnapshot{}, e
	}
	if e = os.MkdirAll(filepath.Dir(path), 0700); e != nil {
		return StorageSnapshot{}, e
	}
	release, e := s.budget.Acquire(ctx, 3*1024*1024, true)
	if e != nil {
		return StorageSnapshot{}, e
	}
	defer release()
	var snapStamp StoreStamp
	e = s.write(withBookkeepingSeq(ctx), func(tx *sql.Tx) error {
		if e := management(ctx, tx); e != nil {
			return e
		}
		var pending bool
		if e := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM purge_operations WHERE state='cleaning')").Scan(&pending); e != nil {
			return e
		}
		if pending {
			return errors.New("擦除清理尚未完成")
		}
		var sErr error
		snapStamp, sErr = readStoreStampWithTables(ctx, tx, map[string]bool{"access_header": true})
		if sErr != nil {
			return sErr
		}
		if _, e := tx.ExecContext(ctx, "INSERT INTO controlled_copies(id,epoch,state,temp_path,destination_path) VALUES(?,?,'building',NULL,NULL)", id, snapStamp.AssetEpoch); e != nil {
			return e
		}
		s.freezeCopy(true)
		return nil
	})
	if e != nil {
		s.freezeCopy(false)
		return StorageSnapshot{}, e
	}
	defer s.freezeCopy(false)
	complete := false
	defer func() {
		if !complete {
			_ = s.removeCopyFiles(id)
		}
	}()
	c, done, e := s.reader(ctx)
	if e != nil {
		return StorageSnapshot{}, e
	}
	defer done()
	e = c.Raw(func(raw any) error {
		b, e := raw.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		}).NewBackup(filepath.ToSlash(path))
		if e != nil {
			return e
		}
		for {
			if e := c.ctx.Err(); e != nil {
				return errors.Join(e, b.Finish())
			}
			more, e := b.Step(64)
			if e != nil {
				return errors.Join(e, b.Finish())
			}
			if !more {
				return b.Finish()
			}
		}
	})
	if e != nil {
		return StorageSnapshot{}, e
	}
	file, e := os.Open(path)
	if e != nil {
		return StorageSnapshot{}, e
	}
	hash := sha256.New()
	_, e = copyContext(ctx, hash, file)
	e = errors.Join(e, file.Close())
	if e != nil {
		return StorageSnapshot{}, e
	}
	e = s.write(withBookkeepingSeq(ctx), func(tx *sql.Tx) error {
		if e := management(ctx, tx); e != nil {
			return e
		}
		nowStamp, sErr := readStoreStampWithTables(ctx, tx, map[string]bool{"access_header": true})
		if sErr != nil {
			return sErr
		}
		if nowStamp.SystemID != snapStamp.SystemID ||
			nowStamp.ControlRevision != snapStamp.ControlRevision ||
			nowStamp.DeletionEpoch != snapStamp.DeletionEpoch ||
			nowStamp.AssetEpoch != snapStamp.AssetEpoch ||
			nowStamp.BusinessWriteSeq != snapStamp.BusinessWriteSeq {
			return errors.New("备份期间控制状态变化，快照未发布")
		}
		_, e := tx.ExecContext(ctx, "UPDATE controlled_copies SET state='ready' WHERE id=?", id)
		return e
	})
	if e != nil {
		return StorageSnapshot{}, e
	}
	complete = true
	return StorageSnapshot{
		Path:            path,
		SHA256:          hex.EncodeToString(hash.Sum(nil)),
		ControlRevision: snapStamp.ControlRevision,
		Stamp:           snapStamp,
	}, nil
}

func (s *Store) removeCopyFiles(id string) error {
	path, e := s.copyPath(id)
	if e != nil {
		return e
	}
	for _, suffix := range []string{"", "-wal", "-shm", "-journal", ".project", ".project-wal", ".project-shm", ".project-journal"} {
		if e = os.Remove(path + suffix); e != nil && !errors.Is(e, os.ErrNotExist) {
			return e
		}
	}
	return nil
}

func (s *Store) releaseTemporaryCopy(ctx context.Context, copyID string, copyMuHeld bool) {
	if !copyMuHeld {
		s.copyMu.Lock()
	}
	remErr := s.removeCopyFiles(copyID)
	if !copyMuHeld {
		s.copyMu.Unlock()
	}
	cleanCtx := withBookkeepingSeq(workContext(context.WithoutCancel(ctx), controlWork))
	if remErr == nil {
		_ = s.write(cleanCtx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(cleanCtx, "DELETE FROM controlled_copies WHERE id=?", copyID)
			return e
		})
		return
	}
	_ = s.write(cleanCtx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(cleanCtx, "UPDATE controlled_copies SET state='building' WHERE id=?", copyID)
		return e
	})
	s.wakeMaintenance()
}

// cleanCopies cleans uncommitted or pre-barrier temporary copy files ONLY via
// temp_path / internal snapshot path; it NEVER deletes destination_path.
func (s *Store) cleanCopies(ctx context.Context, all bool) (bool, error) {
	if !s.copyMu.TryLock() {
		return false, nil
	}
	defer s.copyMu.Unlock()
	var id string
	var tempPath sql.NullString
	e := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT id, temp_path FROM controlled_copies WHERE ? OR state='building' ORDER BY id LIMIT 1", all).Scan(&id, &tempPath)
	})
	if errors.Is(e, sql.ErrNoRows) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	if tempPath.Valid && strings.TrimSpace(tempPath.String) != "" {
		if rmErr := os.Remove(tempPath.String); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return false, rmErr
		}
	}
	if !strings.HasPrefix(id, "tmp_") {
		if e = s.removeCopyFiles(id); e != nil {
			return false, e
		}
	}
	e = s.write(withBookkeepingSeq(workContext(ctx, controlWork)), func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, "DELETE FROM controlled_copies WHERE id=?", id)
		return e
	})
	return true, e
}

func copyContext(ctx context.Context, w io.Writer, r io.Reader) (int64, error) {
	buffer := make([]byte, ChunkBytes)
	var total int64
	for {
		if e := ctx.Err(); e != nil {
			return total, e
		}
		n, e := r.Read(buffer)
		if n > 0 {
			written, err := w.Write(buffer[:n])
			total += int64(written)
			if err != nil {
				return total, err
			}
			if written != n {
				return total, io.ErrShortWrite
			}
		}
		if e == io.EOF {
			return total, nil
		}
		if e != nil {
			return total, e
		}
	}
}
