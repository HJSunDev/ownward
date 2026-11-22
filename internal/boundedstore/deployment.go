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
	case "mcp-service.lock", "service.lock", "mcp-service.log", "mcp-service.probing.json", "service-probing.flag":
		return true
	default:
		return false
	}
}

func isBlankDeploymentRoot(root string) (bool, error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		name := entry.Name()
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

// DeploymentOptions keeps initialization inside the closed migration write gate.
// Initialize may only reuse local state; it must not invoke a semantic model.
type DeploymentOptions struct {
	Options
	VectorSpace            string
	Initialize             func(context.Context, *Store, string) error
	Assess                 func(DeploymentInspection) error
	Lease                  io.Closer // Caller already holds assets/.ownward.lock (e.g. verifying borrow).
	AllowVerifyingTargetID string    // Opens stores/<id> directly during UpgradePhaseVerifying while assets/manifest.json stays upgrading-v1.
	checkpoint             func(string) error
}

type borrowedLock struct{}

func (borrowedLock) Close() error { return nil }

// ReplaceFileDurable atomically and durably replaces to with from without
// unlinking to beforehand (using MoveFileExW on Windows and rename+dirsync elsewhere).
func ReplaceFileDurable(from, to string) error {
	return replaceDurable(from, to)
}

func writeDurableJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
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
		return "", errors.New("迁移来源不是普通文件")
	}
	h := sha256.New()
	if _, err = copyContext(ctx, h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// OpenDeployment holds the legacy lock from source isolation until the last
// SQLite connection closes. A target is never returned before activation.
func OpenDeployment(ctx context.Context, root string, options DeploymentOptions) (*Store, error) {
	if !filepath.IsAbs(root) || options.Budget == nil {
		return nil, errors.New("缺少绝对资料目录或共享预算")
	}
	root = filepath.Clean(root)
	borrowedOuter := options.Lease != nil
	if !borrowedOuter && options.AllowVerifyingTargetID == "" {
		if _, sErr := os.Lstat(filepath.Join(root, "storage.json")); errors.Is(sErr, os.ErrNotExist) {
			if _, iErr := os.Lstat(filepath.Join(root, ".init.json")); errors.Is(iErr, os.ErrNotExist) {
				if _, rErr := os.Lstat(filepath.Join(root, "restore.json")); errors.Is(rErr, os.ErrNotExist) {
					if _, uErr := os.Lstat(filepath.Join(root, "upgrade.json")); errors.Is(uErr, os.ErrNotExist) {
						blank, bErr := isBlankDeploymentRoot(root)
						if bErr != nil {
							return nil, bErr
						}
						if !blank {
							return nil, errors.New("资料目录非空但缺少首版活动存储指针，拒绝作为新库打开或隐式迁移")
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

	// Handle explicit verifying borrowed-lock open BEFORE flipping storage.json/retired-v1.
	if options.AllowVerifyingTargetID != "" {
		if !validStoreID(options.AllowVerifyingTargetID) {
			return nil, errors.New("验证目标存储身份无效")
		}
		j, jErr := ReadUpgradeJournal(root)
		if jErr != nil || j.Phase != UpgradePhaseVerifying || j.TargetID != options.AllowVerifyingTargetID {
			return nil, errors.New("升级验证目标与持久日志不一致")
		}
		var marker storagePointer
		if mErr := readSmallJSON(filepath.Join(assets, "manifest.json"), &marker); mErr != nil || marker.Format != UpgradingMarkerFormat || marker.ID != options.AllowVerifyingTargetID {
			return nil, errors.New("升级隔离标记与验证目标不一致")
		}
		path := filepath.Join(root, "stores", options.AllowVerifyingTargetID, "ownward.sqlite")
		if _, statErr := os.Stat(path); statErr != nil {
			return nil, fmt.Errorf("待验证存储缺失: %w", statErr)
		}
		opts := options.Options
		opts.lease, opts.paused = borrowedLock{}, true
		s, err := Open(ctx, path, opts)
		if err != nil {
			return nil, err
		}
		if err = s.checkActivated(ctx, options.AllowVerifyingTargetID); err != nil {
			s.Close()
			return nil, err
		}
		s.root = root
		s.storeID = options.AllowVerifyingTargetID
		s.lock = lock
		owned = true
		return s, nil
	}

	// Check upgrade.json before mutating or opening SQLite RW.
	var upgradeJournal UpgradeJournal
	hasUpgrade := false
	if j, jErr := ReadUpgradeJournal(root); jErr == nil {
		upgradeJournal = j
		hasUpgrade = true
	} else if !errors.Is(jErr, os.ErrNotExist) {
		return nil, fmt.Errorf("读取升级日志失败: %w", jErr)
	}

	initPath := filepath.Join(root, ".init.json")
	var initState deploymentInitState
	initErr := readSmallJSON(initPath, &initState)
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
			_ = os.Remove(initPath)
			hasInit = false
		} else {
			// Interrupted before storage.json was published: verify target was never externally published and clean it up.
			staleStore := filepath.Join(root, "stores", initState.ID)
			if err := rejectSymlinkTree(staleStore); err != nil {
				return nil, err
			}
			if err := os.RemoveAll(staleStore); err != nil {
				return nil, err
			}
			_ = os.Remove(filepath.Join(root, "stores"))
			_ = os.Remove(filepath.Join(assets, "manifest.json"))
			if err := os.Remove(initPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			hasInit = false
		}
	}

	if hasUpgrade {
		switch upgradeJournal.Phase {
		case UpgradePhaseIsolating, UpgradePhaseCatchingUp, UpgradePhaseVerifying, UpgradePhasePublishing, UpgradePhaseRollingBack:
			return nil, ErrUpgradeIncomplete
		case UpgradePhaseCopying, UpgradePhaseUpgrading, UpgradePhasePrepared:
			// Regime A isolates via upgrading-v1; Regime B keeps source active until catching_up.
			if upgradeJournal.Mode != UpgradeModeCollaborativeOnline || pointerErr != nil || pointer.ID != upgradeJournal.SourceID {
				return nil, ErrUpgradeIncomplete
			}
		case UpgradePhaseActivating, UpgradePhaseAdmitting, UpgradePhaseActivated, UpgradePhaseCommitting:
			// Target is already published as active pointer; allow service startup / recovery.
		case UpgradePhaseRestoringService:
			expectedActive := upgradeJournal.RollbackTargetID
			if expectedActive == "" {
				expectedActive = upgradeJournal.SourceID
			}
			if pointerErr != nil || pointer.ID != expectedActive || !upgradeJournal.AllNonActiveCopiesDeleted(expectedActive) {
				return nil, ErrUpgradeIncomplete
			}
		default:
			return nil, ErrUpgradeIncomplete
		}
	}

	// Lock-held secondary read-only admission BEFORE opening SQLite RW (zero TOCTOU, zero premature mutation).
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
			return nil, errors.New("资料目录非空但缺少首版活动存储指针，拒绝作为新库打开或隐式迁移")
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
	s.root = root
	s.storeID = id
	s.lock = lock
	// If a previous post-admit commit crashed while removing old copies, finish cleanup cleanly under L3
	// ONLY when opening as an ordinary admitted writer (never during read-only control reads or probing),
	// and skip auto-probing when every remaining retained copy is an unchanged refused wrong-identity source.
	if !options.DeferForgetCompletion && !options.DeferProbingMutations &&
		hasUpgrade && upgradeJournal.Phase == UpgradePhaseCommitting && upgradeJournal.TargetID == id && upgradeJournal.Activation.Admitted &&
		!upgradeJournal.AllPendingCopiesBlockedUnchanged(root, id) {
		_, _ = s.ResumeAutoCommitUpgradeJournal(ctx)
	}
	s.allowMaintenanceStart = !options.paused && !options.PauseMaintenance
	if s.allowMaintenanceStart && !options.DeferForgetCompletion && !options.DeferProbingMutations {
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
		return errors.New("目标含有其他迁移身份")
	}
	return nil
}
func (s *Store) checkActivated(ctx context.Context, id string) error {
	var active bool
	if err := s.writer.QueryRowContext(ctx, "SELECT activated FROM storage_migration WHERE id=?", id).Scan(&active); err != nil {
		return err
	}
	if !active {
		return errors.New("迁移目标尚未激活")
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
			return errors.New("迁移身份不存在")
		}
		return nil
	})
}
