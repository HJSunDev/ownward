package boundedstore

import (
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

	"github.com/HJSunDev/ownward/internal/resourcebudget"
)

const ActiveMarkerFormat = "ownward.deployment-marker/active-v1"
const storageFormat = "ownward.sqlite-storage/v1"

type storagePointer struct {
	Format string `json:"format"`
	ID     string `json:"id"`
}

type deploymentInitState struct {
	ID string `json:"id"`
}

func rejectSymlinkTree(path string) error {
	return filepath.WalkDir(path, func(_ string, d os.DirEntry, e error) error {
		if errors.Is(e, os.ErrNotExist) {
			return nil
		}
		if e != nil {
			return e
		}
		if d.Type()&os.ModeSymlink != 0 {
			return errors.New("资料目录不得包含符号链接")
		}
		return nil
	})
}

func isKnownRuntimeStartupEntry(entry os.DirEntry) bool {
	if entry.Type()&os.ModeSymlink != 0 || entry.IsDir() || !entry.Type().IsRegular() {
		return false
	}
	switch entry.Name() {
	case "mcp-service.lock", "service.lock", "mcp-service.log":
		return true
	default:
		return false
	}
}

func isBlankDeploymentRoot(root string) (bool, error) {
	return isBlankDeploymentRootAllowingInit(root, false)
}

func isBlankDeploymentRootAllowingInit(root string, allowInit bool) (bool, error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if allowInit && name == ".init.json" && entry.Type().IsRegular() {
			continue
		}
		if name != "assets" && name != "runtime" && name != "scratch" {
			return false, nil
		}
		if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			return false, nil
		}
		sub, sErr := os.ReadDir(filepath.Join(root, name))
		if sErr != nil {
			return false, sErr
		}
		for _, item := range sub {
			if name == "assets" && item.Name() == ".ownward.lock" && item.Type().IsRegular() {
				continue
			}
			if name == "runtime" && isKnownRuntimeStartupEntry(item) {
				continue
			}
			return false, nil
		}
	}
	return true, nil
}

type DeploymentOptions struct {
	Options
	VectorSpace  string
	DataContract *DataContract
	Initialize   func(context.Context, *Store, string) error
	Assess       func(DeploymentInspection) error
	Lease        io.Closer
	checkpoint   func(string) error
}

type borrowedLock struct{}

func (borrowedLock) Close() error { return nil }

func ReplaceFileDurable(from, to string) error {
	return replaceDurable(from, to)
}

func writeDurableJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".storage-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	return replaceDurable(f.Name(), path)
}

func readSmallJSON(path string, value any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return errors.New("存储状态文件无效")
	}
	d := json.NewDecoder(f)
	if err = d.Decode(value); err != nil {
		return err
	}
	var extra any
	if err = d.Decode(&extra); err != io.EOF {
		return errors.New("存储状态包含多余内容")
	}
	return nil
}

func validStoreID(id string) bool {
	_, err := hex.DecodeString(id)
	return len(id) == 48 && err == nil && strings.ToLower(id) == id
}

func decodeStrictInitStateFile(path string) (deploymentInitState, bool) {
	var st deploymentInitState
	if !readStrictRegularJSON(path, 1024, &st) {
		return deploymentInitState{}, false
	}
	if !validStoreID(st.ID) {
		return deploymentInitState{}, false
	}
	return st, true
}

func findUnpublishedInitJournal(root string) (string, deploymentInitState, bool) {
	if err := rejectSymlinkTree(root); err != nil {
		return "", deploymentInitState{}, false
	}
	for _, existing := range []string{"storage.json", "restore.json", ".init.json"} {
		if _, err := os.Lstat(filepath.Join(root, existing)); !errors.Is(err, os.ErrNotExist) {
			return "", deploymentInitState{}, false
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", deploymentInitState{}, false
	}
	var chosenPath string
	var chosenState deploymentInitState
	found := false
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 {
			return "", deploymentInitState{}, false
		}
		name := entry.Name()
		if !entry.IsDir() {
			if !entry.Type().IsRegular() || !isDurableWriteTempFile(name) {
				return "", deploymentInitState{}, false
			}
			full := filepath.Join(root, name)
			st, ok := decodeStrictInitStateFile(full)
			if !ok {
				return "", deploymentInitState{}, false
			}
			if !found {
				chosenPath = full
				chosenState = st
				found = true
			} else if st.ID != chosenState.ID {
				return "", deploymentInitState{}, false
			}
			continue
		}
		if name != "assets" && name != "runtime" && name != "scratch" {
			return "", deploymentInitState{}, false
		}
		sub, sErr := os.ReadDir(filepath.Join(root, name))
		if sErr != nil {
			return "", deploymentInitState{}, false
		}
		for _, item := range sub {
			if name == "assets" && item.Name() == ".ownward.lock" && item.Type().IsRegular() {
				continue
			}
			if name == "runtime" && isKnownRuntimeStartupEntry(item) {
				continue
			}
			return "", deploymentInitState{}, false
		}
	}
	return chosenPath, chosenState, found
}

