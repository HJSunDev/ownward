package boundedstore

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
)

type deploymentArchive struct {
	Format string `json:"format"`
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
}

const archiveFormat = "ownward.sqlite-backup/v1"

type RestoreOptions struct {
	Options
	DataContract       *DataContract
	InitialControl     *contract.ControlState
	afterStagePrepared func(stage, dbpath string) error
}

var errSimulatedRestoreCrash = errors.New("simulated restore crash")

type restoreJournal struct {
	Archive deploymentArchive `json:"archive"`
	Stage   string            `json:"stage,omitempty"`
}

func isValidRestoreStageDirName(name string) bool {
	return strings.HasPrefix(name, ".restore-staging-") &&
		len(name) > len(".restore-staging-") &&
		filepath.Base(name) == name &&
		!strings.ContainsAny(name, `/\`)
}

func isKnownSQLiteStageFile(name string) bool {
	switch name {
	case "ownward.sqlite", "ownward.sqlite-wal", "ownward.sqlite-shm", "ownward.sqlite-journal", ".ownward.lock":
		return true
	default:
		return false
	}
}

func isDurableWriteTempFile(name string) bool {
	return (strings.HasPrefix(name, ".storage-") || strings.HasPrefix(name, ".replace-")) &&
		strings.HasSuffix(name, ".tmp")
}

func isLowerHex64(s string) bool {
	if len(s) != 64 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func isValidDeploymentArchiveMeta(meta deploymentArchive) bool {
	return meta.Format == archiveFormat && validStoreID(meta.ID) && isLowerHex64(meta.SHA256)
}

func readStrictRegularJSON(path string, maxBytes int64, dst any) bool {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxBytes {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return false
	}
	var extra any
	return dec.Decode(&extra) == io.EOF
}

func decodeStrictRestoreJournalFile(path string) (restoreJournal, bool) {
	var j restoreJournal
	if !readStrictRegularJSON(path, 4096, &j) {
		return restoreJournal{}, false
	}
	if !isValidDeploymentArchiveMeta(j.Archive) {
		return restoreJournal{}, false
	}
	if j.Stage != "" && !isValidRestoreStageDirName(j.Stage) {
		return restoreJournal{}, false
	}
	return j, true
}

func decodeStrictStoragePointerFile(path string, wantFormat string) (storagePointer, bool) {
	var p storagePointer
	if !readStrictRegularJSON(path, 4096, &p) {
		return storagePointer{}, false
	}
	if p.Format != wantFormat || !validStoreID(p.ID) {
		return storagePointer{}, false
	}
	return p, true
}

func isVerifiedOwnedRestoreRootTempFile(fullPath string, archive deploymentArchive) (restoreJournal, bool, bool) {
	if j, ok := decodeStrictRestoreJournalFile(fullPath); ok && j.Archive == archive {
		return j, true, true
	}
	if p, ok := decodeStrictStoragePointerFile(fullPath, storageFormat); ok && p.ID == archive.ID {
		return restoreJournal{}, false, true
	}
	return restoreJournal{}, false, false
}

func isVerifiedOwnedAssetsTempFile(fullPath, storeID string) bool {
	p, ok := decodeStrictStoragePointerFile(fullPath, ActiveMarkerFormat)
	return ok && p.ID == storeID
}

// findUnpublishedRestoreJournal detects an interrupted first writeDurableJSON(restore.json)
// where a complete, identity-verifiable .storage-*.tmp restoreJournal exists on disk before
// atomic rename, rejecting any unverified or unknown files without deleting them.
func findUnpublishedRestoreJournal(root string) (string, restoreJournal, bool, error) {
	if err := rejectSymlinkTree(root); err != nil {
		return "", restoreJournal{}, false, err
	}
	if _, err := os.Lstat(filepath.Join(root, "restore.json")); err == nil {
		return "", restoreJournal{}, false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", restoreJournal{}, false, err
	}
	if _, err := os.Lstat(filepath.Join(root, "storage.json")); !errors.Is(err, os.ErrNotExist) {
		return "", restoreJournal{}, false, nil
	}
	if _, err := os.Lstat(filepath.Join(root, ".init.json")); !errors.Is(err, os.ErrNotExist) {
		return "", restoreJournal{}, false, nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", restoreJournal{}, false, nil
		}
		return "", restoreJournal{}, false, err
	}
	var chosenPath string
	var chosenJournal restoreJournal
	foundJournal := false
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 {
			return "", restoreJournal{}, false, nil
		}
		if entry.IsDir() || !entry.Type().IsRegular() || !isDurableWriteTempFile(entry.Name()) {
			continue
		}
		full := filepath.Join(root, entry.Name())
		j, ok := decodeStrictRestoreJournalFile(full)
		if !ok {
			return "", restoreJournal{}, false, nil
		}
		if !foundJournal {
			chosenPath = full
			chosenJournal = j
			foundJournal = true
		} else if j.Archive != chosenJournal.Archive {
			return "", restoreJournal{}, false, nil
		} else if chosenJournal.Stage == "" && j.Stage != "" {
			chosenPath = full
			chosenJournal = j
		}
	}
	if !foundJournal {
		return "", restoreJournal{}, false, nil
	}
	if err := validateOwnedRestoreDestination(root, chosenJournal); err != nil {
		return "", restoreJournal{}, false, nil
	}
	return chosenPath, chosenJournal, true, nil
}

func cleanupVerifiedOwnedRestoreTemps(destination string, archive deploymentArchive, activeStageName string) error {
	rootEntries, err := os.ReadDir(destination)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, entry := range rootEntries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || !entry.Type().IsRegular() || !isDurableWriteTempFile(entry.Name()) {
			continue
		}
		full := filepath.Join(destination, entry.Name())
		j, isJournal, ok := isVerifiedOwnedRestoreRootTempFile(full, archive)
		if !ok {
			continue
		}
		if isJournal && j.Stage != "" && j.Stage != activeStageName {
			if sErr := removeOwnedStage(filepath.Join(destination, j.Stage), archive.ID); sErr != nil {
				return sErr
			}
		}
		if rErr := os.Remove(full); rErr != nil && !errors.Is(rErr, os.ErrNotExist) {
			return rErr
		}
	}
	assetsDir := filepath.Join(destination, "assets")
	assetEntries, aErr := os.ReadDir(assetsDir)
	if aErr != nil && !errors.Is(aErr, os.ErrNotExist) {
		return aErr
	}
	for _, item := range assetEntries {
		if item.IsDir() || item.Type()&os.ModeSymlink != 0 || !item.Type().IsRegular() || !isDurableWriteTempFile(item.Name()) {
			continue
		}
		full := filepath.Join(assetsDir, item.Name())
		if !isVerifiedOwnedAssetsTempFile(full, archive.ID) {
			continue
		}
		if rErr := os.Remove(full); rErr != nil && !errors.Is(rErr, os.ErrNotExist) {
			return rErr
		}
	}
	return nil
}

func validateOwnedStageDir(stageDir, storeID string) error {
	if err := rejectSymlinkTree(stageDir); err != nil {
		return err
	}
	entries, err := os.ReadDir(stageDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 {
			return errors.New("资料目录不得包含符号链接")
		}
		if !entry.IsDir() {
			if entry.Type().IsRegular() && isKnownSQLiteStageFile(entry.Name()) {
				continue
			}
			return errors.New("恢复暂存目录包含未知文件，拒绝覆盖或清理")
		}
		if entry.Name() != "stores" {
			return errors.New("恢复暂存目录包含未知子目录，拒绝覆盖或清理")
		}
		storeDirs, sErr := os.ReadDir(filepath.Join(stageDir, "stores"))
		if sErr != nil {
			return sErr
		}
		for _, sd := range storeDirs {
			if !sd.IsDir() || sd.Type()&os.ModeSymlink != 0 || sd.Name() != storeID {
				return errors.New("恢复暂存目录包含未归属存储条目，拒绝覆盖或清理")
			}
			files, fErr := os.ReadDir(filepath.Join(stageDir, "stores", storeID))
			if fErr != nil {
				return fErr
			}
			for _, f := range files {
				if f.IsDir() || f.Type()&os.ModeSymlink != 0 || !f.Type().IsRegular() || !isKnownSQLiteStageFile(f.Name()) {
					return errors.New("恢复暂存目录包含未知文件，拒绝覆盖或清理")
				}
			}
		}
	}
	return nil
}

func removeOwnedStage(stageDir, storeID string) error {
	if err := validateOwnedStageDir(stageDir, storeID); err != nil {
		return err
	}
	storeSubdir := filepath.Join(stageDir, "stores", storeID)
	for _, name := range []string{"ownward.sqlite", "ownward.sqlite-wal", "ownward.sqlite-shm", "ownward.sqlite-journal", ".ownward.lock"} {
		if err := os.Remove(filepath.Join(storeSubdir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Remove(filepath.Join(stageDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := os.Remove(storeSubdir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(filepath.Join(stageDir, "stores")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(stageDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, err := os.Lstat(stageDir); err == nil {
		return errors.New("恢复暂存目录仍未排空")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func validateOwnedRestoreDestination(destination string, j restoreJournal) error {
	if err := rejectSymlinkTree(destination); err != nil {
		return err
	}
	if !validStoreID(j.Archive.ID) {
		return errors.New("恢复记录中的备份身份无效")
	}
	if j.Stage != "" && !isValidRestoreStageDirName(j.Stage) {
		return errors.New("恢复记录中的暂存目录名无效")
	}
	entries, err := os.ReadDir(destination)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 {
			return errors.New("资料目录不得包含符号链接")
		}
		name := entry.Name()
		if !entry.IsDir() {
			if entry.Type().IsRegular() && (name == "restore.json" || name == "storage.json") {
				continue
			}
			if entry.Type().IsRegular() && isDurableWriteTempFile(name) {
				if _, _, ok := isVerifiedOwnedRestoreRootTempFile(filepath.Join(destination, name), j.Archive); ok {
					continue
				}
			}
			return errors.New("恢复目标目录包含未知文件")
		}
		switch {
		case j.Stage != "" && name == j.Stage:
			if err := validateOwnedStageDir(filepath.Join(destination, name), j.Archive.ID); err != nil {
				return err
			}
		case name == "assets":
			sub, sErr := os.ReadDir(filepath.Join(destination, "assets"))
			if sErr != nil {
				return sErr
			}
			for _, item := range sub {
				if item.IsDir() || item.Type()&os.ModeSymlink != 0 || !item.Type().IsRegular() {
					return errors.New("恢复目标 assets 目录包含未知条目")
				}
				if item.Name() == ".ownward.lock" || item.Name() == "manifest.json" {
					continue
				}
				if isDurableWriteTempFile(item.Name()) && isVerifiedOwnedAssetsTempFile(filepath.Join(destination, "assets", item.Name()), j.Archive.ID) {
					continue
				}
				return errors.New("恢复目标 assets 目录包含未知文件")
			}
		case name == "runtime":
			sub, sErr := os.ReadDir(filepath.Join(destination, "runtime"))
			if sErr != nil {
				return sErr
			}
			for _, item := range sub {
				if !isKnownRuntimeStartupEntry(item) {
					return errors.New("恢复目标 runtime 目录包含未知条目")
				}
			}
		case name == "scratch":
			sub, sErr := os.ReadDir(filepath.Join(destination, "scratch"))
			if sErr != nil {
				return sErr
			}
			if len(sub) > 0 {
				return errors.New("恢复目标 scratch 目录非空")
			}
		case name == "stores":
			sub, sErr := os.ReadDir(filepath.Join(destination, "stores"))
			if sErr != nil {
				return sErr
			}
			for _, sd := range sub {
				if !sd.IsDir() || sd.Type()&os.ModeSymlink != 0 || sd.Name() != j.Archive.ID {
					return errors.New("恢复目标 stores 目录包含未归属存储")
				}
				files, fErr := os.ReadDir(filepath.Join(destination, "stores", j.Archive.ID))
				if fErr != nil {
					return fErr
				}
				for _, f := range files {
					if f.IsDir() || f.Type()&os.ModeSymlink != 0 || !f.Type().IsRegular() {
						return errors.New("恢复目标存储目录包含未知条目")
					}
					if !isKnownSQLiteStageFile(f.Name()) {
						return errors.New("恢复目标存储目录包含未知文件")
					}
				}
			}
		default:
			return errors.New("恢复目标目录包含未知目录或无归属暂存区")
		}
	}
	return nil
}

func readArchiveManifest(archivePath string) (deploymentArchive, uint64, error) {
	var meta deploymentArchive
	z, e := zip.OpenReader(archivePath)
	if e != nil {
		return meta, 0, e
	}
	defer z.Close()
	var db *zip.File
	seen := map[string]bool{}
	for _, f := range z.File {
		if seen[f.Name] || f.Mode()&os.ModeSymlink != 0 || f.FileInfo().IsDir() {
			return meta, 0, errors.New("备份条目无效")
		}
		seen[f.Name] = true
		switch f.Name {
		case "storage.json":
			if f.UncompressedSize64 > 4096 {
				return meta, 0, errors.New("备份清单过大")
			}
			r, oErr := f.Open()
			if oErr != nil {
				return meta, 0, oErr
			}
			dErr := json.NewDecoder(r).Decode(&meta)
			_ = r.Close()
			if dErr != nil {
				return meta, 0, dErr
			}
		case "ownward.sqlite":
			db = f
		default:
			return meta, 0, errors.New("备份含未声明条目")
		}
	}
	_, hexErr := hex.DecodeString(meta.SHA256)
	if db == nil || meta.Format != archiveFormat || !validStoreID(meta.ID) || len(meta.SHA256) != 64 || hexErr != nil {
		return meta, 0, errors.New("备份身份无效")
	}
	return meta, db.UncompressedSize64, nil
}

func IsDeploymentArchive(path string) (bool, error) {
	z, e := zip.OpenReader(path)
	if e != nil {
		return false, e
	}
	defer z.Close()
	for _, f := range z.File {
		if f.Name == "storage.json" {
			return true, nil
		}
	}
	return false, nil
}

func (s *Store) ExportArchive(ctx context.Context, destination string) error {
	if s.isShuttingDown() {
		return ErrStoreShuttingDown
	}
	if !filepath.IsAbs(destination) {
		return errors.New("备份路径必须为绝对路径")
	}
	if _, e := os.Lstat(destination); !errors.Is(e, os.ErrNotExist) {
		return errors.New("备份目标已经存在或不可访问")
	}
	snapshot, e := s.Snapshot(ctx)
	if e != nil {
		return e
	}
	s.copyMu.Lock()
	defer s.copyMu.Unlock()
	copyID := filepath.Base(snapshot.Path)
	copyID = copyID[:len(copyID)-len(".sqlite")]
	defer func() {
		s.releaseTemporaryCopy(ctx, copyID, true)
	}()
	if e = stripArchiveDerived(ctx, snapshot.Path); e != nil {
		return e
	}
	snapshot.SHA256, e = sourceDigest(ctx, snapshot.Path)
	if e != nil {
		return e
	}
	var id string
	if e = s.view(workContext(ctx, controlWork), func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT id FROM storage_migration WHERE activated=1").Scan(&id)
	}); e != nil {
		return e
	}
	if e = os.MkdirAll(filepath.Dir(destination), 0700); e != nil {
		return e
	}
	tmpID, e := newID()
	if e != nil {
		return e
	}
	tmpCopyID := "tmp_" + tmpID
	tempPath := filepath.Join(filepath.Dir(destination), ".backup-"+tmpID+".tmp")
	// Durably register temp_path & destination_path in controlled_copies BEFORE writing any backup bytes.
	if e = s.write(withBookkeepingSeq(workContext(ctx, controlWork)), func(tx *sql.Tx) error {
		if err := management(ctx, tx); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO controlled_copies(id,epoch,state,temp_path,destination_path) VALUES(?,?,'building',?,?)",
			tmpCopyID, snapshot.Stamp.AssetEpoch, tempPath, destination)
		return err
	}); e != nil {
		return e
	}
	published := false
	defer func() {
		rmErr := os.Remove(tempPath)
		removed := rmErr == nil || errors.Is(rmErr, os.ErrNotExist)
		cleanCtx := withBookkeepingSeq(workContext(context.WithoutCancel(ctx), controlWork))
		if published || removed {
			_ = s.write(cleanCtx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(cleanCtx, "DELETE FROM controlled_copies WHERE id=?", tmpCopyID)
				return err
			})
		} else {
			s.wakeMaintenance()
		}
	}()
	f, e := os.OpenFile(tempPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	z := zip.NewWriter(f)
	metadata, e := z.Create("storage.json")
	if e == nil {
		e = json.NewEncoder(metadata).Encode(deploymentArchive{archiveFormat, id, snapshot.SHA256})
	}
	if e == nil {
		var w io.Writer
		w, e = z.CreateHeader(&zip.FileHeader{Name: "ownward.sqlite", Method: zip.Store})
		if e == nil {
			var r *os.File
			r, e = os.Open(snapshot.Path)
			if e == nil {
				_, e = copyContext(ctx, w, r)
				e = errors.Join(e, r.Close())
			}
		}
	}
	e = errors.Join(e, z.Close(), f.Sync(), f.Close())
	if e != nil {
		return e
	}
	if _, e = os.Stat(snapshot.Path); e != nil {
		return e
	}
	e = s.write(workContext(ctx, controlWork), func(tx *sql.Tx) error {
		if s.isShuttingDown() {
			return ErrStoreShuttingDown
		}
		if err := management(ctx, tx); err != nil {
			return err
		}
		var hasCleaning bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM purge_operations WHERE state='cleaning')").Scan(&hasCleaning); err != nil {
			return err
		}
		if hasCleaning {
			return errors.New("备份期间检测到进行中的擦除清理，快照未发布")
		}
		nowStamp, sErr := ReadStoreStamp(ctx, tx)
		if sErr != nil {
			return sErr
		}
		if nowStamp.SystemID != snapshot.Stamp.SystemID ||
			nowStamp.ControlRevision != snapshot.Stamp.ControlRevision ||
			nowStamp.DeletionEpoch != snapshot.Stamp.DeletionEpoch {
			return errors.New("备份期间控制状态或擦除屏障已改变，快照未发布")
		}
		if err := publishNoOverwrite(tempPath, destination); err != nil {
			return err
		}
		published = true
		_, err := tx.ExecContext(ctx, "DELETE FROM controlled_copies WHERE id=?", tmpCopyID)
		return err
	})
	return e
}

func RestoreArchive(ctx context.Context, path, destination string, options Options) (contract.ControlState, error) {
	return RestoreArchiveWithOptions(ctx, path, destination, RestoreOptions{Options: options})
}

// RestoreArchiveWithOptions installs a verified sqlite_format=1 backup into a locked
// empty deployment directory (or resumes an interrupted restore of the same archive),
// staging strictly inside <data-dir>/.restore-staging-* and returning immediately.
func RestoreArchiveWithOptions(ctx context.Context, path, destination string, opts RestoreOptions) (outState contract.ControlState, retErr error) {
	var zero contract.ControlState
	if !filepath.IsAbs(destination) || !filepath.IsAbs(path) {
		return zero, errors.New("恢复路径必须为绝对路径")
	}
	destination = filepath.Clean(destination)
	if opts.Budget == nil {
		var err error
		opts.Budget, err = resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
		if err != nil {
			return zero, err
		}
	}

	meta, _, e := readArchiveManifest(path)
	if e != nil {
		return zero, e
	}

	journalPath := filepath.Join(destination, "restore.json")
	preJournalInfo, preJournalErr := os.Lstat(journalPath)
	if errors.Is(preJournalErr, os.ErrNotExist) {
		blank, bErr := isBlankDeploymentRoot(destination)
		if bErr != nil {
			return zero, bErr
		}
		if !blank {
			_, unpubJ, hasUnpub, uErr := findUnpublishedRestoreJournal(destination)
			if uErr != nil {
				return zero, uErr
			}
			if !hasUnpub {
				return zero, errors.New("恢复目标必须为空目录")
			}
			if unpubJ.Archive != meta {
				return zero, errors.New("恢复中的备份身份不匹配")
			}
		}
	} else if preJournalErr != nil {
		return zero, preJournalErr
	} else if preJournalInfo.Mode()&os.ModeSymlink != 0 || !preJournalInfo.Mode().IsRegular() {
		return zero, errors.New("恢复状态文件无效")
	}

	_, destStatErr := os.Stat(destination)
	hadDest := destStatErr == nil
	assetsDir := filepath.Join(destination, "assets")
	_, assetsStatErr := os.Stat(assetsDir)
	hadAssets := assetsStatErr == nil
	lockPath := filepath.Join(assetsDir, ".ownward.lock")
	_, lockStatErr := os.Stat(lockPath)
	hadLock := lockStatErr == nil

	if e := os.MkdirAll(assetsDir, 0700); e != nil {
		return zero, e
	}
	lock, e := LockDirectory(lockPath)
	if e != nil {
		if !hadAssets {
			_ = os.Remove(assetsDir)
		}
		if !hadDest {
			_ = os.Remove(destination)
		}
		return zero, fmt.Errorf("无法独占锁定恢复目标目录（请确认目标目录无运行中的服务）: %w", e)
	}
	var stage string
	stageCreated := false
	stageCleanAttempted := false
	wroteNewStageJournal := false
	hasExistingJournal := false
	durableInstallStarted := false
	completed := false
	simulatedCrash := false
	defer func() {
		if simulatedCrash {
			lock.Close()
			return
		}
		stageCleaned := !stageCreated
		var stageCleanErr error
		if stageCreated && !stageCleanAttempted {
			stageCleanErr = removeOwnedStage(stage, meta.ID)
			stageCleaned = stageCleanErr == nil
		}
		if !completed {
			if !stageCleaned {
				if stageCleanErr != nil {
					retErr = errors.Join(retErr, fmt.Errorf("清理恢复暂存目录未完成，已保留恢复归属记录: %w", stageCleanErr))
				}
				lock.Close()
				return
			}
			removeCreatedShell := false
			if wroteNewStageJournal {
				if !durableInstallStarted && !hasExistingJournal {
					if rmErr := os.Remove(journalPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
						retErr = errors.Join(retErr, rmErr)
					} else {
						removeCreatedShell = true
					}
				} else {
					if jErr := writeDurableJSON(journalPath, restoreJournal{Archive: meta}); jErr != nil {
						retErr = errors.Join(retErr, jErr)
					}
				}
			} else if !hasExistingJournal {
				removeCreatedShell = true
			}
			lock.Close()
			if removeCreatedShell {
				if !hadLock {
					_ = os.Remove(lockPath)
				}
				if !hadAssets {
					_ = os.Remove(assetsDir)
				}
				if !hadDest {
					_ = os.Remove(destination)
				}
			}
			return
		}
		lock.Close()
	}()

	// Re-verify blankness / owned journal under the exclusive directory lock BEFORE creating staging.
	var existingJournal restoreJournal
	journalErr := readSmallJSON(journalPath, &existingJournal)
	if errors.Is(journalErr, os.ErrNotExist) {
		tmpJournalPath, unpubJ, hasUnpub, uErr := findUnpublishedRestoreJournal(destination)
		if uErr != nil {
			return zero, uErr
		}
		if hasUnpub {
			if unpubJ.Archive != meta {
				return zero, errors.New("恢复中的备份身份不匹配")
			}
			if pErr := replaceDurable(tmpJournalPath, journalPath); pErr != nil {
				return zero, pErr
			}
			journalErr = readSmallJSON(journalPath, &existingJournal)
		}
	}
	hasExistingJournal = journalErr == nil
	if journalErr != nil && !errors.Is(journalErr, os.ErrNotExist) {
		return zero, journalErr
	}
	if hasExistingJournal {
		if existingJournal.Archive != meta {
			return zero, errors.New("恢复中的备份身份不匹配")
		}
		if err := validateOwnedRestoreDestination(destination, existingJournal); err != nil {
			return zero, err
		}
		if existingJournal.Stage != "" {
			if err := removeOwnedStage(filepath.Join(destination, existingJournal.Stage), meta.ID); err != nil {
				return zero, err
			}
		}
		if err := cleanupVerifiedOwnedRestoreTemps(destination, meta, ""); err != nil {
			return zero, err
		}
	} else {
		blank, bErr := isBlankDeploymentRoot(destination)
		if bErr != nil {
			return zero, bErr
		}
		if !blank {
			return zero, errors.New("恢复目标必须为空目录")
		}
	}

	stageNonce, e := newInstanceID()
	if e != nil {
		return zero, e
	}
	stageName := ".restore-staging-" + stageNonce
	stage = filepath.Join(destination, stageName)
	if e = writeDurableJSON(journalPath, restoreJournal{Archive: meta, Stage: stageName}); e != nil {
		return zero, e
	}
	wroteNewStageJournal = true
	if e = os.Mkdir(stage, 0700); e != nil {
		return zero, e
	}
	stageCreated = true

	_, dbpath, e := extractArchiveToStage(ctx, path, stage)
	if e != nil {
		return zero, e
	}
	if opts.afterStagePrepared != nil {
		if hErr := opts.afterStagePrepared(stage, dbpath); hErr != nil {
			if errors.Is(hErr, errSimulatedRestoreCrash) {
				simulatedCrash = true
			}
			return zero, hErr
		}
	}

	stageIns, iErr := InspectStoreCopy(ctx, stage, meta.ID)
	if iErr != nil {
		return zero, fmt.Errorf("校验备份数据库结构失败: %w", iErr)
	}
	if !stageIns.StructureValid {
		return zero, fmt.Errorf("备份数据库结构无效: %s", stageIns.StructureIssue)
	}
	if stageIns.SQLiteFormat != CurrentSQLiteFormat {
		return zero, fmt.Errorf("备份数据库格式版本不受支持（sqlite_format=%d，要求 %d）", stageIns.SQLiteFormat, CurrentSQLiteFormat)
	}
	if stageIns.HasPendingPurge {
		return zero, errors.New("备份快照包含未完成的擦除清理（cleaning），拒绝恢复")
	}

	initial := contract.ControlState{
		Schema:                 contract.ControlStateSchema,
		Revision:               1,
		ActiveComposition:      "restored",
		ActiveKernelGeneration: "restored",
	}
	if opts.InitialControl != nil {
		initial = *opts.InitialControl
	}
	dc := CurrentDataContract("", "", 0)
	if opts.DataContract != nil {
		dc = *opts.DataContract
	} else if stageIns.ActiveVectorSpace != "" {
		dc = CurrentDataContract("local-embedding", stageIns.ActiveVectorSpace, SupportedVectorDimensions)
	}
	srcDC, cErr := extractInspectedDataContract(stageIns, dc)
	if cErr != nil {
		return zero, cErr
	}
	if srcDC.StorageFormat != dc.StorageFormat || srcDC.AssetSchema != dc.AssetSchema || srcDC.DerivedLayout > dc.DerivedLayout {
		return zero, fmt.Errorf("备份数据库权威契约与当前程序不兼容（storage=%s, asset=%s, derived_layout=%d）", srcDC.StorageFormat, srcDC.AssetSchema, srcDC.DerivedLayout)
	}
	// Support cross-derived_schema or older derived_layout backup by stripping to empty derived state.
	if srcDC.DerivedSchema != dc.DerivedSchema || srcDC.DerivedLayout < dc.DerivedLayout || stageIns.DerivedStateMode != DerivedStateEmpty {
		if err := stripArchiveDerived(ctx, dbpath); err != nil {
			return zero, fmt.Errorf("剥离备份派生层失败: %w", err)
		}
	}

	s, e := Open(ctx, dbpath, Options{Budget: opts.Budget, paused: true})
	if e != nil {
		return zero, e
	}
	var integrity string
	e = s.writer.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity)
	if e == nil && integrity != "ok" {
		e = errors.New("备份数据库完整性检查失败")
	}
	if e == nil {
		e = s.checkActivated(ctx, meta.ID)
	}
	if e == nil {
		e = sanitizeRestoredStore(ctx, s, initial, &dc)
	}
	if e == nil {
		zero, e = (&ControlAuthority{s}).readControlState()
	}
	e = errors.Join(e, s.Close())
	if e != nil {
		return contract.ControlState{}, e
	}

	if hasExistingJournal {
		if e = rejectSymlinkTree(filepath.Join(destination, "stores", meta.ID)); e != nil {
			return zero, e
		}
	}
	durableInstallStarted = true

	if e = writeDurableJSON(filepath.Join(destination, "assets", "manifest.json"), storagePointer{ActiveMarkerFormat, meta.ID}); e != nil {
		return zero, e
	}
	if e = os.MkdirAll(filepath.Join(destination, "stores", meta.ID), 0700); e != nil {
		return zero, e
	}
	if e = replaceDurable(dbpath, filepath.Join(destination, "stores", meta.ID, "ownward.sqlite")); e != nil {
		return zero, e
	}
	if e = writeDurableJSON(filepath.Join(destination, "storage.json"), storagePointer{storageFormat, meta.ID}); e != nil {
		return zero, e
	}
	if e = removeOwnedStage(stage, meta.ID); e != nil {
		stageCleanAttempted = true
		return zero, fmt.Errorf("清理恢复暂存目录未完成，已保留恢复归属记录: %w", e)
	}
	stageCreated = false
	if e = cleanupVerifiedOwnedRestoreTemps(destination, meta, ""); e != nil {
		return zero, e
	}
	if e = os.Remove(journalPath); e != nil && !errors.Is(e, os.ErrNotExist) {
		return zero, e
	}
	completed = true
	return zero, nil
}

func extractArchiveToStage(ctx context.Context, archivePath, stage string) (deploymentArchive, string, error) {
	var meta deploymentArchive
	z, e := zip.OpenReader(archivePath)
	if e != nil {
		return meta, "", e
	}
	defer z.Close()
	var db *zip.File
	seen := map[string]bool{}
	for _, f := range z.File {
		if seen[f.Name] || f.Mode()&os.ModeSymlink != 0 || f.FileInfo().IsDir() {
			return meta, "", errors.New("备份条目无效")
		}
		seen[f.Name] = true
		switch f.Name {
		case "storage.json":
			if f.UncompressedSize64 > 4096 {
				return meta, "", errors.New("备份清单过大")
			}
			r, e := f.Open()
			if e != nil {
				return meta, "", e
			}
			e = json.NewDecoder(r).Decode(&meta)
			r.Close()
			if e != nil {
				return meta, "", e
			}
		case "ownward.sqlite":
			db = f
		default:
			return meta, "", errors.New("备份含未声明条目")
		}
	}
	if db == nil || meta.Format != archiveFormat || !validStoreID(meta.ID) || len(meta.SHA256) != 64 {
		return meta, "", errors.New("备份身份无效")
	}
	if e = resourcebudget.CheckFree(filepath.Join(stage, "storage.json"), db.UncompressedSize64+64*uint64(resourcebudget.MiB)); e != nil {
		return meta, "", e
	}
	dbpath := filepath.Join(stage, "stores", meta.ID, "ownward.sqlite")
	if e = os.MkdirAll(filepath.Dir(dbpath), 0700); e != nil {
		return meta, "", e
	}
	in, e := db.Open()
	if e != nil {
		return meta, "", e
	}
	out, e := os.OpenFile(dbpath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		in.Close()
		return meta, "", e
	}
	h := sha256.New()
	_, e = copyContext(ctx, io.MultiWriter(out, h), in)
	e = errors.Join(e, in.Close(), out.Sync(), out.Close())
	if e != nil {
		return meta, "", e
	}
	if hex.EncodeToString(h.Sum(nil)) != meta.SHA256 {
		return meta, "", errors.New("备份正文摘要不匹配")
	}
	return meta, dbpath, nil
}

func sanitizeRestoredStore(ctx context.Context, s *Store, initial contract.ControlState, dc *DataContract) error {
	instID, err := newInstanceID()
	if err != nil {
		return err
	}
	confirmSecret, err := newSecretHex()
	if err != nil {
		return err
	}
	if err := s.write(withAuditSeq(ctx), func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, "DELETE FROM controlled_copies; DELETE FROM rebuild_state; DELETE FROM scrub_payloads; DELETE FROM reclaim_jobs; DELETE FROM staging_owners; DELETE FROM reclaim_estimates;"); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "DELETE FROM purge_targets WHERE operation NOT IN (SELECT id FROM purge_operations WHERE scope='asset' AND state='completed')"); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "DELETE FROM purge_operations WHERE NOT (scope='asset' AND state='completed')"); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "UPDATE purge_operations SET error=''"); e != nil {
			return e
		}
		const tier2SearchablePayloadsSQL = "SELECT payload FROM searchable_assets"
		const tier1RetainedPayloadsSQL = "SELECT payload FROM searchable_assets UNION SELECT ao.payload FROM asset_originals ao JOIN searchable_assets sa ON sa.id=ao.asset"
		for _, stmt := range []string{
			"DELETE FROM asset_originals WHERE asset NOT IN (SELECT id FROM searchable_assets)",
			"DELETE FROM postings WHERE payload NOT IN (SELECT id FROM lexical_payload_ids WHERE payload IN (" + tier2SearchablePayloadsSQL + "))",
			"DELETE FROM lexical_payload_ids WHERE payload NOT IN (" + tier2SearchablePayloadsSQL + ")",
			"DELETE FROM lexical_documents WHERE payload NOT IN (" + tier2SearchablePayloadsSQL + ")",
			"DELETE FROM lexical_contexts WHERE payload NOT IN (" + tier2SearchablePayloadsSQL + ")",
			"DELETE FROM explicit_links WHERE payload NOT IN (" + tier2SearchablePayloadsSQL + ")",
			"DELETE FROM content_chunks WHERE payload NOT IN (" + tier1RetainedPayloadsSQL + ")",
			"DELETE FROM payloads WHERE id NOT IN (" + tier1RetainedPayloadsSQL + ")",
		} {
			if _, e := tx.ExecContext(ctx, stmt); e != nil {
				return e
			}
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO lexical_stats(singleton, documents, terms)
 SELECT 1, count(*), coalesce(sum(d.length), 0)
 FROM searchable_assets a JOIN lexical_documents d ON d.payload=a.payload
 ON CONFLICT(singleton) DO UPDATE SET documents=excluded.documents, terms=excluded.terms`); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "INSERT INTO store_meta(key,value) VALUES('instance_id',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", instID); e != nil {
			return e
		}
		var rawHdr []byte
		var cs contract.ControlState
		if hErr := tx.QueryRowContext(ctx, "SELECT data FROM authority_header WHERE singleton=1").Scan(&rawHdr); hErr == nil {
			var dErr error
			if cs, dErr = decodePersistedControlHeader(rawHdr); dErr != nil {
				return fmt.Errorf("备份权威控制头解析失败: %w", dErr)
			}
		} else if !errors.Is(hErr, sql.ErrNoRows) {
			return hErr
		}
		var accSys string
		var accDelEpoch uint64
		if aErr := tx.QueryRowContext(ctx, "SELECT system, deletion_epoch FROM access_header WHERE singleton=1").Scan(&accSys, &accDelEpoch); aErr != nil && !errors.Is(aErr, sql.ErrNoRows) {
			return aErr
		}
		accSys = strings.TrimSpace(accSys)
		cs.Schema = contract.UserControlStateSchema
		cs.Stopping = false
		cs.ConfirmSecret = confirmSecret
		if initial.ActiveComposition != "" && initial.ActiveComposition != "restored" {
			cs.ActiveComposition = initial.ActiveComposition
		} else if cs.ActiveComposition == "" {
			cs.ActiveComposition = "restored"
		}
		if initial.ActiveKernelGeneration != "" && initial.ActiveKernelGeneration != "restored" {
			cs.ActiveKernelGeneration = initial.ActiveKernelGeneration
		} else if cs.ActiveKernelGeneration == "" {
			cs.ActiveKernelGeneration = "restored"
		}
		if cs.InformationControl == nil {
			cs.InformationControl = &contract.InformationControlState{}
		}
		if accDelEpoch > cs.InformationControl.DeletionRevision {
			cs.InformationControl.DeletionRevision = accDelEpoch
		}
		cs.InformationControl.SystemID = strings.TrimSpace(cs.InformationControl.SystemID)
		if cs.InformationControl.SystemID != "" && accSys != "" && cs.InformationControl.SystemID != accSys {
			return errors.New("备份权威控制头与访问控制头体系身份冲突")
		}
		if cs.InformationControl.SystemID == "" {
			cs.InformationControl.SystemID = accSys
		}
		if cs.InformationControl.SystemID == "" {
			var hasAnyAssets bool
			_ = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM assets)").Scan(&hasAnyAssets)
			if hasAnyAssets && dc != nil && dc.StorageFormat != "" {
				return errors.New("备份缺少权威控制体系身份，拒绝恢复")
			}
			sysID, sErr := newSystemID()
			if sErr != nil {
				return sErr
			}
			cs.InformationControl.SystemID = sysID
		}
		cs.Revision++
		if _, e := tx.ExecContext(ctx, `INSERT INTO access_header(singleton,system,revision,deletion_epoch,stopping)
 VALUES(1,?,?,?,0)
 ON CONFLICT(singleton) DO UPDATE SET
  system=excluded.system,
  revision=excluded.revision,
  deletion_epoch=max(access_header.deletion_epoch,excluded.deletion_epoch),
  stopping=0`,
			cs.InformationControl.SystemID, cs.Revision, cs.InformationControl.DeletionRevision); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "INSERT INTO store_meta(key,value) VALUES('deletion_epoch',?) ON CONFLICT(key) DO UPDATE SET value=max(store_meta.value,excluded.value)", cs.InformationControl.DeletionRevision); e != nil {
			return e
		}
		encoded, e := encodePersistedControlHeader(cs)
		if e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "INSERT INTO authority_header(singleton,data) VALUES(1,?) ON CONFLICT(singleton) DO UPDATE SET data=excluded.data", encoded); e != nil {
			return e
		}
		if dc != nil {
			var hasGen bool
			if e := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM derived_state WHERE singleton=1)").Scan(&hasGen); e != nil {
				return e
			}
			mode := DerivedStateEmpty
			if hasGen {
				mode = DerivedStatePopulated
			}
			if e := writeStoreCompatTx(ctx, tx, *dc, mode); e != nil {
				return e
			}
		}
		return nil
	}); err != nil {
		return err
	}
	_, err = s.writer.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	return err
}

func ReadDeploymentControl(ctx context.Context, root string, options Options) (contract.ControlState, error) {
	options.PauseMaintenance = true
	s, e := OpenDeployment(ctx, root, DeploymentOptions{Options: options})
	if e != nil {
		return contract.ControlState{}, e
	}
	defer s.Close()
	return (&ControlAuthority{s}).readControlState()
}

func ReadDeploymentIdentity(ctx context.Context, root string) (contract.ControlState, error) {
	ins, err := InspectDeployment(ctx, root)
	if err != nil {
		return contract.ControlState{}, err
	}
	if ins.Kind != DeploymentSQLite {
		return contract.ControlState{}, os.ErrNotExist
	}
	if !ins.HasControl {
		if ins.StructureIssue != "" {
			return contract.ControlState{}, errors.New(ins.StructureIssue)
		}
		return contract.ControlState{}, errors.New("活动存储缺少权威控制身份")
	}
	return ins.ControlState, nil
}