func isVerifiedInitTemp(path, id string) bool {
	if init, ok := decodeStrictInitStateFile(path); ok {
		return init.ID == id
	}
	p, ok := decodeStrictStoragePointerFile(path, storageFormat)
	return ok && p.ID == id
}
func cleanupVerifiedOwnedInitTemps(root, storeID string) error {
	rootEntries, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, entry := range rootEntries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || !entry.Type().IsRegular() || !isDurableWriteTempFile(entry.Name()) {
			continue
		}
		full := filepath.Join(root, entry.Name())
		if !isVerifiedInitTemp(full, storeID) {
			continue
		}
		if rErr := os.Remove(full); rErr != nil && !errors.Is(rErr, os.ErrNotExist) {
			return rErr
		}
	}
	assetsDir := filepath.Join(root, "assets")
	assetEntries, aErr := os.ReadDir(assetsDir)
	if aErr != nil && !errors.Is(aErr, os.ErrNotExist) {
		return aErr
	}
	for _, item := range assetEntries {
		if item.IsDir() || item.Type()&os.ModeSymlink != 0 || !item.Type().IsRegular() || !isDurableWriteTempFile(item.Name()) {
			continue
		}
		full := filepath.Join(assetsDir, item.Name())
		if !isVerifiedOwnedAssetsTempFile(full, storeID) {
			continue
		}
		if rErr := os.Remove(full); rErr != nil && !errors.Is(rErr, os.ErrNotExist) {
			return rErr
		}
	}
	return nil
}

func sourceDigest(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return "absent", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("存储文件不是普通文件")
	}
	h := sha256.New()
	if _, err = copyContext(ctx, h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyRegularFile(ctx context.Context, src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("源存储文件不是普通文件")
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = copyContext(ctx, out, in)
	err = errors.Join(err, out.Sync(), out.Close())
	return err
}

func recoverCopiedSQLiteWAL(ctx context.Context, dbPath string) error {
	db, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA mmap_size=0; PRAGMA cache_size=-1024; PRAGMA temp_store=FILE; PRAGMA journal_mode=WAL; PRAGMA wal_checkpoint(TRUNCATE);"); err != nil {
		return err
	}
	return nil
}

func OpenDeployment(ctx context.Context, root string, options DeploymentOptions) (*Store, error) {
	if !filepath.IsAbs(root) || options.Budget == nil {
		return nil, errors.New("缺少绝对资料目录或共享预算")
	}
	root = filepath.Clean(root)

	borrowedOuter := options.Lease != nil
	if !borrowedOuter {
		if _, sErr := os.Lstat(filepath.Join(root, "storage.json")); errors.Is(sErr, os.ErrNotExist) {
			if _, iErr := os.Lstat(filepath.Join(root, ".init.json")); errors.Is(iErr, os.ErrNotExist) {
				if _, rErr := os.Lstat(filepath.Join(root, "restore.json")); errors.Is(rErr, os.ErrNotExist) {
					blank, bErr := isBlankDeploymentRoot(root)
					if bErr != nil {
						return nil, bErr
					}
					if !blank {
						_, _, hasUnpubRestore, _ := findUnpublishedRestoreJournal(root)
						_, _, hasUnpubInit := findUnpublishedInitJournal(root)
						if !hasUnpubRestore && !hasUnpubInit {
							return nil, errors.New("资料目录非空但缺少活动存储指针，拒绝作为新库打开")
						}
					}
				}
			}
		}
	}

	assets := filepath.Join(root, "assets")
	if err := os.MkdirAll(assets, 0700); err != nil {
		return nil, err
	}
	var lock io.Closer
	if borrowedOuter {
		lock = borrowedLock{}
	} else {
		var err error
		lock, err = LockDirectory(filepath.Join(assets, ".ownward.lock"))
		if err != nil {
			return nil, err
		}
	}
	owned := false
	defer func() {
		if !owned {
			lock.Close()
		}
	}()

	if _, e := os.Lstat(filepath.Join(root, "restore.json")); e == nil {
		return nil, errors.New("备份恢复尚未完成，请使用同一备份继续恢复")
	} else if !errors.Is(e, os.ErrNotExist) {
		return nil, e
	}
	if _, _, hasUnpubRestore, uErr := findUnpublishedRestoreJournal(root); uErr != nil {
		return nil, uErr
	} else if hasUnpubRestore {
		return nil, errors.New("备份恢复尚未完成，请使用同一备份继续恢复")
	}

	initPath := filepath.Join(root, ".init.json")
	var initState deploymentInitState
	initErr := readSmallJSON(initPath, &initState)
	if errors.Is(initErr, os.ErrNotExist) {
		if tmpInitPath, unpubInit, ok := findUnpublishedInitJournal(root); ok {
			if pErr := replaceDurable(tmpInitPath, initPath); pErr != nil {
				return nil, pErr
			}
			if entries, rErr := os.ReadDir(root); rErr == nil {
				for _, entry := range entries {
					if !entry.IsDir() && entry.Type().IsRegular() && isDurableWriteTempFile(entry.Name()) {
						full := filepath.Join(root, entry.Name())
						if st, ok := decodeStrictInitStateFile(full); ok && st.ID == unpubInit.ID {
							_ = os.Remove(full)
						}
					}
				}
			}
			initErr = readSmallJSON(initPath, &initState)
		}
	}
	if initErr != nil && !errors.Is(initErr, os.ErrNotExist) {
		return nil, initErr
	}
	hasInit := initErr == nil

	var pointer storagePointer
	pointerErr := readSmallJSON(filepath.Join(root, "storage.json"), &pointer)
	if pointerErr != nil && !errors.Is(pointerErr, os.ErrNotExist) {
		return nil, pointerErr
	}
	if pointerErr == nil && (pointer.Format != storageFormat || !validStoreID(pointer.ID)) {
		return nil, errors.New("活动存储身份无效")
	}

	if hasInit {
		if !validStoreID(initState.ID) {
			return nil, errors.New("初始化状态身份无效")
		}
		if pointerErr == nil {
			if pointer.ID != initState.ID {
				return nil, errors.New("初始化状态与活动存储身份冲突")
			}
			if err := cleanupVerifiedOwnedInitTemps(root, initState.ID); err != nil {
				return nil, err
			}
			_ = os.Remove(initPath)
			hasInit = false
		} else {
			if err := validateRecoveryDirectory(root, initState.ID, "", func(name string) bool {
				return name == ".init.json" || (isDurableWriteTempFile(name) && isVerifiedInitTemp(filepath.Join(root, name), initState.ID))
			}); err != nil {
				return nil, err
			}
			staleStore := filepath.Join(root, "stores", initState.ID)
			for _, name := range []string{"ownward.sqlite", "ownward.sqlite-wal", "ownward.sqlite-shm", "ownward.sqlite-journal", ".ownward.lock"} {
				if err := os.Remove(filepath.Join(staleStore, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
					return nil, err
				}
			}
			if err := os.Remove(staleStore); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			_ = os.Remove(filepath.Join(root, "stores"))
			manifestPath := filepath.Join(assets, "manifest.json")
			var marker storagePointer
			if mErr := readSmallJSON(manifestPath, &marker); mErr == nil {
				if marker.Format != ActiveMarkerFormat || marker.ID != initState.ID {
					return nil, errors.New("存储隔离标记与初始化身份冲突")
				}
				if err := os.Remove(manifestPath); err != nil && !errors.Is(err, os.ErrNotExist) {
					return nil, err
				}
			} else if !errors.Is(mErr, os.ErrNotExist) {
				return nil, mErr
			}
			if err := cleanupVerifiedOwnedInitTemps(root, initState.ID); err != nil {
				return nil, err
			}
			blank, bErr := isBlankDeploymentRootAllowingInit(root, true)
			if bErr != nil {
				return nil, bErr
			}
			if !blank {
				return nil, errors.New("资料目录非空但缺少活动存储指针，拒绝作为新库打开")
			}
			if err := os.Remove(initPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			hasInit = false
		}
	}

	if options.Assess != nil && pointerErr == nil {
		ins, iErr := InspectDeployment(ctx, root, InspectOptions{LockHeld: true})
		if iErr != nil {
			return nil, iErr
		}
		if aErr := options.Assess(ins); aErr != nil {
			return nil, aErr
		}
	}

	initializingFresh := false
	id := pointer.ID
	if pointerErr != nil {
		blank, bErr := isBlankDeploymentRoot(root)
		if bErr != nil {
			return nil, bErr
		}
		if !blank {
			return nil, errors.New("资料目录非空但缺少活动存储指针，拒绝作为新库打开")
		}
		if err := resourcebudget.CheckFree(filepath.Join(root, "storage.json"), 64*uint64(resourcebudget.MiB)); err != nil {
			return nil, err
		}
		var idErr error
		id, idErr = newID()
		if idErr != nil {
			return nil, idErr
		}
		if err := writeDurableJSON(initPath, deploymentInitState{ID: id}); err != nil {
			return nil, err
		}
		if err := deploymentCheckpoint(options, "intent"); err != nil {
			return nil, err
		}
		initializingFresh = true
	} else {
		var marker storagePointer
		if err := readSmallJSON(filepath.Join(assets, "manifest.json"), &marker); err != nil || marker.Format != ActiveMarkerFormat || marker.ID != id {
			return nil, errors.New("存储隔离标记与活动存储身份不一致")
		}
	}

	path := filepath.Join(root, "stores", id, "ownward.sqlite")
	if !initializingFresh {
		if _, err := os.Stat(path); err != nil {
			return nil, fmt.Errorf("活动存储缺失: %w", err)
		}
	}
	opts := options.Options
	opts.deliveryRoot = root
	opts.lease, opts.paused = borrowedLock{}, true
	s, err := Open(ctx, path, opts)
	if err != nil {
		return nil, err
	}
	defer func() {
		if !owned && s != nil {
			s.Close()
		}
	}()
	if initializingFresh {
		if err = s.beginMigration(ctx, id); err != nil {
			return nil, err
		}
		if options.Initialize != nil {
			if err = options.Initialize(ctx, s, root); err != nil {
				return nil, err
			}
		}
		if err = s.activateMigration(ctx, id); err != nil {
			return nil, err
		}
		if err = deploymentCheckpoint(options, "activated"); err != nil {
			return nil, err
		}
		if _, err = s.writer.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			return nil, err
		}
		if err = writeDurableJSON(filepath.Join(assets, "manifest.json"), storagePointer{Format: ActiveMarkerFormat, ID: id}); err != nil {
			return nil, err
		}
		if err = deploymentCheckpoint(options, "isolated-marker"); err != nil {
			return nil, err
		}
		if err = deploymentCheckpoint(options, "pointer"); err != nil {
			return nil, err
		}
		if err = writeDurableJSON(filepath.Join(root, "storage.json"), storagePointer{Format: storageFormat, ID: id}); err != nil {
			return nil, err
		}
		_ = cleanupVerifiedOwnedInitTemps(root, id)
		if err = os.Remove(initPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if err = deploymentCheckpoint(options, "cleaned"); err != nil {
			return nil, err
		}
	}
	if err = s.checkActivated(ctx, id); err != nil {
		return nil, err
	}
	if !initializingFresh && strings.TrimSpace(options.VectorSpace) != "" {
		if err = s.EnsureEmptyDerivedSpaceInitialized(ctx, options.VectorSpace); err != nil {
			return nil, err
		}
	}
	s.root = root
	s.storeID = id
	s.lock = lock
	s.allowMaintenanceStart = !options.paused && !options.PauseMaintenance
	if s.allowMaintenanceStart {
		s.startMaintenance()
	}
	owned = true
	return s, nil
}

func deploymentCheckpoint(o DeploymentOptions, phase string) error {
	if o.checkpoint != nil {
		return o.checkpoint(phase)
	}
	return nil
}

func (s *Store) beginMigration(ctx context.Context, id string) error {
	_, err := s.writer.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS storage_migration(id TEXT PRIMARY KEY, activated INTEGER NOT NULL DEFAULT 0); INSERT OR IGNORE INTO storage_migration(id) VALUES(?)`, id)
	if err != nil {
		return err
	}
	var count int
	if err = s.writer.QueryRowContext(ctx, "SELECT count(*) FROM storage_migration").Scan(&count); err != nil {
		return err
	}
	if count != 1 {
		return errors.New("目标含有其他活动身份")
	}
	return nil
}

func (s *Store) checkActivated(ctx context.Context, id string) error {
	var active bool
	if err := s.writer.QueryRowContext(ctx, "SELECT activated FROM storage_migration WHERE id=?", id).Scan(&active); err != nil {
		return err
	}
	if !active {
		return errors.New("存储尚未激活")
	}
	return nil
}

func (s *Store) activateMigration(ctx context.Context, id string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		r, err := tx.ExecContext(ctx, "UPDATE storage_migration SET activated=1 WHERE id=?", id)
		if err != nil {
			return err
		}
		if n, err := r.RowsAffected(); err != nil || n != 1 {
			return errors.New("活动身份不存在")
		}
		return nil
	})
}
