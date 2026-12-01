package boundedstore

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

const MigrationJournalSchema = "ownward.migration/v2"
const DraftExportManifestSchema = "ownward.draft-export/v1"
const sourceReclaimTicketFile = ".ownward-reclaim-ticket"
const migrationScratchLedgerFile = "migrate-scratch.json"
const migrationScratchLedgerSchema = "ownward.migration-scratch/v1"

type MigrationJournal struct {
	Schema              string `json:"schema"`
	SourceID            string `json:"source_id"`
	TargetID            string `json:"target_id"`
	SystemID            string `json:"system_id,omitempty"`
	ExpectedAssets      int    `json:"expected_assets,omitempty"`
	AuthoritativeSHA256 string `json:"authoritative_sha256,omitempty"`
	SourceReclaimTicket string `json:"source_reclaim_ticket,omitempty"`
	Phase               string `json:"phase"` // "preparing" | "switching"
	Verified            bool   `json:"verified,omitempty"`
	StartedAt           string `json:"started_at"`
}

type sourceReclaimTicket struct {
	SourceID         string   `json:"source_id"`
	TargetID         string   `json:"target_id"`
	Ticket           string   `json:"ticket"`
	ControlledCopies []string `json:"controlled_copies,omitempty"`
}

type migrationScratchLedger struct {
	Schema string   `json:"schema"`
	Copies []string `json:"copies"`
}

type DraftExportItem struct {
	ID             string                    `json:"id"`
	Revision       uint64                    `json:"revision"`
	TargetID       string                    `json:"target_id,omitempty"`
	TargetRevision uint64                    `json:"target_revision,omitempty"`
	Kind           domain.InformationKind    `json:"kind"`
	CreatedAt      string                    `json:"created_at"`
	UpdatedAt      string                    `json:"updated_at"`
	ContentSHA256  string                    `json:"content_sha256"`
	ContentBytes   int64                     `json:"content_bytes"`
	ContentFile    string                    `json:"content_file"`
	Contexts       []domain.Context          `json:"contexts,omitempty"`
	Relations      []domain.ExplicitRelation `json:"explicit_relations,omitempty"`
	Source         domain.Source             `json:"source,omitempty"`
}

type DraftExportManifest struct {
	Schema         string            `json:"schema"`
	SystemID       string            `json:"system_id"`
	OwnerWorkEpoch uint64            `json:"owner_work_epoch"`
	DraftCount     int               `json:"draft_count"`
	DraftsDigest   string            `json:"drafts_digest"`
	ExportedAt     string            `json:"exported_at"`
	Items          []DraftExportItem `json:"items"`
}

type MigrateOptions struct {
	Budget                *resourcebudget.Budget
	DataContract          DataContract
	InitialControl        contract.ControlState
	DropDrafts            bool
	DraftExportManifest   string
	CompatibleVectorSpace func(sourceSpace, targetSpace string) bool
	AfterStep             func(step string) error
}

type MigrateResult struct {
	SourceID         string `json:"source_id"`
	TargetID         string `json:"target_id"`
	AlreadyV2        bool   `json:"already_v2,omitempty"`
	LiveAssets       int    `json:"live_assets"`
	PreservedOrgs    int    `json:"preserved_organizations"`
	RetiredOrgs      int    `json:"retired_organizations"`
	DroppedDrafts    int    `json:"dropped_drafts,omitempty"`
	ContinuedForgets int    `json:"continued_forgets,omitempty"`
}

func ReadMigrationJournal(root string) (MigrationJournal, error) {
	var j MigrationJournal
	err := readSmallJSON(filepath.Join(filepath.Clean(root), "migrate.json"), &j)
	if err != nil {
		return MigrationJournal{}, err
	}
	if j.Schema != MigrationJournalSchema || !validStoreID(j.SourceID) || !validStoreID(j.TargetID) || j.SourceID == j.TargetID ||
		(j.Phase != "preparing" && j.Phase != "switching") {
		return MigrationJournal{}, errors.New("迁移日志格式或身份无效")
	}
	return j, nil
}

func syncDirBestEffort(dir string) {
	if f, err := os.Open(dir); err == nil {
		_ = f.Sync()
		_ = f.Close()
	}
}

// ValidateMigrationStateCombination enforces the exact single-source-of-truth
// state table across storage.json, assets/manifest.json, and migrate.json.
// Any unknown, legacy upgrading-v1, or contradictory state combination fails closed.
func ValidateMigrationStateCombination(pointer storagePointer, marker storagePointer, hasMarker bool, hasJournal bool, j MigrationJournal) (string, error) {
	if pointer.Format != storageFormat || !validStoreID(pointer.ID) {
		return "", errors.New("活动存储指针身份无效")
	}
	if !hasMarker {
		return "", errors.New("存储隔离标记 assets/manifest.json 缺失")
	}
	if marker.Format == legacyUpgradingMarkerFmt {
		return "", errors.New("检测到未完结的旧版升级隔离标记 upgrading-v1，拒绝打开或迁移")
	}
	if !hasJournal {
		if marker.Format == MigratingMarkerFormat {
			return "", errors.New("处于 migrating-v2 隔离态但缺少 migrate.json，请检查或恢复")
		}
		if marker.Format != ActiveMarkerFormat || marker.ID != pointer.ID {
			return "", errors.New("存储隔离标记与活动存储身份不一致")
		}
		return "none", nil
	}
	if j.Schema != MigrationJournalSchema || !validStoreID(j.SourceID) || !validStoreID(j.TargetID) || j.SourceID == j.TargetID {
		return "", errors.New("迁移日志格式或身份无效")
	}
	switch {
	case j.Phase == "preparing" && !j.Verified && pointer.ID == j.SourceID && marker.Format == ActiveMarkerFormat && marker.ID == j.SourceID:
		return "M0-a", nil
	case j.Phase == "preparing" && !j.Verified && pointer.ID == j.SourceID && marker.Format == MigratingMarkerFormat && marker.ID == j.SourceID:
		return "M0-b_to_M2", nil
	case j.Phase == "switching" && j.Verified && pointer.ID == j.SourceID && marker.Format == MigratingMarkerFormat && marker.ID == j.SourceID:
		return "M3-a", nil
	case j.Phase == "switching" && j.Verified && pointer.ID == j.TargetID && marker.Format == MigratingMarkerFormat && marker.ID == j.SourceID:
		return "M3-b", nil
	case j.Phase == "switching" && j.Verified && pointer.ID == j.TargetID && marker.Format == ActiveMarkerFormat && marker.ID == j.TargetID:
		return "M3-c", nil
	default:
		return "", fmt.Errorf("存储指针（%s）、隔离标记（%s:%s）与迁移日志（phase=%s,verified=%t）状态矛盾，拒绝修改或删除原库",
			pointer.ID, marker.Format, marker.ID, j.Phase, j.Verified)
	}
}

func validateMigrationScratchLedger(ledger migrationScratchLedger) error {
	if ledger.Schema != migrationScratchLedgerSchema {
		return errors.New("迁移核验副本台账 schema 无效")
	}
	for _, id := range ledger.Copies {
		if !validStoreID(id) {
			return fmt.Errorf("迁移核验副本台账包含无效副本标识 %q", id)
		}
	}
	return nil
}

func isAllowedScratchCopyEntry(name string) bool {
	switch name {
	case "ownward.sqlite", "ownward.sqlite-wal", "ownward.sqlite-shm", "ownward.sqlite-journal",
		"excl.sqlite", "excl.sqlite-wal", "excl.sqlite-shm", "excl.sqlite-journal":
		return true
	default:
		return isKnownStoreTransientFile(name)
	}
}

func removeRegisteredScratchCopyDir(target string) error {
	info, err := os.Lstat(target)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("迁移核验副本路径 %q 不是普通目录，拒绝清理", filepath.Base(target))
	}
	if err := rejectSymlinkTree(target); err != nil {
		return err
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return err
	}
	for _, ent := range entries {
		if ent.IsDir() || ent.Type()&os.ModeSymlink != 0 || !isAllowedScratchCopyEntry(ent.Name()) {
			return fmt.Errorf("迁移核验副本目录 %q 含未知条目 %q，保留现场与副本台账", filepath.Base(target), ent.Name())
		}
	}
	for _, ent := range entries {
		if rmErr := os.Remove(filepath.Join(target, ent.Name())); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return rmErr
		}
	}
	if rmErr := os.Remove(target); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return rmErr
	}
	return nil
}

func isValidActivePointer(p storagePointer) bool {
	return p.Format == storageFormat && validStoreID(p.ID)
}

func removeEmptyDirOnly(path string) {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return
	}
	entries, err := os.ReadDir(path)
	if err != nil || len(entries) != 0 {
		return
	}
	_ = os.Remove(path)
}

func acquireRegisteredMigrationScratchLocked(root string) (string, error) {
	scratchDir := filepath.Join(root, "scratch")
	if sInfo, sErr := os.Lstat(scratchDir); sErr == nil {
		if sInfo.Mode()&os.ModeSymlink != 0 || !sInfo.IsDir() {
			return "", errors.New("迁移核验父路径 scratch 不是普通目录，拒绝创建核验副本")
		}
	} else if !errors.Is(sErr, os.ErrNotExist) {
		return "", sErr
	}
	migVerifyRoot := filepath.Join(scratchDir, "mig-verify")
	if mvInfo, mvErr := os.Lstat(migVerifyRoot); mvErr == nil {
		if mvInfo.Mode()&os.ModeSymlink != 0 || !mvInfo.IsDir() {
			return "", errors.New("迁移核验父路径 scratch/mig-verify 不是普通目录，拒绝创建核验副本")
		}
	} else if !errors.Is(mvErr, os.ErrNotExist) {
		return "", mvErr
	}
	if err := rejectSymlinkTree(migVerifyRoot); err != nil {
		return "", err
	}
	if err := os.MkdirAll(migVerifyRoot, 0700); err != nil {
		return "", err
	}

	ledgerPath := filepath.Join(root, migrationScratchLedgerFile)
	var ledger migrationScratchLedger
	if err := readSmallJSON(ledgerPath, &ledger); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("迁移核验副本台账无效或已损坏，拒绝覆盖或清理目录: %w", err)
		}
		ledger = migrationScratchLedger{Schema: migrationScratchLedgerSchema}
	} else if err := validateMigrationScratchLedger(ledger); err != nil {
		return "", fmt.Errorf("迁移核验副本台账无效或已损坏，拒绝覆盖或清理目录: %w", err)
	}
	copyID, err := newID()
	if err != nil {
		return "", err
	}
	ledger.Copies = append(ledger.Copies, copyID)
	// Persist registration BEFORE creating copy subdirectory or copying any user bytes.
	if err := writeDurableJSON(ledgerPath, ledger); err != nil {
		return "", err
	}
	syncDirBestEffort(root)
	dir := filepath.Join(migVerifyRoot, copyID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	return dir, nil
}

func sweepRegisteredMigrationScratchLocked(root string) error {
	ledgerPath := filepath.Join(root, migrationScratchLedgerFile)
	_, ledgerStatErr := os.Lstat(ledgerPath)
	if errors.Is(ledgerStatErr, os.ErrNotExist) {
		return nil
	}
	if ledgerStatErr != nil {
		return ledgerStatErr
	}
	var ledger migrationScratchLedger
	if err := readSmallJSON(ledgerPath, &ledger); err != nil {
		return fmt.Errorf("迁移核验副本台账无效或已损坏，保留现场目录与台账: %w", err)
	}
	if err := validateMigrationScratchLedger(ledger); err != nil {
		return fmt.Errorf("迁移核验副本台账无效或已损坏，保留现场目录与台账: %w", err)
	}

	scratchDir := filepath.Join(root, "scratch")
	sInfo, sErr := os.Lstat(scratchDir)
	if sErr != nil && !errors.Is(sErr, os.ErrNotExist) {
		return sErr
	}
	if sErr == nil {
		if sInfo.Mode()&os.ModeSymlink != 0 {
			return errors.New("迁移核验父路径 scratch 为符号链接，保留现场与副本台账")
		}
		if sInfo.IsDir() {
			migVerifyRoot := filepath.Join(scratchDir, "mig-verify")
			mvInfo, mvErr := os.Lstat(migVerifyRoot)
			if mvErr != nil && !errors.Is(mvErr, os.ErrNotExist) {
				return mvErr
			}
			if mvErr == nil {
				if mvInfo.Mode()&os.ModeSymlink != 0 {
					return errors.New("迁移核验父路径 scratch/mig-verify 为符号链接，保留现场与副本台账")
				}
				if mvInfo.IsDir() {
					if err := rejectSymlinkTree(migVerifyRoot); err != nil {
						return err
					}
					for _, id := range ledger.Copies {
						target := filepath.Join(migVerifyRoot, id)
						if err := removeRegisteredScratchCopyDir(target); err != nil {
							return fmt.Errorf("清理已登记迁移核验副本 %s 失败: %w", id, err)
						}
						if _, statErr := os.Lstat(target); !errors.Is(statErr, os.ErrNotExist) {
							return fmt.Errorf("已登记迁移核验副本 %s 尚未彻底删除，保留副本台账", id)
						}
					}
					removeEmptyDirOnly(migVerifyRoot)
				}
			}
			removeEmptyDirOnly(scratchDir)
		}
	}

	if err := os.Remove(ledgerPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	syncDirBestEffort(root)
	return nil
}

func openReadOnlySQLiteNoMutate(ctx context.Context, dbPath string) (*sql.DB, *sql.Conn, func(), error) {
	_, shmErr := os.Lstat(dbPath + "-shm")
	hadSHM := shmErr == nil
	_, walErr := os.Lstat(dbPath + "-wal")
	hasWAL := walErr == nil
	_, jrnlErr := os.Lstat(dbPath + "-journal")
	hasJrnl := jrnlErr == nil

	slash := filepath.ToSlash(dbPath)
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
		return nil, nil, nil, err
	}
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		if !hadSHM {
			_ = os.Remove(dbPath + "-shm")
		}
		if isSQLiteReadonlyRecovery(err) {
			return nil, nil, nil, ErrNeedsExclusiveRecovery
		}
		return nil, nil, nil, err
	}
	if _, pErr := conn.ExecContext(ctx, "PRAGMA query_only=ON; PRAGMA mmap_size=0; PRAGMA cache_size=-2048; PRAGMA busy_timeout=1000;"); pErr != nil {
		_ = conn.Close()
		_ = db.Close()
		if !hadSHM {
			_ = os.Remove(dbPath + "-shm")
		}
		if isSQLiteReadonlyRecovery(pErr) {
			return nil, nil, nil, ErrNeedsExclusiveRecovery
		}
		return nil, nil, nil, pErr
	}
	cleanup := func() {
		_ = conn.Close()
		_ = db.Close()
		if !hadSHM {
			_ = os.Remove(dbPath + "-shm")
		}
	}
	return db, conn, cleanup, nil
}

func reconcileMigrationOnOpenLocked(ctx context.Context, root string, hasPointer bool, pointer storagePointer, opts DeploymentOptions) error {
	if hasPointer && isValidActivePointer(pointer) {
		if err := sweepRegisteredMigrationScratchLocked(root); err != nil {
			return err
		}
	}
	migPath := filepath.Join(root, "migrate.json")
	j, err := ReadMigrationJournal(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("迁移日志无效: %w", err)
	}
	if !hasPointer {
		return ErrMigrationIncomplete
	}

	var marker storagePointer
	mErr := readSmallJSON(filepath.Join(root, "assets", "manifest.json"), &marker)
	if mErr != nil {
		return fmt.Errorf("读取隔离标记失败: %w", mErr)
	}
	stage, stErr := ValidateMigrationStateCombination(pointer, marker, true, true, j)
	if stErr != nil {
		return stErr
	}

	targetDir := filepath.Join(root, "stores", j.TargetID)
	_, targetStatErr := os.Lstat(targetDir)
	hasTargetDir := targetStatErr == nil

	if stage == "M0-a" {
		if !hasTargetDir {
			if rmErr := os.Remove(migPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return rmErr
			}
			syncDirBestEffort(root)
			return nil
		}
		return ErrMigrationIncomplete
	}

	if stage == "M0-b_to_M2" || stage == "M3-a" {
		return ErrMigrationIncomplete
	}

	// Only M3-b and M3-c reach here (storage.json == TargetID, Phase == "switching", Verified == true).
	ins, iErr := InspectStoreCopy(ctx, root, j.TargetID)
	if iErr != nil {
		return fmt.Errorf("校验已切换 v2 目标库失败: %w", iErr)
	}
	dc := CurrentDataContract("", "", 0)
	if opts.DataContract != nil {
		dc = *opts.DataContract
	} else if ins.ActiveVectorSpace != "" {
		dc = CurrentDataContract("local-embedding", ins.ActiveVectorSpace, SupportedVectorDimensions)
	}
	_, err = verifyAndFinalizeSwitchedMigrationLocked(ctx, root, filepath.Join(root, "assets"), migPath, stage, j, dc, nil)
	return err
}

// AbortMigration safely aborts an uncommitted v1 -> v2 migration (M0-a through M3-a),
// physically deleting stores/<target_id> BEFORE restoring active-v1(source_id).
func AbortMigration(ctx context.Context, root string) error {
	if !filepath.IsAbs(root) {
		return errors.New("资料路径必须为绝对路径")
	}
	root = filepath.Clean(root)
	if blocked, reason, bErr := checkLegacyBlockingArtifacts(root); bErr != nil {
		return bErr
	} else if blocked {
		return errors.New(reason)
	}
	assets := filepath.Join(root, "assets")
	if err := os.MkdirAll(assets, 0700); err != nil {
		return err
	}
	lock, err := LockDirectory(filepath.Join(assets, ".ownward.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()

	var pointer storagePointer
	pErr := readSmallJSON(filepath.Join(root, "storage.json"), &pointer)
	if errors.Is(pErr, os.ErrNotExist) {
		var marker storagePointer
		if mErr := readSmallJSON(filepath.Join(assets, "manifest.json"), &marker); mErr == nil && marker.Format == MigratingMarkerFormat {
			return errors.New("检测到 migrating-v2 隔离标记但缺少活动存储指针，拒绝盲目回退")
		}
		return errors.New("当前不存在进行中的 v2 迁移")
	}
	if pErr != nil {
		return fmt.Errorf("读取 storage.json 失败: %w", pErr)
	}
	if !isValidActivePointer(pointer) {
		return errors.New("活动存储指针身份无效")
	}

	if err := sweepRegisteredMigrationScratchLocked(root); err != nil {
		return err
	}

	j, err := ReadMigrationJournal(root)
	if errors.Is(err, os.ErrNotExist) {
		var marker storagePointer
		if mErr := readSmallJSON(filepath.Join(assets, "manifest.json"), &marker); mErr == nil && marker.Format == MigratingMarkerFormat {
			return errors.New("检测到 migrating-v2 隔离标记但缺少 migrate.json，拒绝盲目回退")
		}
		return errors.New("当前不存在进行中的 v2 迁移")
	}
	if err != nil {
		return err
	}
	var marker storagePointer
	hasMarker := readSmallJSON(filepath.Join(assets, "manifest.json"), &marker) == nil
	stage, stErr := ValidateMigrationStateCombination(pointer, marker, hasMarker, true, j)
	if stErr != nil {
		if pointer.ID == j.TargetID {
			return errors.New("迁移已到达唯一提交点（storage.json 已切换至 v2 目标库），禁止回退；请运行 ownward migrate 完成收尾清理")
		}
		return stErr
	}
	if stage == "M3-b" || stage == "M3-c" {
		return errors.New("迁移已到达唯一提交点（storage.json 已切换至 v2 目标库），禁止回退；请运行 ownward migrate 完成收尾清理")
	}
	sourceDB := filepath.Join(root, "stores", j.SourceID, "ownward.sqlite")
	if _, err := os.Stat(sourceDB); err != nil {
		return fmt.Errorf("源存储缺失，拒绝回退: %w", err)
	}

	return rollbackPrecommitMigrationLocked(root, assets, filepath.Join(root, "migrate.json"), j.SourceID, j.TargetID)
}

func rollbackPrecommitMigrationLocked(root, assets, migPath, sourceID, targetID string) error {
	if err := sweepRegisteredMigrationScratchLocked(root); err != nil {
		return err
	}
	targetDir := filepath.Join(root, "stores", targetID)
	if err := rejectSymlinkTree(targetDir); err != nil {
		return err
	}
	if err := os.RemoveAll(targetDir); err != nil {
		return fmt.Errorf("清理候选目录失败: %w", err)
	}
	syncDirBestEffort(filepath.Join(root, "stores"))
	if _, statErr := os.Lstat(targetDir); !errors.Is(statErr, os.ErrNotExist) {
		return errors.New("候选目录尚未彻底删除，未恢复旧版访问标记")
	}
	if err := writeDurableJSON(filepath.Join(assets, "manifest.json"), storagePointer{Format: ActiveMarkerFormat, ID: sourceID}); err != nil {
		return err
	}
	syncDirBestEffort(assets)
	if err := os.Remove(migPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	syncDirBestEffort(root)
	return nil
}

// MigrateDeployment upgrades a v1 deployment in-place via isolated copy-on-write
// across cutpoints M0-a -> M0-b -> M1/M2 -> M3-a -> M3-b -> M3-c -> M4.
func MigrateDeployment(ctx context.Context, root string, opts MigrateOptions) (MigrateResult, error) {
	var res MigrateResult
	if !filepath.IsAbs(root) {
		return res, errors.New("资料路径必须为绝对路径")
	}
	root = filepath.Clean(root)
	if opts.Budget == nil {
		var err error
		opts.Budget, err = resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
		if err != nil {
			return res, err
		}
	}
	if blocked, reason, bErr := checkLegacyBlockingArtifacts(root); bErr != nil {
		return res, bErr
	} else if blocked {
		return res, errors.New(reason)
	}

	assets := filepath.Join(root, "assets")
	if err := os.MkdirAll(assets, 0700); err != nil {
		return res, err
	}
	lock, err := LockDirectory(filepath.Join(assets, ".ownward.lock"))
	if err != nil {
		return res, err
	}
	defer lock.Close()

	if _, rErr := os.Lstat(filepath.Join(root, "restore.json")); rErr == nil {
		return res, errors.New("备份恢复尚未完成，不能执行迁移")
	}
	if blocked, reason, bErr := checkLegacyBlockingArtifacts(root); bErr != nil {
		return res, bErr
	} else if blocked {
		return res, errors.New(reason)
	}

	step := func(name string) error {
		if opts.AfterStep != nil {
			return opts.AfterStep(name)
		}
		return nil
	}

	// Clean unreferenced .init.json under lock if storage.json is absent.
	var pointer storagePointer
	pErr := readSmallJSON(filepath.Join(root, "storage.json"), &pointer)
	if errors.Is(pErr, os.ErrNotExist) {
		initPath := filepath.Join(root, ".init.json")
		var initState deploymentInitState
		if readSmallJSON(initPath, &initState) == nil && validStoreID(initState.ID) {
			stale := filepath.Join(root, "stores", initState.ID)
			if err := rejectSymlinkTree(stale); err == nil {
				_ = os.RemoveAll(stale)
				removeEmptyDirOnly(filepath.Join(root, "stores"))
				_ = os.Remove(filepath.Join(assets, "manifest.json"))
				_ = os.Remove(initPath)
			}
		}
		return res, errors.New("目标目录尚无已初始化存储，无需执行 migrate")
	}
	if pErr != nil {
		return res, pErr
	}
	if !isValidActivePointer(pointer) {
		return res, errors.New("活动存储指针身份无效")
	}

	if err := sweepRegisteredMigrationScratchLocked(root); err != nil {
		return res, err
	}

	var marker storagePointer
	hasMarker := false
	if mErr := readSmallJSON(filepath.Join(assets, "manifest.json"), &marker); mErr == nil {
		hasMarker = true
	} else if !errors.Is(mErr, os.ErrNotExist) {
		return res, fmt.Errorf("隔离标记无效: %w", mErr)
	}

	migPath := filepath.Join(root, "migrate.json")
	existingJournal, jErr := ReadMigrationJournal(root)
	hasJournal := jErr == nil
	if jErr != nil && !errors.Is(jErr, os.ErrNotExist) {
		return res, jErr
	}

	stage, stErr := ValidateMigrationStateCombination(pointer, marker, hasMarker, hasJournal, existingJournal)
	if stErr != nil {
		return res, stErr
	}

	resolveContract := func(ins DeploymentInspection) DataContract {
		if opts.DataContract.StorageFormat != "" {
			return opts.DataContract
		}
		if ins.ActiveVectorSpace != "" {
			return CurrentDataContract("local-embedding", ins.ActiveVectorSpace, SupportedVectorDimensions)
		}
		return CurrentDataContract("", "", 0)
	}

	if hasJournal {
		res.SourceID = existingJournal.SourceID
		res.TargetID = existingJournal.TargetID
		if stage == "M3-b" || stage == "M3-c" {
			ins, iErr := InspectStoreCopy(ctx, root, existingJournal.TargetID)
			if iErr != nil {
				return res, fmt.Errorf("校验已切换目标库失败: %w", iErr)
			}
			liveCount, fErr := verifyAndFinalizeSwitchedMigrationLocked(ctx, root, assets, migPath, stage, existingJournal, resolveContract(ins), step)
			if fErr != nil {
				return res, fErr
			}
			res.LiveAssets = liveCount
			return res, nil
		}

		// Resume M3-a directly to M3-b if target was already verified and passes full V2 contract, chunk parity, and source ownership checks!
		if stage == "M3-a" {
			targetIns, tErr := InspectStoreCopy(ctx, root, existingJournal.TargetID)
			if tErr != nil {
				return res, fmt.Errorf("M3-a 目标候选库读取失败，保留源副本: %w", tErr)
			}
			effDC := resolveContract(targetIns)
			if vErr := ValidateV2StoreContract(targetIns, effDC); vErr != nil {
				return res, fmt.Errorf("M3-a 目标候选库契约校验未通过，保留源副本: %w", vErr)
			}
			targetDB := filepath.Join(root, "stores", existingJournal.TargetID, "ownward.sqlite")
			tCount, tDigest, bErr := computeStreamingNonForgottenAssetsDigestLocked(ctx, root, targetDB)
			if bErr != nil {
				return res, fmt.Errorf("M3-a 目标候选库权威数据分块校验失败，保留源副本: %w", bErr)
			}
			if existingJournal.AuthoritativeSHA256 != "" && (tCount != existingJournal.ExpectedAssets || tDigest != existingJournal.AuthoritativeSHA256) {
				return res, errors.New("M3-a 目标候选库权威资产集合或分块摘要与原源基准不一致，保留源副本")
			}
			if _, cErr := verifyUnstartedSourceParityAndOwnershipLocked(ctx, root, existingJournal, targetIns, tCount, tDigest, false); cErr != nil {
				return res, cErr
			}
			existingJournal.ExpectedAssets = tCount
			existingJournal.AuthoritativeSHA256 = tDigest
			res.LiveAssets = tCount
			return finishMigrationSwitchLocked(ctx, root, assets, migPath, existingJournal, effDC, res, step)
		}

		// Otherwise (M0-a or M0-b_to_M2 incomplete candidate): clean any partial target directory before rebuilding from untouched source!
		partialTarget := filepath.Join(root, "stores", existingJournal.TargetID)
		if err := rejectSymlinkTree(partialTarget); err != nil {
			return res, err
		}
		if err := os.RemoveAll(partialTarget); err != nil {
			return res, err
		}
		syncDirBestEffort(filepath.Join(root, "stores"))
	} else {
		ins, iErr := InspectStoreCopy(ctx, root, pointer.ID)
		if iErr != nil && !errors.Is(iErr, ErrNeedsExclusiveRecovery) {
			return res, iErr
		}
		if iErr == nil && ins.SQLiteFormat == CurrentSQLiteFormat {
			if vErr := ValidateV2StoreContract(ins, resolveContract(ins)); vErr != nil {
				return res, vErr
			}
			res.SourceID = pointer.ID
			res.TargetID = pointer.ID
			res.AlreadyV2 = true
			res.LiveAssets = ins.LiveAssetCount
			return res, nil
		}
	}

	sourceID := pointer.ID
	sourceDir := filepath.Join(root, "stores", sourceID)
	sourceDB := filepath.Join(sourceDir, "ownward.sqlite")
	if _, err := os.Stat(sourceDB); err != nil {
		return res, fmt.Errorf("源存储缺失: %w", err)
	}
	diskSnapIDs, _, err := scanSourceDirLayout(sourceDir, sourceID, "", "", false, nil)
	if err != nil {
		return res, err
	}

	// Pre-inspect source if clean (or inspect on isolated baseline scratch if WAL needs recovery).
	srcIns, srcInspErr := InspectStoreCopy(ctx, root, sourceID)
	if srcInspErr != nil && !errors.Is(srcInspErr, ErrNeedsExclusiveRecovery) {
		return res, srcInspErr
	}
	if srcInspErr == nil {
		if len(diskSnapIDs) > 0 {
			if err := verifySnapshotIDsAgainstSQLiteReadOnly(ctx, sourceDB, diskSnapIDs); err != nil {
				return res, err
			}
		}
		if vErr := ValidateSourceForV2Migration(srcIns, resolveContract(srcIns)); vErr != nil {
			return res, vErr
		}
		if srcIns.OwnerDraftCount > 0 {
			if !opts.DropDrafts || opts.DraftExportManifest == "" {
				return res, fmt.Errorf("旧库包含 %d 份未发布草稿；请先运行 `ownward export-drafts --data-dir %s --output <dir>` 导出草稿，再携带 `--drop-drafts --draft-export <manifest>` 执行迁移", srcIns.OwnerDraftCount, root)
			}
			if err := verifySQLiteDraftExportManifestWithRoot(ctx, root, sourceDB, opts.DraftExportManifest); err != nil {
				return res, err
			}
			res.DroppedDrafts = srcIns.OwnerDraftCount
		}
	}

	dbInfo, err := os.Stat(sourceDB)
	if err != nil {
		return res, err
	}
	if err := resourcebudget.CheckFree(filepath.Join(root, "storage.json"), uint64(dbInfo.Size())*2+64*uint64(resourcebudget.MiB)); err != nil {
		return res, err
	}

	targetID := existingJournal.TargetID
	if targetID == "" {
		targetID, err = newID()
		if err != nil {
			return res, err
		}
	}
	res.SourceID = sourceID
	res.TargetID = targetID

	journal := MigrationJournal{
		Schema:    MigrationJournalSchema,
		SourceID:  sourceID,
		TargetID:  targetID,
		SystemID:  inspectedSystemID(srcIns),
		Phase:     "preparing",
		StartedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}

	// M0-a: Write migrate.json BEFORE touching manifest.json and BEFORE creating stores/<target_id>.
	if err := writeDurableJSON(migPath, journal); err != nil {
		return res, err
	}
	syncDirBestEffort(root)
	if err := step("M0-a"); err != nil {
		return res, err
	}

	// M0-b: Atomically replace assets/manifest.json -> migrating-v2(source_id) BEFORE creating stores/<target_id>!
	if err := writeDurableJSON(filepath.Join(assets, "manifest.json"), storagePointer{Format: MigratingMarkerFormat, ID: sourceID}); err != nil {
		return res, err
	}
	syncDirBestEffort(assets)
	if err := step("M0-b-before-copy"); err != nil {
		return res, err
	}

	// Capture independent authoritative baseline from the isolated source BEFORE M1 copies into stores/<target_id>!
	var expectedCount int
	var expectedDigest string
	if errors.Is(srcInspErr, ErrNeedsExclusiveRecovery) {
		recoveredIns, cnt, dig, bErr := inspectAndBaselineDirtyWALSourceLocked(ctx, root, sourceID, sourceDB, diskSnapIDs, resolveContract, opts, &res)
		if bErr != nil {
			_ = rollbackPrecommitMigrationLocked(root, assets, migPath, sourceID, targetID)
			return res, bErr
		}
		srcIns = recoveredIns
		expectedCount = cnt
		expectedDigest = dig
		if journal.SystemID == "" {
			journal.SystemID = inspectedSystemID(srcIns)
		}
	} else {
		var bErr error
		expectedCount, expectedDigest, bErr = computeStreamingNonForgottenAssetsDigestLocked(ctx, root, sourceDB)
		if bErr != nil {
			_ = rollbackPrecommitMigrationLocked(root, assets, migPath, sourceID, targetID)
			return res, fmt.Errorf("读取源库权威资产与分块基准失败: %w", bErr)
		}
	}
	journal.ExpectedAssets = expectedCount
	journal.AuthoritativeSHA256 = expectedDigest

	// M1: Copy source SQLite files into stores/<target_id>/ without modifying stores/<source_id>/.
	targetDir := filepath.Join(root, "stores", targetID)
	targetDB := filepath.Join(targetDir, "ownward.sqlite")
	if err := os.MkdirAll(targetDir, 0700); err != nil {
		return res, err
	}
	for _, suffix := range []string{"", "-wal", "-journal"} {
		sPath := sourceDB + suffix
		if _, sErr := os.Stat(sPath); errors.Is(sErr, os.ErrNotExist) {
			continue
		} else if sErr != nil {
			return res, sErr
		}
		if err := copyRegularFile(ctx, sPath, targetDB+suffix); err != nil {
			return res, err
		}
	}
	syncDirBestEffort(targetDir)
	if err := step("M1-after-copy"); err != nil {
		return res, err
	}

	if errors.Is(srcInspErr, ErrNeedsExclusiveRecovery) {
		if err := recoverCopiedSQLiteWAL(ctx, targetDB); err != nil {
			_ = rollbackPrecommitMigrationLocked(root, assets, migPath, sourceID, targetID)
			return res, err
		}
	}

	effectiveContract := resolveContract(srcIns)
	stats, err := convertSQLiteV1ToV2WithStats(ctx, targetDB, targetID, opts.InitialControl, effectiveContract, opts.Budget, opts.CompatibleVectorSpace)
	if err != nil {
		return res, err
	}
	if journal.SystemID == "" {
		journal.SystemID = stats.systemID
	}
	res.PreservedOrgs = stats.preservedOrgs
	res.RetiredOrgs = stats.retiredOrgs
	res.ContinuedForgets = stats.continuedForgets
	if err := step("M2-after-convert"); err != nil {
		return res, err
	}

	// M2 verification: integrity_check, exact 46 permanent tables, full V2 contract & continuity check, and O(1) streaming asset + chunk + metadata digest parity against independent source baseline!
	if err := verifyConvertedV2StoreLocked(ctx, root, targetID, targetDB, journal, effectiveContract, expectedCount, expectedDigest); err != nil {
		return res, err
	}
	res.LiveAssets = expectedCount

	// M3-a: Persist switching + verified=true + authoritative baseline BEFORE changing storage.json!
	journal.Phase = "switching"
	journal.Verified = true
	if err := writeDurableJSON(migPath, journal); err != nil {
		return res, err
	}
	syncDirBestEffort(root)
	if err := step("M3-a"); err != nil {
		return res, err
	}

	return finishMigrationSwitchLocked(ctx, root, assets, migPath, journal, effectiveContract, res, step)
}

func inspectAndBaselineDirtyWALSourceLocked(
	ctx context.Context,
	root, sourceID, sourceDB string,
	diskSnapIDs []string,
	resolveContract func(DeploymentInspection) DataContract,
	opts MigrateOptions,
	res *MigrateResult,
) (DeploymentInspection, int, string, error) {
	var zero DeploymentInspection
	tmpDir, err := acquireRegisteredMigrationScratchLocked(root)
	if err != nil {
		return zero, 0, "", err
	}
	cleanupErr := func() error {
		return sweepRegisteredMigrationScratchLocked(root)
	}
	tmpDB := filepath.Join(tmpDir, "ownward.sqlite")
	for _, suffix := range []string{"", "-wal", "-journal"} {
		sPath := sourceDB + suffix
		if _, sErr := os.Stat(sPath); errors.Is(sErr, os.ErrNotExist) {
			continue
		} else if sErr != nil {
			_ = cleanupErr()
			return zero, 0, "", sErr
		}
		if err := copyRegularFile(ctx, sPath, tmpDB+suffix); err != nil {
			_ = cleanupErr()
			return zero, 0, "", err
		}
	}
	if err := recoverCopiedSQLiteWAL(ctx, tmpDB); err != nil {
		_ = cleanupErr()
		return zero, 0, "", err
	}
	if len(diskSnapIDs) > 0 {
		if err := verifySnapshotIDsAgainstSQLiteReadOnly(ctx, tmpDB, diskSnapIDs); err != nil {
			_ = cleanupErr()
			return zero, 0, "", err
		}
	}
	recoveredOut := DeploymentInspection{Root: root, Kind: DeploymentSQLite, StoreID: sourceID}
	u := url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(tmpDB), "/"), RawQuery: "mode=ro"}
	if err := inspectSQLiteOnce(ctx, u.String(), &recoveredOut); err != nil {
		_ = cleanupErr()
		return zero, 0, "", err
	}
	if !recoveredOut.StructureValid {
		_ = cleanupErr()
		if recoveredOut.StructureIssue != "" {
			return zero, 0, "", errors.New(recoveredOut.StructureIssue)
		}
		return zero, 0, "", errors.New("源存储结构校验未通过")
	}
	if vErr := ValidateSourceForV2Migration(recoveredOut, resolveContract(recoveredOut)); vErr != nil {
		_ = cleanupErr()
		return zero, 0, "", vErr
	}
	if recoveredOut.OwnerDraftCount > 0 {
		if !opts.DropDrafts || opts.DraftExportManifest == "" {
			_ = cleanupErr()
			return zero, 0, "", fmt.Errorf("旧库包含 %d 份未发布草稿；请先运行 `ownward export-drafts` 导出草稿后再迁移", recoveredOut.OwnerDraftCount)
		}
		if err := verifySQLiteDraftExportManifestWithRoot(ctx, root, tmpDB, opts.DraftExportManifest); err != nil {
			_ = cleanupErr()
			return zero, 0, "", err
		}
		if res != nil {
			res.DroppedDrafts = recoveredOut.OwnerDraftCount
		}
	}
	cnt, dig, err := computeStreamingNonForgottenAssetsDigestLocked(ctx, root, tmpDB)
	if err != nil {
		_ = cleanupErr()
		return zero, 0, "", err
	}
	if err := cleanupErr(); err != nil {
		return zero, 0, "", err
	}
	return recoveredOut, cnt, dig, nil
}

func inspectedSystemID(ins DeploymentInspection) string {
	if ins.HasControl && ins.ControlState.InformationControl != nil {
		if sys := strings.TrimSpace(ins.ControlState.InformationControl.SystemID); sys != "" {
			return sys
		}
	}
	return strings.TrimSpace(ins.AccessSystemID)
}

func isKnownStoreTransientFile(name string) bool {
	for _, prefix := range []string{"rpc-body-", "rpc-index-", "selector-", "basis-order-", "semantic-source-", "evidence-", "name-word-"} {
		if strings.HasPrefix(name, prefix) {
			suffix := strings.TrimPrefix(name, prefix)
			return suffix != "" && strings.Trim(suffix, "0123456789") == ""
		}
	}
	base := name
	for _, walSuf := range []string{"-wal", "-shm", "-journal"} {
		if strings.HasSuffix(name, walSuf) {
			base = strings.TrimSuffix(name, walSuf)
			break
		}
	}
	return isLexicalWorkspaceFilename(base)
}

func parseSnapshotFileCopyID(name string) (string, bool) {
	for _, suffix := range []string{".sqlite", ".sqlite-wal", ".sqlite-shm"} {
		if strings.HasSuffix(name, suffix) {
			id := strings.TrimSuffix(name, suffix)
			if validStoreID(id) {
				return id, true
			}
			return "", false
		}
	}
	return "", false
}

func isAllowedSourceRegularFile(name string, allowTicket bool) bool {
	switch name {
	case "ownward.sqlite", "ownward.sqlite-wal", "ownward.sqlite-shm", "ownward.sqlite-journal", ".ownward.lock":
		return true
	case sourceReclaimTicketFile:
		return allowTicket
	default:
		return isKnownStoreTransientFile(name)
	}
}

// scanSourceDirLayout validates that sourceDir contains ONLY Ownward store files,
// known boundedstore transient files, an optional reclaim ticket (either exact
// committed expectedTicket or a half-issued ticket matching sourceID+targetID when
// allowHalfTicket is true), and an optional snapshots/ directory whose entries
// syntactically match <48-hex-id>.sqlite[-wal|-shm] (and, if allowedSnapshots != nil,
// are strictly contained in allowedSnapshots).
func scanSourceDirLayout(
	sourceDir, sourceID, targetID, expectedTicket string,
	allowHalfTicket bool,
	allowedSnapshots map[string]bool,
) ([]string, string, error) {
	if err := rejectSymlinkTree(sourceDir); err != nil {
		return nil, "", err
	}
	info, err := os.Lstat(sourceDir)
	if err != nil {
		return nil, "", err
	}
	if !info.IsDir() {
		return nil, "", errors.New("源存储路径不是目录，拒绝删除")
	}
	entries, err := os.ReadDir(sourceDir)
	if err != nil {
		return nil, "", err
	}
	allowTicketFile := expectedTicket != "" || allowHalfTicket
	seenSnapIDs := make(map[string]bool)
	adoptedHalfTicket := ""
	hasTicketFile := false
	for _, ent := range entries {
		if ent.Type()&os.ModeSymlink != 0 {
			return nil, "", fmt.Errorf("源存储目录含符号链接 %q，保留现场与迁移日志", ent.Name())
		}
		if ent.IsDir() {
			if ent.Name() != "snapshots" {
				return nil, "", fmt.Errorf("源存储目录含无法确认归属的子目录 %q，保留现场与迁移日志", ent.Name())
			}
			snapDir := filepath.Join(sourceDir, "snapshots")
			snapEntries, sErr := os.ReadDir(snapDir)
			if sErr != nil {
				return nil, "", sErr
			}
			for _, se := range snapEntries {
				if se.IsDir() || se.Type()&os.ModeSymlink != 0 {
					return nil, "", fmt.Errorf("源快照目录含无法确认归属的条目 %q，保留现场与迁移日志", se.Name())
				}
				copyID, ok := parseSnapshotFileCopyID(se.Name())
				if !ok {
					return nil, "", fmt.Errorf("源快照目录含未知文件 %q，保留现场与迁移日志", se.Name())
				}
				if allowedSnapshots != nil && !allowedSnapshots[copyID] {
					return nil, "", fmt.Errorf("源快照目录文件 %q 未登记于受控副本台账，保留现场与迁移日志", se.Name())
				}
				seenSnapIDs[copyID] = true
			}
			continue
		}
		if !isAllowedSourceRegularFile(ent.Name(), allowTicketFile) {
			return nil, "", fmt.Errorf("源存储目录含无法确认归属的条目 %q，保留现场与迁移日志", ent.Name())
		}
		if ent.Name() == sourceReclaimTicketFile {
			hasTicketFile = true
			var tk sourceReclaimTicket
			if tErr := readSmallJSON(filepath.Join(sourceDir, sourceReclaimTicketFile), &tk); tErr != nil {
				return nil, "", fmt.Errorf("源目录回收凭据无效，保留现场与迁移日志: %w", tErr)
			}
			if expectedTicket != "" {
				if tk.SourceID != sourceID || tk.TargetID != targetID || tk.Ticket != expectedTicket {
					return nil, "", errors.New("源目录回收凭据与当前迁移日志不匹配，保留现场与迁移日志")
				}
			} else if allowHalfTicket {
				if tk.SourceID != sourceID || tk.TargetID != targetID || !validStoreID(tk.Ticket) {
					return nil, "", errors.New("源目录半签发回收凭据与当前迁移身份不匹配，保留现场与迁移日志")
				}
				adoptedHalfTicket = tk.Ticket
			}
		}
	}
	if expectedTicket != "" && len(entries) > 0 && !hasTicketFile {
		return nil, "", errors.New("源目录存在未完成清理文件但缺少有效回收凭据，保留现场与迁移日志")
	}
	var sortedIDs []string
	for id := range seenSnapIDs {
		sortedIDs = append(sortedIDs, id)
	}
	sort.Strings(sortedIDs)
	return sortedIDs, adoptedHalfTicket, nil
}

func verifySnapshotIDsAgainstSQLiteReadOnly(ctx context.Context, dbPath string, diskSnapIDs []string) error {
	if len(diskSnapIDs) == 0 {
		return nil
	}
	_, conn, cleanup, err := openReadOnlySQLiteNoMutate(ctx, dbPath)
	if err != nil {
		return err
	}
	defer cleanup()
	var hasTbl bool
	if err := conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='controlled_copies')").Scan(&hasTbl); err != nil {
		return err
	}
	if !hasTbl {
		return fmt.Errorf("源存储缺少受控副本台账，无法验证 snapshots/ 目录中的 %d 份快照文件", len(diskSnapIDs))
	}
	recorded := make(map[string]bool, len(diskSnapIDs))
	rows, err := conn.QueryContext(ctx, "SELECT id FROM controlled_copies")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if sErr := rows.Scan(&id); sErr != nil {
			return sErr
		}
		recorded[strings.TrimSpace(id)] = true
	}
	if rErr := rows.Err(); rErr != nil {
		return rErr
	}
	for _, id := range diskSnapIDs {
		if !recorded[id] {
			return fmt.Errorf("源快照目录中的文件 %s.sqlite 未登记于受控副本台账，保留现场与迁移日志", id)
		}
	}
	return nil
}

func inspectSourceForReclaimAuthorizationLocked(
	ctx context.Context,
	root, sourceID, targetID string,
	allowHalfTicket bool,
) (string, int, string, []string, string, error) {
	sourceDir := filepath.Join(root, "stores", sourceID)
	diskSnapIDs, halfTicket, err := scanSourceDirLayout(sourceDir, sourceID, targetID, "", allowHalfTicket, nil)
	if err != nil {
		return "", 0, "", nil, "", err
	}
	sourceDB := filepath.Join(sourceDir, "ownward.sqlite")
	dbInfo, sErr := os.Lstat(sourceDB)
	if errors.Is(sErr, os.ErrNotExist) {
		return "", 0, "", nil, "", errors.New("源存储目录非空但主数据库 ownward.sqlite 缺失，无法证明归属，保留现场与迁移日志")
	}
	if sErr != nil {
		return "", 0, "", nil, "", sErr
	}
	if !dbInfo.Mode().IsRegular() {
		return "", 0, "", nil, "", errors.New("源主数据库 ownward.sqlite 不是普通文件，保留现场与迁移日志")
	}

	ins, iErr := InspectStoreCopy(ctx, root, sourceID)
	if iErr == nil {
		if len(diskSnapIDs) > 0 {
			if err := verifySnapshotIDsAgainstSQLiteReadOnly(ctx, sourceDB, diskSnapIDs); err != nil {
				return "", 0, "", nil, "", err
			}
		}
		sysID := inspectedSystemID(ins)
		if sysID == "" && ins.HasLegacyControlRecord {
			var sErr error
			sysID, sErr = readLegacyControlRecordSystemIDLocked(ctx, root, sourceDB)
			if sErr != nil {
				return "", 0, "", nil, "", fmt.Errorf("读取源存储旧版权威控制记录失败，保留现场与迁移日志: %w", sErr)
			}
		}
		if sysID == "" {
			return "", 0, "", nil, "", errors.New("源存储缺少权威体系身份，无法证明连续性，保留现场与迁移日志")
		}
		cnt, dig, bErr := computeStreamingNonForgottenAssetsDigestLocked(ctx, root, sourceDB)
		if bErr != nil {
			return "", 0, "", nil, "", fmt.Errorf("核对源存储权威资产分块失败，保留现场与迁移日志: %w", bErr)
		}
		return sysID, cnt, dig, diskSnapIDs, halfTicket, nil
	}
	if !errors.Is(iErr, ErrNeedsExclusiveRecovery) {
		return "", 0, "", nil, "", fmt.Errorf("源存储无法验证归属（%v），保留现场与迁移日志", iErr)
	}

	// Source has uncheckpointed WAL/journal needing exclusive recovery: recover on a durably registered scratch copy!
	tmpDir, err := acquireRegisteredMigrationScratchLocked(root)
	if err != nil {
		return "", 0, "", nil, "", err
	}
	cleanupScratch := func() error {
		return sweepRegisteredMigrationScratchLocked(root)
	}
	tmpDB := filepath.Join(tmpDir, "ownward.sqlite")
	for _, suffix := range []string{"", "-wal", "-journal"} {
		sPath := sourceDB + suffix
		if _, stErr := os.Stat(sPath); errors.Is(stErr, os.ErrNotExist) {
			continue
		} else if stErr != nil {
			_ = cleanupScratch()
			return "", 0, "", nil, "", stErr
		}
		if err := copyRegularFile(ctx, sPath, tmpDB+suffix); err != nil {
			_ = cleanupScratch()
			return "", 0, "", nil, "", err
		}
	}
	if err := recoverCopiedSQLiteWAL(ctx, tmpDB); err != nil {
		_ = cleanupScratch()
		return "", 0, "", nil, "", fmt.Errorf("源存储 WAL 恢复核验失败，保留现场与迁移日志: %w", err)
	}
	if len(diskSnapIDs) > 0 {
		if err := verifySnapshotIDsAgainstSQLiteReadOnly(ctx, tmpDB, diskSnapIDs); err != nil {
			_ = cleanupScratch()
			return "", 0, "", nil, "", err
		}
	}
	recovered := DeploymentInspection{Root: root, Kind: DeploymentSQLite, StoreID: sourceID}
	u := url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(tmpDB), "/"), RawQuery: "mode=ro"}
	if err := inspectSQLiteOnce(ctx, u.String(), &recovered); err != nil {
		_ = cleanupScratch()
		return "", 0, "", nil, "", fmt.Errorf("源存储结构核验失败，保留现场与迁移日志: %w", err)
	}
	if !recovered.StructureValid {
		_ = cleanupScratch()
		return "", 0, "", nil, "", fmt.Errorf("源存储归属或结构校验未通过（%s），保留现场与迁移日志", recovered.StructureIssue)
	}
	sysID := inspectedSystemID(recovered)
	if sysID == "" && recovered.HasLegacyControlRecord {
		var sErr error
		sysID, sErr = readLegacyControlRecordSystemIDLocked(ctx, root, tmpDB)
		if sErr != nil {
			_ = cleanupScratch()
			return "", 0, "", nil, "", fmt.Errorf("读取源存储旧版权威控制记录失败，保留现场与迁移日志: %w", sErr)
		}
	}
	if sysID == "" {
		_ = cleanupScratch()
		return "", 0, "", nil, "", errors.New("源存储缺少权威体系身份，保留现场与迁移日志")
	}
	cnt, dig, bErr := computeStreamingNonForgottenAssetsDigestLocked(ctx, root, tmpDB)
	if bErr != nil {
		_ = cleanupScratch()
		return "", 0, "", nil, "", fmt.Errorf("核对源存储权威资产分块失败，保留现场与迁移日志: %w", bErr)
	}
	if err := cleanupScratch(); err != nil {
		return "", 0, "", nil, "", err
	}
	return sysID, cnt, dig, diskSnapIDs, halfTicket, nil
}

type verifiedSourceReclaimAuth struct {
	controlledCopies []string
	adoptedTicket    string
}

func verifyUnstartedSourceParityAndOwnershipLocked(
	ctx context.Context,
	root string,
	journal MigrationJournal,
	targetIns DeploymentInspection,
	targetCount int,
	targetDigest string,
	allowHalfTicket bool,
) (verifiedSourceReclaimAuth, error) {
	var auth verifiedSourceReclaimAuth
	if !targetIns.HasControl || targetIns.ControlState.InformationControl == nil {
		return auth, errors.New("目标存储权威控制身份不完整，保留源副本与迁移日志")
	}
	targetSys := strings.TrimSpace(targetIns.ControlState.InformationControl.SystemID)
	if targetSys == "" || !targetIns.HasAccessHeader || targetIns.AccessSystemID != targetSys {
		return auth, errors.New("目标存储权威控制头与访问控制头体系身份不完整或不一致，保留源副本与迁移日志")
	}
	if jSys := strings.TrimSpace(journal.SystemID); jSys != "" && jSys != targetSys {
		return auth, fmt.Errorf("目标存储体系身份（%s）与迁移日志记录的原体系身份（%s）不一致，保留源副本与迁移日志", targetSys, jSys)
	}
	srcSys, srcCount, srcDigest, snapIDs, halfTicket, err := inspectSourceForReclaimAuthorizationLocked(ctx, root, journal.SourceID, journal.TargetID, allowHalfTicket)
	if err != nil {
		return auth, err
	}
	if srcSys != targetSys {
		return auth, fmt.Errorf("目标存储体系身份（%s）与源存储体系身份（%s）不一致，保留源副本与迁移日志", targetSys, srcSys)
	}
	if srcCount != targetCount || srcDigest != targetDigest {
		return auth, fmt.Errorf("目标存储存活权威资产或分块摘要与源存储不一致（源 %d 条 vs 候选 %d 条），保留源副本与迁移日志", srcCount, targetCount)
	}
	auth.controlledCopies = snapIDs
	auth.adoptedTicket = halfTicket
	return auth, nil
}

func verifyAndFinalizeSwitchedMigrationLocked(
	ctx context.Context,
	root, assets, migPath, stage string,
	journal MigrationJournal,
	dc DataContract,
	step func(string) error,
) (int, error) {
	ins, err := InspectStoreCopy(ctx, root, journal.TargetID)
	if err != nil {
		return 0, fmt.Errorf("校验已切换目标库失败，保留源副本与迁移日志: %w", err)
	}
	if vErr := ValidateV2StoreContract(ins, dc); vErr != nil {
		return 0, fmt.Errorf("已切换目标库契约校验失败，保留源副本与迁移日志: %w", vErr)
	}
	targetSys := strings.TrimSpace(ins.ControlState.InformationControl.SystemID)
	if jSys := strings.TrimSpace(journal.SystemID); jSys != "" && jSys != targetSys {
		return 0, fmt.Errorf("目标存储体系身份（%s）与迁移日志记录的原体系身份（%s）不一致，保留源副本与迁移日志", targetSys, jSys)
	}

	targetDB := filepath.Join(root, "stores", journal.TargetID, "ownward.sqlite")
	targetCount, targetDigest, bErr := computeStreamingNonForgottenAssetsDigestLocked(ctx, root, targetDB)
	if bErr != nil {
		return 0, fmt.Errorf("已切换目标库权威资产与实际分块校验失败，保留源副本与迁移日志: %w", bErr)
	}
	if journal.AuthoritativeSHA256 != "" && (targetCount != journal.ExpectedAssets || targetDigest != journal.AuthoritativeSHA256) {
		return 0, fmt.Errorf("已切换目标库权威资产集合或分块摘要与迁移基准不一致（预期 %d 条，实际 %d 条），保留源副本与迁移日志", journal.ExpectedAssets, targetCount)
	}

	// Strict 3-state source directory ownership & parity verification BEFORE advancing marker or deleting source:
	// State 1: sourceDir does not exist -> already cleaned in prior run; idempotently finalize marker & journal.
	// State 2: sourceDir exists AND journal.SourceReclaimTicket != "" -> verify directory-bound reclaim ticket & controlled copies match.
	// State 3: sourceDir exists AND journal.SourceReclaimTicket == "" -> verify untouched source ownership, system_id, controlled copies, and full asset/chunk/metadata parity (adopting any matching half-issued ticket only AFTER full source/target parity passes!), then durably issue ticket + journal before deleting any file.
	sourceDir := filepath.Join(root, "stores", journal.SourceID)
	_, srcStatErr := os.Lstat(sourceDir)
	sourceExists := srcStatErr == nil
	if srcStatErr != nil && !errors.Is(srcStatErr, os.ErrNotExist) {
		return 0, srcStatErr
	}

	needIssueTicket := false
	var reclaimAuth verifiedSourceReclaimAuth
	allowedSnaps := make(map[string]bool)
	if sourceExists {
		if expectedTk := strings.TrimSpace(journal.SourceReclaimTicket); expectedTk != "" {
			var tk sourceReclaimTicket
			entries, rErr := os.ReadDir(sourceDir)
			if rErr != nil {
				return 0, rErr
			}
			if len(entries) > 0 {
				if tErr := readSmallJSON(filepath.Join(sourceDir, sourceReclaimTicketFile), &tk); tErr != nil {
					return 0, fmt.Errorf("源目录存在未完成清理文件但缺少有效回收凭据，保留现场与迁移日志: %w", tErr)
				}
				if tk.SourceID != journal.SourceID || tk.TargetID != journal.TargetID || tk.Ticket != expectedTk {
					return 0, errors.New("源目录回收凭据与当前迁移日志不匹配，保留现场与迁移日志")
				}
				for _, cid := range tk.ControlledCopies {
					if validStoreID(cid) {
						allowedSnaps[cid] = true
					}
				}
			}
			if _, _, err := scanSourceDirLayout(sourceDir, journal.SourceID, journal.TargetID, expectedTk, false, allowedSnaps); err != nil {
				return 0, err
			}
		} else {
			var vErr error
			reclaimAuth, vErr = verifyUnstartedSourceParityAndOwnershipLocked(ctx, root, journal, ins, targetCount, targetDigest, true)
			if vErr != nil {
				return 0, vErr
			}
			for _, cid := range reclaimAuth.controlledCopies {
				allowedSnaps[cid] = true
			}
			needIssueTicket = true
		}
	}

	if stage == "M3-b" {
		if err := writeDurableJSON(filepath.Join(assets, "manifest.json"), storagePointer{Format: ActiveMarkerFormat, ID: journal.TargetID}); err != nil {
			return 0, err
		}
		syncDirBestEffort(assets)
		if step != nil {
			if err := step("M3-c"); err != nil {
				return 0, err
			}
		}
	}

	var checkPtr, checkMarker storagePointer
	if err := readSmallJSON(filepath.Join(root, "storage.json"), &checkPtr); err != nil || checkPtr.ID != journal.TargetID {
		return 0, errors.New("切换后 storage.json 复核失败，保留源副本与迁移日志")
	}
	if err := readSmallJSON(filepath.Join(assets, "manifest.json"), &checkMarker); err != nil || checkMarker.Format != ActiveMarkerFormat || checkMarker.ID != journal.TargetID {
		return 0, errors.New("切换后 manifest.json 复核失败，保留源副本与迁移日志")
	}

	if sourceExists {
		if needIssueTicket {
			ticket := reclaimAuth.adoptedTicket
			if !validStoreID(ticket) {
				var tErr error
				ticket, tErr = newID()
				if tErr != nil {
					return 0, tErr
				}
			}
			tkPayload := sourceReclaimTicket{
				SourceID:         journal.SourceID,
				TargetID:         journal.TargetID,
				Ticket:           ticket,
				ControlledCopies: reclaimAuth.controlledCopies,
			}
			if err := writeDurableJSON(filepath.Join(sourceDir, sourceReclaimTicketFile), tkPayload); err != nil {
				return 0, err
			}
			syncDirBestEffort(sourceDir)
			journal.SystemID = targetSys
			journal.ExpectedAssets = targetCount
			journal.AuthoritativeSHA256 = targetDigest
			journal.SourceReclaimTicket = ticket
			if err := writeDurableJSON(migPath, journal); err != nil {
				return 0, err
			}
			syncDirBestEffort(root)
		}
		if err := removeAuthorizedSourceDirOrdered(sourceDir, journal.SourceID, journal.TargetID, journal.SourceReclaimTicket, allowedSnaps); err != nil {
			return 0, err
		}
		syncDirBestEffort(filepath.Join(root, "stores"))
	}
	if err := os.Remove(migPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	syncDirBestEffort(root)
	if step != nil {
		if err := step("M4"); err != nil {
			return 0, err
		}
	}
	return targetCount, nil
}

func removeAuthorizedSourceDirOrdered(sourceDir, sourceID, targetID, expectedTicket string, allowedSnaps map[string]bool) error {
	if _, _, err := scanSourceDirLayout(sourceDir, sourceID, targetID, expectedTicket, false, allowedSnaps); err != nil {
		return err
	}
	entries, err := os.ReadDir(sourceDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	hasTicket := false
	for _, ent := range entries {
		if ent.Name() == sourceReclaimTicketFile {
			hasTicket = true
			continue
		}
		if ent.IsDir() && ent.Name() == "snapshots" {
			snapDir := filepath.Join(sourceDir, "snapshots")
			snapEntries, sErr := os.ReadDir(snapDir)
			if sErr != nil && !errors.Is(sErr, os.ErrNotExist) {
				return sErr
			}
			for _, se := range snapEntries {
				if rmErr := os.Remove(filepath.Join(snapDir, se.Name())); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					return rmErr
				}
			}
			if rmErr := os.Remove(snapDir); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return rmErr
			}
			continue
		}
		p := filepath.Join(sourceDir, ent.Name())
		if rmErr := os.Remove(p); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return rmErr
		}
	}
	if hasTicket {
		tkPath := filepath.Join(sourceDir, sourceReclaimTicketFile)
		if rmErr := os.Remove(tkPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return rmErr
		}
	}
	if rmErr := os.Remove(sourceDir); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return rmErr
	}
	return nil
}

func finishMigrationSwitchLocked(ctx context.Context, root, assets, migPath string, journal MigrationJournal, dc DataContract, res MigrateResult, step func(string) error) (MigrateResult, error) {
	// M3-b: Atomically flip storage.json -> target_id (SOLE IRREVERSIBLE COMMIT POINT!).
	if err := writeDurableJSON(filepath.Join(root, "storage.json"), storagePointer{Format: storageFormat, ID: journal.TargetID}); err != nil {
		return res, err
	}
	syncDirBestEffort(root)
	if err := step("M3-b"); err != nil {
		return res, err
	}

	liveCount, err := verifyAndFinalizeSwitchedMigrationLocked(ctx, root, assets, migPath, "M3-b", journal, dc, step)
	if err != nil {
		return res, err
	}
	res.LiveAssets = liveCount
	return res, nil
}

func copyRegularFile(ctx context.Context, src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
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
	_, err = db.ExecContext(ctx, "PRAGMA journal_mode=WAL; PRAGMA synchronous=FULL; PRAGMA wal_checkpoint(TRUNCATE);")
	return err
}

func computeStreamingNonForgottenAssetsDigest(ctx context.Context, dbPath string) (int, string, error) {
	return computeStreamingNonForgottenAssetsDigestLocked(ctx, "", dbPath)
}

// computeStreamingNonForgottenAssetsDigestLocked opens dbPath strictly via a
// read-only SQLite handle (`mode=ro`, `PRAGMA query_only=ON`, restoring `-shm`
// absence if `!hadSHM` so neither `ownward.sqlite` nor `ownward.sqlite-wal` is
// ever checkpointed or modified) and hashes every live non-forgotten asset's
// full authoritative record (`id`, `revision`, `created`, `updated`, `kind`,
// `part=0` body chunks, `part=1` metadata chunks, `explicit_links`, plus any
// retained `asset_originals` `revision`, `part=0` body chunks, `part=1` metadata
// chunks, and `explicit_links`) in O(1) Go memory.
func computeStreamingNonForgottenAssetsDigestLocked(ctx context.Context, lockedRoot, dbPath string) (int, string, error) {
	_, conn, cleanupRO, err := openReadOnlySQLiteNoMutate(ctx, dbPath)
	if err != nil {
		return 0, "", err
	}
	defer cleanupRO()

	var hasOrigTbl, hasAuthItems, hasAuthHdr, hasCtrlRec, hasForgetTbls, hasExplicitLinks, hasAccPrincipals bool
	_ = conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='asset_originals')").Scan(&hasOrigTbl)
	_ = conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='authority_items')").Scan(&hasAuthItems)
	_ = conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='authority_header')").Scan(&hasAuthHdr)
	_ = conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='control_records')").Scan(&hasCtrlRec)
	_ = conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='forget_targets') AND EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='forget_operations')").Scan(&hasForgetTbls)
	_ = conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='explicit_links')").Scan(&hasExplicitLinks)
	_ = conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='access_principals')").Scan(&hasAccPrincipals)

	if hasForgetTbls {
		if err := validateUnderlyingForgetTables(ctx, conn); err != nil {
			return 0, "", err
		}
	}

	// Match ensureLegacyAuthorityHeader's exact authoritative commit boundary:
	// authority_items is the committed split source ONLY AFTER authority_header(singleton=1) exists.
	// If authority_header(singleton=1) is absent (even when authority_header / authority_items tables
	// were already created empty!) and control_records(key='authority') exists, control_records(key='authority')
	// is the committed authority and MUST be streamed cleanly via streamLegacyControlRecordAuthority.
	var hasAuthHeaderRow bool
	if hasAuthHdr {
		if err := conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM authority_header WHERE singleton=1)").Scan(&hasAuthHeaderRow); err != nil {
			return 0, "", err
		}
	}

	// Lazily initialize a disk-backed exclusion DB ONLY if legacy v1 authority_items
	// or unsplit control_records('authority') contains forget operations.
	var exclDB *sql.DB
	var exclLookupStmt *sql.Stmt
	var exclScratchPath string
	var roScratchDir string
	var tempRoDir string
	var usedRegisteredScratch bool
	defer func() {
		if exclLookupStmt != nil {
			_ = exclLookupStmt.Close()
		}
		if exclDB != nil {
			_ = exclDB.Close()
		}
		if exclScratchPath != "" {
			_ = os.Remove(exclScratchPath)
		}
		if tempRoDir != "" {
			_ = os.RemoveAll(tempRoDir)
		}
		if usedRegisteredScratch && lockedRoot != "" {
			_ = sweepRegisteredMigrationScratchLocked(lockedRoot)
		}
	}()

	ensureScratchDir := func() (string, error) {
		if roScratchDir != "" {
			return roScratchDir, nil
		}
		if lockedRoot != "" {
			dir, rErr := acquireRegisteredMigrationScratchLocked(lockedRoot)
			if rErr != nil {
				return "", rErr
			}
			usedRegisteredScratch = true
			roScratchDir = dir
			return dir, nil
		}
		dir, tErr := os.MkdirTemp("", "ownward-mig-ro-*")
		if tErr != nil {
			return "", tErr
		}
		tempRoDir = dir
		roScratchDir = dir
		return dir, nil
	}

	ensureExclDB := func() error {
		if exclDB != nil {
			return nil
		}
		dir, dErr := ensureScratchDir()
		if dErr != nil {
			return dErr
		}
		exclScratchPath = filepath.Join(dir, "excl.sqlite")
		edb, oErr := sql.Open("sqlite", filepath.ToSlash(exclScratchPath))
		if oErr != nil {
			return oErr
		}
		edb.SetMaxOpenConns(1)
		if _, eErr := edb.ExecContext(ctx, `PRAGMA journal_mode=OFF; PRAGMA synchronous=OFF; PRAGMA cache_size=-1024;
 CREATE TABLE excluded_assets(asset TEXT PRIMARY KEY) WITHOUT ROWID;
 CREATE TABLE legacy_audits(id TEXT PRIMARY KEY, audit_sha TEXT NOT NULL) WITHOUT ROWID;
 CREATE TABLE legacy_principals(id TEXT PRIMARY KEY, revision INTEGER NOT NULL, has_manage INTEGER NOT NULL) WITHOUT ROWID;
 CREATE TABLE pending_approved_ops(
  seq INTEGER PRIMARY KEY,
  id TEXT NOT NULL UNIQUE,
  approver TEXT NOT NULL,
  approver_rev INTEGER NOT NULL,
  audit_sha TEXT NOT NULL,
  targets_json BLOB NOT NULL
 );`); eErr != nil {
			_ = edb.Close()
			return eErr
		}
		lStmt, pErr := edb.PrepareContext(ctx, "SELECT EXISTS(SELECT 1 FROM excluded_assets WHERE asset=?)")
		if pErr != nil {
			_ = edb.Close()
			return pErr
		}
		exclDB = edb
		exclLookupStmt = lStmt
		return nil
	}

	addLegacyExcludedBatch := func(ids []string) error {
		if len(ids) == 0 {
			return nil
		}
		if err := ensureExclDB(); err != nil {
			return err
		}
		tx, tErr := exclDB.BeginTx(ctx, nil)
		if tErr != nil {
			return tErr
		}
		stmt, pErr := tx.PrepareContext(ctx, "INSERT OR IGNORE INTO excluded_assets(asset) VALUES(?)")
		if pErr != nil {
			_ = tx.Rollback()
			return pErr
		}
		for _, aid := range ids {
			if _, iErr := stmt.ExecContext(ctx, aid); iErr != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				return iErr
			}
		}
		_ = stmt.Close()
		return tx.Commit()
	}

	type stagedAuditHash struct {
		id, sha string
	}
	addLegacyAuditBatch := func(items []stagedAuditHash) error {
		if len(items) == 0 {
			return nil
		}
		if err := ensureExclDB(); err != nil {
			return err
		}
		tx, tErr := exclDB.BeginTx(ctx, nil)
		if tErr != nil {
			return tErr
		}
		stmt, pErr := tx.PrepareContext(ctx, "INSERT OR REPLACE INTO legacy_audits(id, audit_sha) VALUES(?, ?)")
		if pErr != nil {
			_ = tx.Rollback()
			return pErr
		}
		for _, it := range items {
			if _, iErr := stmt.ExecContext(ctx, it.id, it.sha); iErr != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				return iErr
			}
		}
		_ = stmt.Close()
		return tx.Commit()
	}

	type stagedPendingApproved struct {
		seq         int64
		id          string
		approver    string
		approverRev uint64
		auditSHA    string
		targets     []contract.AssetVersion
	}
	hasPendingApproved := false
	addPendingApprovedBatch := func(items []stagedPendingApproved) error {
		if len(items) == 0 {
			return nil
		}
		if err := ensureExclDB(); err != nil {
			return err
		}
		tx, tErr := exclDB.BeginTx(ctx, nil)
		if tErr != nil {
			return tErr
		}
		stmt, pErr := tx.PrepareContext(ctx, "INSERT OR REPLACE INTO pending_approved_ops(seq, id, approver, approver_rev, audit_sha, targets_json) VALUES(?, ?, ?, ?, ?, ?)")
		if pErr != nil {
			_ = tx.Rollback()
			return pErr
		}
		for _, it := range items {
			tb, mErr := json.Marshal(it.targets)
			if mErr != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				return mErr
			}
			if _, iErr := stmt.ExecContext(ctx, it.seq, it.id, it.approver, it.approverRev, it.auditSHA, tb); iErr != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				return iErr
			}
		}
		_ = stmt.Close()
		if err := tx.Commit(); err != nil {
			return err
		}
		hasPendingApproved = true
		return nil
	}

	stageParsedAuthorityOp := func(
		seq int64,
		parsedOp parsedLegacyAuthorityOperation,
		batchAssets *[]string,
		auditBatch *[]stagedAuditHash,
		approvedBatch *[]stagedPendingApproved,
	) error {
		if !parsedOp.isForget {
			return nil
		}
		uState, uTargets, uErr := loadUnderlyingForgetOperation(ctx, conn, hasForgetTbls, parsedOp.id)
		if uErr != nil {
			return uErr
		}
		if uState != "" && uState != "staging" {
			if err := ensureMatchingForgetTargets(parsedOp.id, uTargets, parsedOp.targets); err != nil {
				return err
			}
		}
		switch parsedOp.effState {
		case "stopping", "cleaning", "completed":
			if uState == "declined" {
				return fmt.Errorf("旧版遗忘操作 %s 权威状态 %q 与底层状态 %q 冲突", parsedOp.id, parsedOp.effState, uState)
			}
			*auditBatch = append(*auditBatch, stagedAuditHash{id: parsedOp.id, sha: parsedOp.auditSHA})
			for _, tv := range parsedOp.targets {
				*batchAssets = append(*batchAssets, tv.ID)
			}
		case "declined", "superseded":
			if uState == "cleaning" || uState == "complete" {
				return fmt.Errorf("旧版遗忘操作 %s 权威状态 %q 与底层状态 %q 冲突", parsedOp.id, parsedOp.effState, uState)
			}
			*auditBatch = append(*auditBatch, stagedAuditHash{id: parsedOp.id, sha: parsedOp.auditSHA})
		case "awaiting_approval", "proposed", "staging":
			if uState == "cleaning" || uState == "complete" {
				return fmt.Errorf("旧版遗忘操作 %s 权威状态 %q 与底层状态 %q 冲突", parsedOp.id, parsedOp.effState, uState)
			}
			if uState == "declined" {
				*auditBatch = append(*auditBatch, stagedAuditHash{id: parsedOp.id, sha: parsedOp.auditSHA})
			}
		case "approved":
			if uState == "declined" {
				return fmt.Errorf("旧版遗忘操作 %s 权威状态 %q 与底层状态 %q 冲突", parsedOp.id, parsedOp.effState, uState)
			}
			*approvedBatch = append(*approvedBatch, stagedPendingApproved{
				seq:         seq,
				id:          parsedOp.id,
				approver:    parsedOp.approver,
				approverRev: parsedOp.approverRev,
				auditSHA:    parsedOp.auditSHA,
				targets:     parsedOp.targets,
			})
		default:
			return fmt.Errorf("旧版遗忘操作 %s 状态 %q 无法识别", parsedOp.id, parsedOp.effState)
		}
		return nil
	}

	readFromAuthItems := hasAuthItems
	fromMonolithicCtrl := false
	if !hasAuthHeaderRow && hasCtrlRec {
		sDir, dErr := ensureScratchDir()
		if dErr != nil {
			return 0, "", dErr
		}
		parseBudget, bErr := resourcebudget.New(8*resourcebudget.MiB, 2*resourcebudget.MiB)
		if bErr != nil {
			return 0, "", bErr
		}
		var batch []string
		var auditBatch []stagedAuditHash
		var approvedBatch []stagedPendingApproved
		var principalBatch []legacyPrincipalItem
		flushPrincipals := func() error {
			if len(principalBatch) == 0 {
				return nil
			}
			if err := ensureExclDB(); err != nil {
				return err
			}
			tx, tErr := exclDB.BeginTx(ctx, nil)
			if tErr != nil {
				return tErr
			}
			stmt, pErr := tx.PrepareContext(ctx, "INSERT OR REPLACE INTO legacy_principals(id, revision, has_manage) VALUES(?, ?, ?)")
			if pErr != nil {
				_ = tx.Rollback()
				return pErr
			}
			for _, pr := range principalBatch {
				hm := 0
				if pr.hasManagePermission() {
					hm = 1
				}
				if _, iErr := stmt.ExecContext(ctx, strings.TrimSpace(pr.ID), pr.Revision, hm); iErr != nil {
					_ = stmt.Close()
					_ = tx.Rollback()
					return iErr
				}
			}
			_ = stmt.Close()
			principalBatch = principalBatch[:0]
			return tx.Commit()
		}
		var ctrlOpSeq int64
		foundCtrlAuth, cErr := streamLegacyControlRecordAuthorityWithPrincipals(ctx, conn, sDir, parseBudget, nil, func(pr legacyPrincipalItem) error {
			principalBatch = append(principalBatch, pr)
			if len(principalBatch) >= 128 {
				return flushPrincipals()
			}
			return nil
		}, func(op legacyAuthorityOpItem) error {
			parsedOp, pErr := parseLegacyAuthorityOperationRow(false, "", "", op.RawJSON)
			if pErr != nil {
				return pErr
			}
			ctrlOpSeq++
			if err := stageParsedAuthorityOp(ctrlOpSeq, parsedOp, &batch, &auditBatch, &approvedBatch); err != nil {
				return err
			}
			if len(batch) >= 256 {
				if err := addLegacyExcludedBatch(batch); err != nil {
					return err
				}
				batch = batch[:0]
			}
			if len(auditBatch) >= 128 {
				if err := addLegacyAuditBatch(auditBatch); err != nil {
					return err
				}
				auditBatch = auditBatch[:0]
			}
			if len(approvedBatch) >= 64 {
				if err := addPendingApprovedBatch(approvedBatch); err != nil {
					return err
				}
				approvedBatch = approvedBatch[:0]
			}
			return nil
		})
		if cErr != nil {
			return 0, "", cErr
		}
		if foundCtrlAuth {
			fromMonolithicCtrl = true
			readFromAuthItems = false
			if err := flushPrincipals(); err != nil {
				return 0, "", err
			}
			if err := addLegacyExcludedBatch(batch); err != nil {
				return 0, "", err
			}
			if err := addLegacyAuditBatch(auditBatch); err != nil {
				return 0, "", err
			}
			if err := addPendingApprovedBatch(approvedBatch); err != nil {
				return 0, "", err
			}
		}
	}

	if readFromAuthItems {
		const authPage = 64
		var lastSeq int64 = -1
		for {
			if err := ctx.Err(); err != nil {
				return 0, "", err
			}
			aRows, aErr := conn.QueryContext(ctx, `SELECT sequence, id, state, data FROM authority_items
 WHERE kind='operations' AND sequence > ?
 ORDER BY sequence ASC LIMIT ?`, lastSeq, authPage)
			if aErr != nil {
				return 0, "", aErr
			}
			type rawAuthRow struct {
				seq    int64
				id, st string
				raw    []byte
			}
			var rawRows []rawAuthRow
			fetched := 0
			for aRows.Next() {
				var rr rawAuthRow
				if sErr := aRows.Scan(&rr.seq, &rr.id, &rr.st, &rr.raw); sErr != nil {
					aRows.Close()
					return 0, "", sErr
				}
				lastSeq = rr.seq
				fetched++
				rawRows = append(rawRows, rr)
			}
			if rErr := aRows.Err(); rErr != nil {
				aRows.Close()
				return 0, "", rErr
			}
			aRows.Close()

			var batchAssets []string
			var auditBatch []stagedAuditHash
			var approvedBatch []stagedPendingApproved
			for _, rr := range rawRows {
				parsedOp, pErr := parseLegacyAuthorityOperationRow(true, rr.id, rr.st, rr.raw)
				if pErr != nil {
					return 0, "", pErr
				}
				if err := stageParsedAuthorityOp(rr.seq, parsedOp, &batchAssets, &auditBatch, &approvedBatch); err != nil {
					return 0, "", err
				}
			}
			if err := addLegacyExcludedBatch(batchAssets); err != nil {
				return 0, "", err
			}
			if err := addLegacyAuditBatch(auditBatch); err != nil {
				return 0, "", err
			}
			if err := addPendingApprovedBatch(approvedBatch); err != nil {
				return 0, "", err
			}
			if fetched < authPage {
				break
			}
		}
	}

	if hasPendingApproved && exclDB != nil {
		// Preload any assets already committed to erasure in underlying forget_operations(cleaning/complete)
		// so Pass 2 resolves approved operations against the exact same live set as migrateV1ForgetOperationsTx.
		if hasForgetTbls {
			uCurOp, uCurAsset := "", ""
			for {
				uRows, uErr := conn.QueryContext(ctx, `SELECT t.operation, t.asset
 FROM forget_targets t JOIN forget_operations f ON f.id=t.operation
 WHERE f.state IN ('cleaning','complete')
   AND (t.operation > ? OR (t.operation = ? AND t.asset > ?))
 ORDER BY t.operation ASC, t.asset ASC LIMIT 256`, uCurOp, uCurOp, uCurAsset)
				if uErr != nil {
					return 0, "", uErr
				}
				var uBatch []string
				uFetched := 0
				for uRows.Next() {
					var opID, aid string
					if sErr := uRows.Scan(&opID, &aid); sErr != nil {
						uRows.Close()
						return 0, "", sErr
					}
					uCurOp, uCurAsset = opID, aid
					uFetched++
					uBatch = append(uBatch, aid)
				}
				if rErr := uRows.Err(); rErr != nil {
					uRows.Close()
					return 0, "", rErr
				}
				uRows.Close()
				if err := addLegacyExcludedBatch(uBatch); err != nil {
					return 0, "", err
				}
				if uFetched < 256 {
					break
				}
			}
		}

		var hasStagedPrincipals bool
		if fromMonolithicCtrl {
			if err := exclDB.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM legacy_principals)").Scan(&hasStagedPrincipals); err != nil {
				return 0, "", err
			}
		}
		principalCheck := func(approver string, approverRev uint64) (bool, error) {
			if fromMonolithicCtrl {
				var stagedOK bool
				if hasStagedPrincipals {
					var rev uint64
					var hm int
					err := exclDB.QueryRowContext(ctx, "SELECT revision, has_manage FROM legacy_principals WHERE id=?", approver).Scan(&rev, &hm)
					if errors.Is(err, sql.ErrNoRows) {
						return false, nil
					}
					if err != nil {
						return false, err
					}
					if rev != approverRev || hm == 0 {
						return false, nil
					}
					stagedOK = true
				}
				return verifyLegacyPrincipalApprovalOnQueryer(ctx, conn, false, hasAccPrincipals, stagedOK, hasStagedPrincipals, approver, approverRev)
			}
			return verifyLegacyPrincipalApprovalOnQueryer(ctx, conn, hasAuthItems, hasAccPrincipals, false, false, approver, approverRev)
		}
		alreadyErasingCheck := func(assetID string) (bool, error) {
			var excluded bool
			err := exclLookupStmt.QueryRowContext(ctx, assetID).Scan(&excluded)
			return excluded, err
		}

		var pSeq int64 = -1
		for {
			pRows, pErr := exclDB.QueryContext(ctx, "SELECT seq, id, approver, approver_rev, audit_sha, targets_json FROM pending_approved_ops WHERE seq > ? ORDER BY seq ASC LIMIT 64", pSeq)
			if pErr != nil {
				return 0, "", pErr
			}
			var pItems []stagedPendingApproved
			for pRows.Next() {
				var it stagedPendingApproved
				var tb []byte
				if sErr := pRows.Scan(&it.seq, &it.id, &it.approver, &it.approverRev, &it.auditSHA, &tb); sErr != nil {
					pRows.Close()
					return 0, "", sErr
				}
				if uErr := json.Unmarshal(tb, &it.targets); uErr != nil {
					pRows.Close()
					return 0, "", uErr
				}
				pSeq = it.seq
				pItems = append(pItems, it)
			}
			if rErr := pRows.Err(); rErr != nil {
				pRows.Close()
				return 0, "", rErr
			}
			pRows.Close()
			if len(pItems) == 0 {
				break
			}
			var auditBatch []stagedAuditHash
			for _, it := range pItems {
				outcome, eErr := evaluateLegacyApprovedForget(ctx, conn, hasForgetTbls, principalCheck, alreadyErasingCheck, it.id, it.approver, it.approverRev, it.targets)
				if eErr != nil {
					return 0, "", eErr
				}
				auditBatch = append(auditBatch, stagedAuditHash{id: it.id, sha: it.auditSHA})
				if outcome == legacyApprovedContinueExistingBarrier || outcome == legacyApprovedCommitFreshBarrier {
					eraseIDs := make([]string, 0, len(it.targets))
					for _, tv := range it.targets {
						eraseIDs = append(eraseIDs, tv.ID)
					}
					if err := addLegacyExcludedBatch(eraseIDs); err != nil {
						return 0, "", err
					}
				}
			}
			if err := addLegacyAuditBatch(auditBatch); err != nil {
				return 0, "", err
			}
			if len(pItems) < 64 {
				break
			}
		}
	}

	chunkStmt, err := conn.PrepareContext(ctx, "SELECT ordinal, bytes FROM content_chunks WHERE payload=? AND part=? ORDER BY ordinal ASC")
	if err != nil {
		return 0, "", err
	}
	defer chunkStmt.Close()

	var linksStmt *sql.Stmt
	if hasExplicitLinks {
		linksStmt, err = conn.PrepareContext(ctx, "SELECT ordinal, target, qualifies, start_rune, end_rune FROM explicit_links WHERE payload=? ORDER BY ordinal ASC")
		if err != nil {
			return 0, "", err
		}
		defer linksStmt.Close()
	}

	verifyPayloadAllParts := func(label, payloadID, state string, expectedContentBytes, expectedDetailsBytes int64, expectedDigest string) (string, string, string, error) {
		if state != "ready" && state != "published" {
			return "", "", "", fmt.Errorf("%s 权威载荷未处于已提交就绪态（payload=%s, state=%q）", label, payloadID, state)
		}
		expectedDigest = strings.ToLower(strings.TrimSpace(expectedDigest))
		if expectedContentBytes < 0 || expectedDetailsBytes < 0 || len(expectedDigest) != 64 {
			return "", "", "", fmt.Errorf("%s 权威载荷记录长度或摘要损坏（payload=%s）", label, payloadID)
		}
		cRows, qErr := chunkStmt.QueryContext(ctx, payloadID, 0)
		if qErr != nil {
			return "", "", "", qErr
		}
		chHasher := sha256.New()
		var cTotal int64
		nextOrd := 0
		for cRows.Next() {
			if err := ctx.Err(); err != nil {
				cRows.Close()
				return "", "", "", err
			}
			var ord int
			var chunk []byte
			if sErr := cRows.Scan(&ord, &chunk); sErr != nil {
				cRows.Close()
				return "", "", "", sErr
			}
			if ord != nextOrd {
				cRows.Close()
				return "", "", "", fmt.Errorf("%s 正文分块缺失或序号不连续（payload=%s, expected=%d, got=%d）", label, payloadID, nextOrd, ord)
			}
			nextOrd++
			cTotal += int64(len(chunk))
			_, _ = chHasher.Write(chunk)
		}
		if rErr := cRows.Err(); rErr != nil {
			cRows.Close()
			return "", "", "", rErr
		}
		cRows.Close()
		actualContentHex := hex.EncodeToString(chHasher.Sum(nil))
		if cTotal != expectedContentBytes || !strings.EqualFold(actualContentHex, expectedDigest) {
			return "", "", "", fmt.Errorf("%s 正文分块缺失或摘要不一致（payload=%s, 实际 %dB/%s, 预期 %dB/%s）",
				label, payloadID, cTotal, actualContentHex, expectedContentBytes, expectedDigest)
		}

		dRows, dErr := chunkStmt.QueryContext(ctx, payloadID, 1)
		if dErr != nil {
			return "", "", "", dErr
		}
		detHasher := sha256.New()
		var dTotal int64
		dOrd := 0
		for dRows.Next() {
			if err := ctx.Err(); err != nil {
				dRows.Close()
				return "", "", "", err
			}
			var ord int
			var chunk []byte
			if sErr := dRows.Scan(&ord, &chunk); sErr != nil {
				dRows.Close()
				return "", "", "", sErr
			}
			if ord != dOrd {
				dRows.Close()
				return "", "", "", fmt.Errorf("%s 元数据分块缺失或序号不连续（payload=%s, expected=%d, got=%d）", label, payloadID, dOrd, ord)
			}
			dOrd++
			dTotal += int64(len(chunk))
			_, _ = detHasher.Write(chunk)
		}
		if rErr := dRows.Err(); rErr != nil {
			dRows.Close()
			return "", "", "", rErr
		}
		dRows.Close()
		if dTotal != expectedDetailsBytes {
			return "", "", "", fmt.Errorf("%s 元数据分块长度不一致（payload=%s, 实际 %dB, 预期 %dB）",
				label, payloadID, dTotal, expectedDetailsBytes)
		}
		actualDetailsHex := hex.EncodeToString(detHasher.Sum(nil))

		linksHasher := sha256.New()
		if linksStmt != nil {
			lRows, lErr := linksStmt.QueryContext(ctx, payloadID)
			if lErr != nil {
				return "", "", "", lErr
			}
			for lRows.Next() {
				var ord, qual, sRune, eRune int64
				var target string
				if sErr := lRows.Scan(&ord, &target, &qual, &sRune, &eRune); sErr != nil {
					lRows.Close()
					return "", "", "", sErr
				}
				fmt.Fprintf(linksHasher, "%d\x00%s\x00%d\x00%d\x00%d\n", ord, target, qual, sRune, eRune)
			}
			if rErr := lRows.Err(); rErr != nil {
				lRows.Close()
				return "", "", "", rErr
			}
			lRows.Close()
		}
		return actualContentHex, actualDetailsHex, hex.EncodeToString(linksHasher.Sum(nil)), nil
	}

	origSelect := "0, 0, '', '', '', 0, 0, ''"
	origJoin := ""
	if hasOrigTbl {
		origSelect = "CASE WHEN o.asset IS NOT NULL THEN 1 ELSE 0 END, coalesce(o.revision,0), coalesce(o.payload,''), coalesce(op.id,''), coalesce(op.state,''), coalesce(op.content_bytes,0), coalesce(op.details_bytes,0), coalesce(op.digest,'')"
		origJoin = "LEFT JOIN asset_originals o ON o.asset=a.id LEFT JOIN payloads op ON op.id=o.payload"
	}
	forgetFilter := ""
	if hasForgetTbls {
		forgetFilter = "AND NOT EXISTS(SELECT 1 FROM forget_targets t JOIN forget_operations f ON f.id=t.operation WHERE t.asset=a.id AND t.revision>0 AND f.state IN ('cleaning','complete'))"
	}
	query := fmt.Sprintf(`SELECT a.id, a.revision, a.created, a.updated, a.kind, a.payload,
  coalesce(p.id,''), coalesce(p.state,''), coalesce(p.content_bytes,0), coalesce(p.details_bytes,0), coalesce(p.digest,''),
  %s
 FROM assets a LEFT JOIN payloads p ON p.id=a.payload %s
 WHERE a.deleted=0
   AND a.id > ?
   %s
 ORDER BY a.id ASC LIMIT 256`, origSelect, origJoin, forgetFilter)

	type assetBaselineRow struct {
		id, created, updated, kind, payload string
		pID, pState, pDigest                string
		rev                                 uint64
		cBytes, dBytes                      int64
		hasOrig                             int
		origRev                             uint64
		origPayload, origPID, origState     string
		origDigest                          string
		origCBytes, origDBytes              int64
	}

	h := sha256.New()
	total := 0
	cursor := ""
	for {
		if err := ctx.Err(); err != nil {
			return 0, "", err
		}
		rows, qErr := conn.QueryContext(ctx, query, cursor)
		if qErr != nil {
			return 0, "", qErr
		}
		var page []assetBaselineRow
		for rows.Next() {
			var r assetBaselineRow
			if sErr := rows.Scan(
				&r.id, &r.rev, &r.created, &r.updated, &r.kind, &r.payload,
				&r.pID, &r.pState, &r.cBytes, &r.dBytes, &r.pDigest,
				&r.hasOrig, &r.origRev, &r.origPayload, &r.origPID, &r.origState, &r.origCBytes, &r.origDBytes, &r.origDigest,
			); sErr != nil {
				rows.Close()
				return 0, "", sErr
			}
			cursor = r.id
			page = append(page, r)
		}
		if rErr := rows.Err(); rErr != nil {
			rows.Close()
			return 0, "", rErr
		}
		rows.Close()
		if len(page) == 0 {
			break
		}

		for _, r := range page {
			if exclLookupStmt != nil {
				var excluded bool
				if lErr := exclLookupStmt.QueryRowContext(ctx, r.id).Scan(&excluded); lErr != nil {
					return 0, "", lErr
				}
				if excluded {
					continue
				}
			}
			if r.pID == "" {
				return 0, "", errors.New("存活资产关联的权威载荷记录缺失")
			}
			if r.hasOrig != 0 && r.origPID == "" {
				return 0, "", errors.New("留存原件关联的权威载荷记录缺失")
			}
			actualContentHex, actualDetailsHex, linksHex, vErr := verifyPayloadAllParts("资产 "+r.id, r.payload, r.pState, r.cBytes, r.dBytes, r.pDigest)
			if vErr != nil {
				return 0, "", vErr
			}
			var origContentHex, origDetailsHex, origLinksHex string
			if r.hasOrig != 0 {
				var oErr error
				origContentHex, origDetailsHex, origLinksHex, oErr = verifyPayloadAllParts("资产原件 "+r.id, r.origPayload, r.origState, r.origCBytes, r.origDBytes, r.origDigest)
				if oErr != nil {
					return 0, "", oErr
				}
			}
			total++
			fmt.Fprintf(h, "%s\x00%d\x00%s\x00%s\x00%s\x00%d\x00%s\x00%d\x00%s\x00%s\x00%d\x00%d\x00%s\x00%d\x00%s\x00%s\n",
				r.id, r.rev, r.created, r.updated, r.kind,
				r.cBytes, actualContentHex, r.dBytes, actualDetailsHex, linksHex,
				r.origRev, r.origCBytes, origContentHex, r.origDBytes, origDetailsHex, origLinksHex)
		}
		if len(page) < 256 {
			break
		}
	}

	// Include canonical historical forget authorization audit digests in the same
	// authoritative dataset SHA-256 so any dropped or altered audit field blocks
	// switching or source deletion!
	if exclDB != nil {
		laRows, laErr := exclDB.QueryContext(ctx, "SELECT id, audit_sha FROM legacy_audits ORDER BY id ASC")
		if laErr != nil {
			return 0, "", laErr
		}
		for laRows.Next() {
			var opID, aSHA string
			if sErr := laRows.Scan(&opID, &aSHA); sErr != nil {
				laRows.Close()
				return 0, "", sErr
			}
			fmt.Fprintf(h, "LEGACY_AUDIT\x00%s\x00%s\n", opID, aSHA)
		}
		if rErr := laRows.Err(); rErr != nil {
			laRows.Close()
			return 0, "", rErr
		}
		laRows.Close()
	} else if hasForgetTbls && !hasAuthItems && !hasCtrlRec {
		hasReqJSON, cErr := hasColumnQueryer(ctx, conn, "forget_operations", "request_json")
		if cErr != nil {
			return 0, "", cErr
		}
		if hasReqJSON {
			fCursor := ""
			for {
				if err := ctx.Err(); err != nil {
					return 0, "", err
				}
				fRows, qErr := conn.QueryContext(ctx, "SELECT id, request_json FROM forget_operations WHERE id > ? ORDER BY id ASC LIMIT 64", fCursor)
				if qErr != nil {
					return 0, "", qErr
				}
				fetchedF := 0
				for fRows.Next() {
					var opID string
					var reqRaw []byte
					if sErr := fRows.Scan(&opID, &reqRaw); sErr != nil {
						fRows.Close()
						return 0, "", sErr
					}
					fCursor = opID
					fetchedF++
					if len(reqRaw) == 0 {
						continue
					}
					var env struct {
						LegacyAudit json.RawMessage `json:"legacy_audit"`
					}
					if uErr := json.Unmarshal(reqRaw, &env); uErr != nil {
						fRows.Close()
						return 0, "", fmt.Errorf("目标遗忘操作 %s request_json 解析失败: %w", opID, uErr)
					}
					if len(bytes.TrimSpace(env.LegacyAudit)) > 0 && string(bytes.TrimSpace(env.LegacyAudit)) != "null" {
						aSHA, aErr := canonicalAuditJSONSHA256(env.LegacyAudit)
						if aErr != nil {
							fRows.Close()
							return 0, "", aErr
						}
						fmt.Fprintf(h, "LEGACY_AUDIT\x00%s\x00%s\n", opID, aSHA)
					}
				}
				if rErr := fRows.Err(); rErr != nil {
					fRows.Close()
					return 0, "", rErr
				}
				fRows.Close()
				if fetchedF < 64 {
					break
				}
			}
		}
	}

	return total, hex.EncodeToString(h.Sum(nil)), nil
}

func verifyConvertedV2StoreLocked(ctx context.Context, root, targetID, targetDB string, journal MigrationJournal, dc DataContract, expectedCount int, expectedDigest string) error {
	ins, err := InspectStoreCopy(ctx, root, targetID)
	if err != nil {
		return fmt.Errorf("迁移候选库结构检查失败: %w", err)
	}
	if err := ValidateV2StoreContract(ins, dc); err != nil {
		return fmt.Errorf("迁移候选库契约校验未通过: %w", err)
	}
	targetSys := strings.TrimSpace(ins.ControlState.InformationControl.SystemID)
	if jSys := strings.TrimSpace(journal.SystemID); jSys != "" && jSys != targetSys {
		return fmt.Errorf("迁移候选库体系身份（%s）与原库体系身份（%s）不一致", targetSys, jSys)
	}
	db, err := sql.Open("sqlite", filepath.ToSlash(targetDB))
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var integrity string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		return fmt.Errorf("迁移候选库完整性检查未通过: %q %v", integrity, err)
	}
	var tableCount int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'").Scan(&tableCount); err != nil {
		return err
	}
	if tableCount != 46 {
		return fmt.Errorf("迁移候选库持久非系统表数量为 %d（应精确为 46）", tableCount)
	}
	_ = db.Close()
	actualCount, actualDigest, err := computeStreamingNonForgottenAssetsDigestLocked(ctx, root, targetDB)
	if err != nil {
		return err
	}
	if actualCount != expectedCount || actualDigest != expectedDigest {
		return fmt.Errorf("迁移前后存活资产数量或权威正文/元数据/原件摘要不一致: count %d -> %d", expectedCount, actualCount)
	}
	return nil
}

type convertStats struct {
	systemID         string
	preservedOrgs    int
	retiredOrgs      int
	continuedForgets int
}

func convertSQLiteV1ToV2(ctx context.Context, dbPath, targetStoreID string, initial contract.ControlState, dc DataContract, budget *resourcebudget.Budget) error {
	_, err := convertSQLiteV1ToV2WithStats(ctx, dbPath, targetStoreID, initial, dc, budget, nil)
	return err
}

func convertSQLiteV1ToV2WithStats(ctx context.Context, dbPath, targetStoreID string, initial contract.ControlState, dc DataContract, budget *resourcebudget.Budget, compatSpace func(source, target string) bool) (convertStats, error) {
	var stats convertStats
	instID, err := newInstanceID()
	if err != nil {
		return stats, err
	}
	confirmSecret, err := newSecretHex()
	if err != nil {
		return stats, err
	}

	db, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
	if err != nil {
		return stats, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		return stats, err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "PRAGMA journal_mode=WAL; PRAGMA synchronous=FULL; PRAGMA secure_delete=ON; PRAGMA foreign_keys=OFF; PRAGMA temp_store=FILE; PRAGMA cache_size=-2048; PRAGMA busy_timeout=5000;"); err != nil {
		return stats, err
	}

	// If legacy control_records('authority') was not yet split into authority_header, extract it first.
	if err := ensureLegacyAuthorityHeader(ctx, conn, filepath.Dir(dbPath), budget); err != nil {
		return stats, err
	}

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return stats, err
	}
	defer tx.Rollback()

	// Ensure all v2 tables exist.
	if _, err := tx.ExecContext(ctx, originalsSchema+compatSchema); err != nil {
		return stats, err
	}
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS storage_migration(id TEXT PRIMARY KEY, activated INTEGER NOT NULL DEFAULT 0);`); err != nil {
		return stats, err
	}

	// Read existing v1 control state and require preserved system identity.
	var oldCS contract.ControlState
	var rawHdr []byte
	if err := tx.QueryRowContext(ctx, "SELECT data FROM authority_header WHERE singleton=1").Scan(&rawHdr); err == nil {
		if oldCS, err = decodePersistedControlHeader(rawHdr); err != nil {
			return stats, fmt.Errorf("解析源权威控制头失败: %w", err)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return stats, err
	}
	systemID := ""
	var deletionEpoch, controlRev uint64
	if oldCS.InformationControl != nil {
		systemID = strings.TrimSpace(oldCS.InformationControl.SystemID)
		deletionEpoch = oldCS.InformationControl.DeletionRevision
	}
	var hasAcc bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='access_header')").Scan(&hasAcc); err != nil {
		return stats, err
	}
	if hasAcc {
		var accSys string
		var accRev, accDel uint64
		if err := tx.QueryRowContext(ctx, "SELECT system, revision, deletion_epoch FROM access_header WHERE singleton=1").Scan(&accSys, &accRev, &accDel); err == nil {
			trimmedAcc := strings.TrimSpace(accSys)
			if systemID != "" && trimmedAcc != "" && systemID != trimmedAcc {
				return stats, errors.New("源资料库权威控制头与访问控制头体系身份冲突，拒绝转换")
			}
			if systemID == "" {
				systemID = trimmedAcc
			}
			if accDel > deletionEpoch {
				deletionEpoch = accDel
			}
			controlRev = accRev
		}
	}
	if systemID == "" {
		return stats, errors.New("源资料库缺少权威控制体系身份记录，拒绝按新体系转换")
	}
	stats.systemID = systemID
	if oldCS.Revision > controlRev {
		controlRev = oldCS.Revision
	}
	controlRev++

	// Step 1: Migrate forget_operations + authority_items(kind='operations') losslessly in O(1) bounded memory!
	contForgets, updatedDelEpoch, err := migrateV1ForgetOperationsTx(ctx, tx, systemID, instID, deletionEpoch)
	if err != nil {
		return stats, err
	}
	stats.continuedForgets = contForgets
	deletionEpoch = updatedDelEpoch

	// Step 2: Add source_epoch to organizations & dependencies and run 3-step provenance & qualifies verification!
	hasOrgEpoch, err := hasColumnTx(ctx, tx, "organizations", "source_epoch")
	if err != nil {
		return stats, err
	}
	if !hasOrgEpoch {
		if _, err := tx.ExecContext(ctx, "ALTER TABLE organizations ADD COLUMN source_epoch INTEGER NOT NULL DEFAULT 0"); err != nil {
			return stats, err
		}
	}
	hasDepEpoch, err := hasColumnTx(ctx, tx, "dependencies", "source_epoch")
	if err != nil {
		return stats, err
	}
	if !hasDepEpoch {
		if _, err := tx.ExecContext(ctx, "ALTER TABLE dependencies ADD COLUMN source_epoch INTEGER NOT NULL DEFAULT 0"); err != nil {
			return stats, err
		}
	}

	preserved, retired, err := migrateV1OrganizationEpochsTx(ctx, tx, systemID)
	if err != nil {
		return stats, err
	}
	stats.preservedOrgs = preserved
	stats.retiredOrgs = retired

	// Step 3: Enqueue reclaim_jobs for payloads owned ONLY by retired owner_drafts or control_records!
	for _, retiredPayloadTbl := range []string{"owner_drafts", "control_records"} {
		var tblExists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)", retiredPayloadTbl).Scan(&tblExists); err != nil {
			return stats, err
		}
		if tblExists {
			q := fmt.Sprintf(`INSERT OR IGNORE INTO reclaim_jobs(payload,reason)
 SELECT DISTINCT payload,'migration_retired' FROM %s r
 WHERE NOT EXISTS(SELECT 1 FROM assets a WHERE a.payload=r.payload)
   AND NOT EXISTS(SELECT 1 FROM asset_originals o WHERE o.payload=r.payload)`, retiredPayloadTbl)
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return stats, err
			}
		}
	}

	// Step 4: Drop all 15 retired non-TEMP tables and retired indexes!
	for _, dropStmt := range []string{
		"DROP INDEX IF EXISTS control_payload",
		"DROP INDEX IF EXISTS authority_state",
		"DROP INDEX IF EXISTS owner_draft_target",
		"DROP INDEX IF EXISTS owner_draft_payload",
		"DROP INDEX IF EXISTS owner_grant_draft",
		"DROP INDEX IF EXISTS owner_grant_expiry",
		"DROP INDEX IF EXISTS owner_invitation_draft",
		"DROP INDEX IF EXISTS owner_invitation_expiry",
		"DROP INDEX IF EXISTS owner_event_age",
		"DROP INDEX IF EXISTS owner_operation_state",
		"DROP TABLE IF EXISTS owner_draft_requests",
		"DROP TABLE IF EXISTS owner_draft_invitations",
		"DROP TABLE IF EXISTS owner_draft_delegations",
		"DROP TABLE IF EXISTS owner_draft_grants",
		"DROP TABLE IF EXISTS owner_drafts",
		"DROP TABLE IF EXISTS owner_event_access",
		"DROP TABLE IF EXISTS owner_event_relation_changes",
		"DROP TABLE IF EXISTS owner_events",
		"DROP TABLE IF EXISTS owner_operation_times",
		"DROP TABLE IF EXISTS access_principals",
		"DROP TABLE IF EXISTS authority_items",
		"DROP TABLE IF EXISTS control_records",
		"DROP TABLE IF EXISTS upgrade_sessions",
		"DROP TABLE IF EXISTS upgrade_progress",
		"DROP TABLE IF EXISTS precomputed_vectors",
	} {
		if _, err := tx.ExecContext(ctx, dropStmt); err != nil {
			return stats, err
		}
	}
	var hasSeq bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='sqlite_sequence')").Scan(&hasSeq); err == nil && hasSeq {
		_, _ = tx.ExecContext(ctx, "DELETE FROM sqlite_sequence WHERE name='owner_events'")
	}

	// Step 5: Rebuild access_header with 5-column v2 schema (singleton, system, revision, deletion_epoch, stopping).
	if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS access_header;
 CREATE TABLE access_header(
  singleton INTEGER PRIMARY KEY CHECK(singleton=1),
  system TEXT NOT NULL,
  revision INTEGER NOT NULL,
  deletion_epoch INTEGER NOT NULL,
  stopping INTEGER NOT NULL DEFAULT 0
 );
 INSERT INTO access_header VALUES(1,?,?,?,0);`, systemID, controlRev, deletionEpoch); err != nil {
		return stats, err
	}

	// Step 6: Update authority_header, store_meta, vector-space/derived alignment, store_compat, and storage_migration!
	activeComp := initial.ActiveComposition
	if activeComp == "" {
		activeComp = oldCS.ActiveComposition
	}
	if activeComp == "" {
		activeComp = "migrated-v2"
	}
	activeKern := initial.ActiveKernelGeneration
	if activeKern == "" {
		activeKern = oldCS.ActiveKernelGeneration
	}
	if activeKern == "" {
		activeKern = "migrated-v2"
	}
	newCS := contract.ControlState{
		Schema:                 contract.UserControlStateSchema,
		Revision:               controlRev,
		ActiveComposition:      activeComp,
		ActiveKernelGeneration: activeKern,
		ConfirmSecret:          confirmSecret,
		InformationControl: &contract.InformationControlState{
			SystemID:         systemID,
			DeletionRevision: deletionEpoch,
		},
	}
	csBytes, err := encodePersistedControlHeader(newCS)
	if err != nil {
		return stats, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM authority_header"); err != nil {
		return stats, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO authority_header VALUES(1,?)", csBytes); err != nil {
		return stats, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM store_meta WHERE key IN ('owner_event_floor','owner_work_epoch','owner_history_seeded')"); err != nil {
		return stats, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO store_meta(key,value) VALUES('format',2) ON CONFLICT(key) DO UPDATE SET value=2"); err != nil {
		return stats, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO store_meta(key,value) VALUES('instance_id',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", instID); err != nil {
		return stats, err
	}

	if dc.StorageFormat == "" {
		dc = CurrentDataContract("", "", 0)
	}

	var oldDerivedLayout int
	var rawOldLayout string
	if lErr := tx.QueryRowContext(ctx, "SELECT value FROM store_compat WHERE key='derived_layout'").Scan(&rawOldLayout); lErr == nil && strings.TrimSpace(rawOldLayout) != "" {
		oldDerivedLayout, _ = strconv.Atoi(strings.TrimSpace(rawOldLayout))
	}

	var activeGenID, activeSpace string
	hasGen := false
	if gErr := tx.QueryRowContext(ctx, "SELECT g.id, g.space FROM derived_state d JOIN generations g ON g.id=d.generation WHERE d.singleton=1").Scan(&activeGenID, &activeSpace); gErr == nil {
		hasGen = true
	} else if !errors.Is(gErr, sql.ErrNoRows) {
		return stats, gErr
	}

	derivedMode := DerivedStateEmpty
	if hasGen {
		derivedMode = DerivedStatePopulated
		needsLayoutReset := oldDerivedLayout > 0 && oldDerivedLayout < dc.DerivedLayout
		spaceMismatch := dc.VectorSpace != "" && activeSpace != dc.VectorSpace
		if !needsLayoutReset && spaceMismatch && compatSpace != nil && compatSpace(activeSpace, dc.VectorSpace) {
			if _, err := tx.ExecContext(ctx, "UPDATE generations SET space=? WHERE id=?", dc.VectorSpace, activeGenID); err != nil {
				return stats, err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE vector_delta SET space=? WHERE space=?", dc.VectorSpace, activeSpace); err != nil {
				return stats, err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE vector_blocks SET space=? WHERE space=?", dc.VectorSpace, activeSpace); err != nil {
				return stats, err
			}
		} else if needsLayoutReset || spaceMismatch {
			newMode, rErr := resetIncompatibleDerivedInMigrationTx(ctx, tx, dc.VectorSpace)
			if rErr != nil {
				return stats, rErr
			}
			derivedMode = newMode
			stats.retiredOrgs += stats.preservedOrgs
			stats.preservedOrgs = 0
		}
	}

	if err := writeStoreCompatTx(ctx, tx, dc, derivedMode); err != nil {
		return stats, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM controlled_copies; DELETE FROM rebuild_state;"); err != nil {
		return stats, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM storage_migration"); err != nil {
		return stats, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO storage_migration(id,activated) VALUES(?,1)", targetStoreID); err != nil {
		return stats, err
	}

	// Drain retired payload/organization chunks before VACUUM so retired draft/org data is physically gone!
	if err := drainReclaimInMigrationTx(ctx, tx); err != nil {
		return stats, err
	}

	if err := tx.Commit(); err != nil {
		return stats, err
	}

	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=ON; PRAGMA wal_checkpoint(TRUNCATE); VACUUM; PRAGMA wal_checkpoint(TRUNCATE);"); err != nil {
		return stats, err
	}
	return stats, nil
}

func resetIncompatibleDerivedInMigrationTx(ctx context.Context, tx *sql.Tx, targetSpace string) (string, error) {
	for _, tbl := range []string{
		"vector_delta", "vector_members", "vector_filter_pages", "vector_blocks", "vectors",
		"organization_headers", "organization_chunks", "dependencies", "organization_contexts",
		"graph_links", "graph_explicit", "graph_units", "graph_names", "navigation_cursors",
		"organizations", "derived_reclaim", "invalidation_jobs", "derived_state", "generations",
		"organization_execution", "rebuild_state", "organization_heads", "organization_publications", "organization_current",
	} {
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)", tbl).Scan(&exists); err != nil {
			return "", err
		}
		if exists {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+tbl); err != nil {
				return "", err
			}
		}
	}
	var seqExists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='sqlite_sequence')").Scan(&seqExists); err == nil && seqExists {
		if _, err := tx.ExecContext(ctx, "DELETE FROM sqlite_sequence WHERE name IN ('generations','organizations','vector_blocks')"); err != nil {
			return "", err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE store_meta SET value=0 WHERE key='pub_seq'"); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM staging_owners WHERE kind<>'payload'; DELETE FROM reclaim_estimates WHERE kind<>'payload';"); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO semantic_jobs(asset,revision,reason) SELECT id,revision,'space_rebuild' FROM live_assets WHERE deleted=0"); err != nil {
		return "", err
	}
	if strings.TrimSpace(targetSpace) == "" {
		return DerivedStateEmpty, nil
	}
	newGenID, err := newID()
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO generations(id,space,state) VALUES(?,?,'active')", newGenID, targetSpace); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO derived_state(singleton,generation,epoch) VALUES(1,?,1)", newGenID); err != nil {
		return "", err
	}
	return DerivedStatePopulated, nil
}

func hasColumnTx(ctx context.Context, tx *sql.Tx, table, col string) (bool, error) {
	rows, err := tx.QueryContext(ctx, "PRAGMA table_info("+table+")")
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

const (
	legacySupersedeForgetMessage        = "遗忘目标已变化或不可用，本次遗忘未执行；请刷新后重新确认。"
	legacyInvalidPrincipalForgetMessage = "旧版遗忘批准主体未核实或权限已变更，本次遗忘未执行；请重新发起遗忘并在终端确认。"
)

type legacyPrincipalItem struct {
	ID          string                `json:"id"`
	Revision    uint64                `json:"revision"`
	Permissions []contract.Permission `json:"permissions"`
	RawJSON     json.RawMessage       `json:"-"`
}

func (p legacyPrincipalItem) hasManagePermission() bool {
	for _, perm := range p.Permissions {
		if perm == contract.ManagePermission {
			return true
		}
	}
	return false
}

func parseLegacyPrincipalRow(rowID string, raw []byte) (legacyPrincipalItem, error) {
	var out legacyPrincipalItem
	if len(bytes.TrimSpace(raw)) == 0 {
		return out, fmt.Errorf("旧版授权主体记录 %q 内容为空", rowID)
	}
	if _, err := canonicalAuditJSONSHA256(raw); err != nil {
		return out, fmt.Errorf("解析旧版授权主体记录 %q JSON 失败: %w", rowID, err)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("解码旧版授权主体记录 %q 结构失败: %w", rowID, err)
	}
	effID := strings.TrimSpace(rowID)
	bodyID := strings.TrimSpace(out.ID)
	if effID == "" {
		effID = bodyID
	} else if bodyID != "" && bodyID != effID {
		return out, fmt.Errorf("旧版授权主体行标识 %q 与记录内标识 %q 不一致", effID, bodyID)
	}
	if effID == "" {
		return out, errors.New("旧版授权主体记录缺少标识")
	}
	out.ID = effID
	out.RawJSON = append(json.RawMessage(nil), raw...)
	return out, nil
}

type legacyAuthorityOpItem struct {
	Approver         string          `json:"approver"`
	ApproverRevision uint64          `json:"approver_revision"`
	Error            string          `json:"error"`
	RawJSON          json.RawMessage `json:"-"`
}

func canonicalAuditJSONSHA256(raw []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return "", err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return "", errors.New("旧版权威操作审计 JSON 含多余内容")
	}
	canon, err := json.Marshal(val)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:]), nil
}

func ensureMatchingForgetTargets(opID string, a, b []contract.AssetVersion) error {
	if len(a) != len(b) {
		return fmt.Errorf("旧版遗忘操作 %s 目标集合不一致（%d vs %d）", opID, len(a), len(b))
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].Revision != b[i].Revision {
			return fmt.Errorf("旧版遗忘操作 %s 目标资产或修订不一致（%s@%d vs %s@%d）", opID, a[i].ID, a[i].Revision, b[i].ID, b[i].Revision)
		}
	}
	return nil
}

func validateUnderlyingForgetTables(ctx context.Context, q queryer) error {
	var badID, badState string
	err := q.QueryRowContext(ctx, `SELECT id, state FROM forget_operations
 WHERE state NOT IN ('staging','proposed','cleaning','complete','declined') LIMIT 1`).Scan(&badID, &badState)
	if err == nil {
		return fmt.Errorf("旧版底层遗忘操作 %s 状态 %q 无法识别", badID, badState)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	err = q.QueryRowContext(ctx, `SELECT f.id FROM forget_operations f
 JOIN forget_targets t ON t.operation=f.id
 WHERE f.state<>'staging' AND (trim(t.asset)='' OR t.revision<=0) LIMIT 1`).Scan(&badID)
	if err == nil {
		return fmt.Errorf("旧版底层遗忘操作 %s 包含无效目标资产或零修订", badID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	var cnt, declared int
	err = q.QueryRowContext(ctx, `SELECT f.id, f.targets,
 (SELECT count(*) FROM forget_targets t WHERE t.operation=f.id)
 FROM forget_operations f
 WHERE f.state<>'staging' AND (
  f.targets <= 0 OR
  f.targets > ? OR
  f.targets <> (SELECT count(*) FROM forget_targets t WHERE t.operation=f.id)
 ) LIMIT 1`, contract.MaxForgetTargets).Scan(&badID, &declared, &cnt)
	if err == nil {
		return fmt.Errorf("旧版底层遗忘操作 %s 目标集合缺失或数量失配（声明 %d，实际 %d）", badID, declared, cnt)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return nil
}

func loadUnderlyingForgetOperation(ctx context.Context, q queryer, hasForgetTbls bool, opID string) (string, []contract.AssetVersion, error) {
	if !hasForgetTbls {
		return "", nil, nil
	}
	var state string
	err := q.QueryRowContext(ctx, "SELECT state FROM forget_operations WHERE id=?", opID).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	state = strings.TrimSpace(state)
	if state == "staging" {
		return "staging", nil, nil
	}
	rows, err := q.QueryContext(ctx, "SELECT asset, revision FROM forget_targets WHERE operation=? ORDER BY asset ASC", opID)
	if err != nil {
		return "", nil, err
	}
	var raw []contract.AssetVersion
	for rows.Next() {
		var tv contract.AssetVersion
		if sErr := rows.Scan(&tv.ID, &tv.Revision); sErr != nil {
			rows.Close()
			return "", nil, sErr
		}
		raw = append(raw, tv)
	}
	if rErr := rows.Err(); rErr != nil {
		rows.Close()
		return "", nil, rErr
	}
	rows.Close()
	canon, cErr := canonicalForgetTargets(raw)
	if cErr != nil {
		return "", nil, fmt.Errorf("旧版底层遗忘操作 %s 目标契约无效: %w", opID, cErr)
	}
	return state, canon, nil
}

func verifyLegacyPrincipalApprovalOnQueryer(
	ctx context.Context,
	q queryer,
	checkAuthItems bool,
	hasAccPrincipals bool,
	stagedCtrlOK bool,
	hasStagedCtrlPrincipals bool,
	approver string,
	approverRev uint64,
) (bool, error) {
	approver = strings.TrimSpace(approver)
	if approver == "" || approverRev == 0 {
		return false, nil
	}
	verifiedAny := false
	if hasStagedCtrlPrincipals {
		if !stagedCtrlOK {
			return false, nil
		}
		verifiedAny = true
	}
	if checkAuthItems {
		var hasAuthPrRows bool
		if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM authority_items WHERE kind='principals')").Scan(&hasAuthPrRows); err != nil {
			return false, err
		}
		if hasAuthPrRows {
			var raw []byte
			err := q.QueryRowContext(ctx, "SELECT data FROM authority_items WHERE kind='principals' AND id=?", approver).Scan(&raw)
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			pr, pErr := parseLegacyPrincipalRow(approver, raw)
			if pErr != nil {
				return false, pErr
			}
			if pr.Revision != approverRev || !pr.hasManagePermission() {
				return false, nil
			}
			verifiedAny = true
		}
	}
	if hasAccPrincipals {
		var hasAccRows bool
		if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM access_principals)").Scan(&hasAccRows); err != nil {
			return false, err
		}
		if hasAccRows {
			var rev uint64
			var perms int
			err := q.QueryRowContext(ctx, "SELECT revision, permissions FROM access_principals WHERE id=?", approver).Scan(&rev, &perms)
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			if rev != approverRev || (perms&4) == 0 {
				return false, nil
			}
			verifiedAny = true
		}
	}
	return verifiedAny, nil
}

type legacyApprovedOutcome int

const (
	legacyApprovedContinueExistingBarrier legacyApprovedOutcome = iota + 1
	legacyApprovedCommitFreshBarrier
	legacyApprovedSupersededScopeChanged
	legacyApprovedInvalidPrincipal
)

func evaluateLegacyApprovedForget(
	ctx context.Context,
	q queryer,
	hasForgetTbls bool,
	principalCheck func(string, uint64) (bool, error),
	alreadyErasing func(string) (bool, error),
	opID, approver string,
	approverRev uint64,
	targets []contract.AssetVersion,
) (legacyApprovedOutcome, error) {
	uState, uTargets, err := loadUnderlyingForgetOperation(ctx, q, hasForgetTbls, opID)
	if err != nil {
		return 0, err
	}
	switch uState {
	case "declined":
		return 0, fmt.Errorf("旧版遗忘操作 %s 权威状态 approved 与底层状态 declined 冲突", opID)
	case "cleaning", "complete":
		if err := ensureMatchingForgetTargets(opID, uTargets, targets); err != nil {
			return 0, err
		}
		return legacyApprovedContinueExistingBarrier, nil
	}

	for _, tv := range targets {
		erasing, eErr := alreadyErasing(tv.ID)
		if eErr != nil {
			return 0, eErr
		}
		if erasing {
			return legacyApprovedSupersededScopeChanged, nil
		}
		var liveRev uint64
		var deleted int
		aErr := q.QueryRowContext(ctx, "SELECT revision, deleted FROM assets WHERE id=?", tv.ID).Scan(&liveRev, &deleted)
		if errors.Is(aErr, sql.ErrNoRows) {
			return legacyApprovedSupersededScopeChanged, nil
		}
		if aErr != nil {
			return 0, aErr
		}
		if deleted != 0 || liveRev != tv.Revision {
			return legacyApprovedSupersededScopeChanged, nil
		}
	}

	ok, err := principalCheck(approver, approverRev)
	if err != nil {
		return 0, err
	}
	if !ok {
		return legacyApprovedInvalidPrincipal, nil
	}
	return legacyApprovedCommitFreshBarrier, nil
}

type parsedLegacyAuthorityOperation struct {
	id              string
	effState        string
	approver        string
	approverRev     uint64
	errStr          string
	auditSHA        string
	targets         []contract.AssetVersion
	isForget        bool
	isApprovedErase bool
	isRetainedAudit bool
}

func decodeRequiredNonEmptyJSONString(opCtx, field string, raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", fmt.Errorf("旧版权威操作 %s %s 字段为 null", opCtx, field)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("解码旧版权威操作 %s %s 字段失败: %w", opCtx, field, err)
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("旧版权威操作 %s %s 字段显式为空", opCtx, field)
	}
	return s, nil
}

func decodeExplicitForgetTargetList(opID, field string, raw json.RawMessage) ([]contract.AssetVersion, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, fmt.Errorf("旧版遗忘操作 %s %s 显式为 null", opID, field)
	}
	if trimmed[0] != '[' {
		return nil, fmt.Errorf("旧版遗忘操作 %s %s 不是数组", opID, field)
	}
	var list []contract.AssetVersion
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("解码旧版遗忘操作 %s %s 失败: %w", opID, field, err)
	}
	canon, err := canonicalForgetTargets(list)
	if err != nil {
		return nil, fmt.Errorf("旧版遗忘操作 %s %s 无效: %w", opID, field, err)
	}
	return canon, nil
}

func parseLegacyAuthorityOperationRow(fromSplitRow bool, rowID, rowState string, raw []byte) (parsedLegacyAuthorityOperation, error) {
	var out parsedLegacyAuthorityOperation
	if len(bytes.TrimSpace(raw)) == 0 {
		return out, fmt.Errorf("旧版权威操作记录 %q 内容为空", rowID)
	}
	auditSHA, err := canonicalAuditJSONSHA256(raw)
	if err != nil {
		return out, fmt.Errorf("解析旧版权威操作记录 %q JSON 失败: %w", rowID, err)
	}
	var rootFields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rootFields); err != nil || rootFields == nil {
		return out, fmt.Errorf("旧版权威操作记录 %q 不是合法 JSON 对象", rowID)
	}
	var op legacyAuthorityOpItem
	if err := json.Unmarshal(raw, &op); err != nil {
		return out, fmt.Errorf("解码旧版权威操作记录 %q 结构失败: %w", rowID, err)
	}

	var reqFields map[string]json.RawMessage
	if rawReq, hasReqObj := rootFields["request"]; hasReqObj {
		trimmedReq := bytes.TrimSpace(rawReq)
		if len(trimmedReq) == 0 || bytes.Equal(trimmedReq, []byte("null")) || trimmedReq[0] != '{' {
			return out, fmt.Errorf("旧版权威操作记录 %q request 字段不是合法对象", rowID)
		}
		if err := json.Unmarshal(rawReq, &reqFields); err != nil || reqFields == nil {
			return out, fmt.Errorf("解码旧版权威操作记录 %q request 对象失败: %w", rowID, err)
		}
	}

	var topID, reqID string
	var hasTopID, hasReqID bool
	if rawTopID, ok := rootFields["id"]; ok {
		topID, err = decodeRequiredNonEmptyJSONString(rowID, "id", rawTopID)
		if err != nil {
			return out, err
		}
		hasTopID = true
	}
	if reqFields != nil {
		if rawReqID, ok := reqFields["id"]; ok {
			reqID, err = decodeRequiredNonEmptyJSONString(rowID, "request.id", rawReqID)
			if err != nil {
				return out, err
			}
			hasReqID = true
		}
	}
	if hasTopID && hasReqID && topID != reqID {
		return out, fmt.Errorf("旧版权威操作顶层 id %q 与 request.id %q 不一致", topID, reqID)
	}
	bodyID := reqID
	if !hasReqID {
		bodyID = topID
	}

	var effID string
	if fromSplitRow {
		rID := strings.TrimSpace(rowID)
		if rID == "" {
			return out, errors.New("旧版权威拆表操作行标识为空")
		}
		if bodyID != "" && bodyID != rID {
			return out, fmt.Errorf("旧版权威操作行标识 %q 与记录内标识 %q 不一致", rID, bodyID)
		}
		effID = rID
	} else {
		if bodyID == "" {
			return out, errors.New("旧版权威操作记录缺少操作标识")
		}
		effID = bodyID
	}

	var bState string
	hasBodyStatus := false
	if rawStatus, ok := rootFields["status"]; ok {
		bState, err = decodeRequiredNonEmptyJSONString(effID, "status", rawStatus)
		if err != nil {
			return out, err
		}
		hasBodyStatus = true
	}
	var effState string
	if fromSplitRow {
		rState := strings.TrimSpace(rowState)
		if rState == "" {
			return out, fmt.Errorf("旧版权威拆表操作 %s 行状态为空", effID)
		}
		if hasBodyStatus && bState != rState {
			return out, fmt.Errorf("旧版权威操作 %s 行状态 %q 与记录内状态 %q 不一致", effID, rState, bState)
		}
		effState = rState
	} else {
		if !hasBodyStatus {
			return out, fmt.Errorf("旧版权威操作 %s 缺少 status 字段", effID)
		}
		effState = bState
	}

	out.id = effID
	out.effState = effState
	out.approver = strings.TrimSpace(op.Approver)
	out.approverRev = op.ApproverRevision
	out.auditSHA = auditSHA
	out.errStr = op.Error

	kind := ""
	if reqFields != nil {
		if rawKind, ok := reqFields["operation"]; ok {
			kind, err = decodeRequiredNonEmptyJSONString(effID, "request.operation", rawKind)
			if err != nil {
				return out, err
			}
		}
	}
	if kind == "permissions" {
		if reqFields != nil {
			if rawRT, ok := reqFields["targets"]; ok && !bytes.Equal(bytes.TrimSpace(rawRT), []byte("null")) {
				var rt []contract.AssetVersion
				if json.Unmarshal(rawRT, &rt) != nil || len(rt) > 0 {
					return out, fmt.Errorf("旧版权限操作 %s 包含无效 request.targets", effID)
				}
			}
		}
		if rawTT, ok := rootFields["targets"]; ok && !bytes.Equal(bytes.TrimSpace(rawTT), []byte("null")) {
			var tt []contract.AssetVersion
			if json.Unmarshal(rawTT, &tt) != nil || len(tt) > 0 {
				return out, fmt.Errorf("旧版权限操作 %s 包含无效 targets", effID)
			}
		}
		return out, nil
	}
	if kind != "" && kind != "forget" {
		return out, fmt.Errorf("旧版权威操作 %s 类型 %q 无法识别", effID, kind)
	}

	var rawReqTargets json.RawMessage
	hasReqTargets := false
	if reqFields != nil {
		rawReqTargets, hasReqTargets = reqFields["targets"]
	}
	rawTopTargets, hasTopTargets := rootFields["targets"]

	var canonTargets []contract.AssetVersion
	switch {
	case !hasReqTargets && !hasTopTargets:
		return out, fmt.Errorf("旧版遗忘操作 %s 缺少目标范围声明", effID)
	case hasReqTargets && !hasTopTargets:
		canonTargets, err = decodeExplicitForgetTargetList(effID, "request.targets", rawReqTargets)
		if err != nil {
			return out, err
		}
	case !hasReqTargets && hasTopTargets:
		canonTargets, err = decodeExplicitForgetTargetList(effID, "targets", rawTopTargets)
		if err != nil {
			return out, err
		}
	default: // hasReqTargets && hasTopTargets
		reqCanon, rErr := decodeExplicitForgetTargetList(effID, "request.targets", rawReqTargets)
		if rErr != nil {
			return out, rErr
		}
		topCanon, tErr := decodeExplicitForgetTargetList(effID, "targets", rawTopTargets)
		if tErr != nil {
			return out, tErr
		}
		if err := ensureMatchingForgetTargets(effID, reqCanon, topCanon); err != nil {
			return out, err
		}
		canonTargets = reqCanon
	}
	out.isForget = true
	out.targets = canonTargets

	switch effState {
	case "awaiting_approval", "proposed", "staging":
		// Unapproved draft proposal: valid in v1, not yet an active/terminal decision.
	case "approved":
		// Pre-barrier approval: must verify underlying commit fact or live revision + principal before erasing.
		out.isRetainedAudit = true
	case "stopping", "cleaning", "completed":
		out.isApprovedErase = true
		out.isRetainedAudit = true
	case "declined", "superseded":
		out.isRetainedAudit = true
	default:
		return out, fmt.Errorf("旧版遗忘操作 %s 状态 %q 无法识别", effID, effState)
	}
	return out, nil
}

func streamLegacyControlRecordAuthority(
	ctx context.Context,
	conn *sql.Conn,
	scratchDir string,
	budget *resourcebudget.Budget,
	onHeader func(contract.ControlState),
	onOperation func(legacyAuthorityOpItem) error,
) (bool, error) {
	return streamLegacyControlRecordAuthorityWithPrincipals(ctx, conn, scratchDir, budget, onHeader, nil, onOperation)
}

func streamLegacyControlRecordAuthorityWithPrincipals(
	ctx context.Context,
	conn *sql.Conn,
	scratchDir string,
	budget *resourcebudget.Budget,
	onHeader func(contract.ControlState),
	onPrincipal func(legacyPrincipalItem) error,
	onOperation func(legacyAuthorityOpItem) error,
) (bool, error) {
	var payload, pState, pDigest string
	var pBytes int64
	err := conn.QueryRowContext(ctx, "SELECT r.payload, p.state, p.content_bytes, p.digest FROM control_records r JOIN payloads p ON p.id=r.payload WHERE r.key='authority'").Scan(&payload, &pState, &pBytes, &pDigest)
	if errors.Is(err, sql.ErrNoRows) {
		var dangling bool
		if dErr := conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM control_records WHERE key='authority')").Scan(&dangling); dErr == nil && dangling {
			return false, errors.New("旧版权威控制记录关联载荷缺失")
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if pState != "ready" && pState != "published" {
		return false, errors.New("旧版权威控制记录载荷尚未就绪")
	}
	rows, err := conn.QueryContext(ctx, "SELECT ordinal, bytes FROM content_chunks WHERE payload=? AND part=0 ORDER BY ordinal", payload)
	if err != nil {
		return false, err
	}
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		defer rows.Close()
		h := sha256.New()
		var seenBytes int64
		nextOrd := 0
		for rows.Next() {
			var ord int
			var chunk []byte
			if sErr := rows.Scan(&ord, &chunk); sErr != nil {
				_ = pw.CloseWithError(sErr)
				return
			}
			if ord != nextOrd {
				_ = pw.CloseWithError(errors.New("旧版权威控制记录分块序号不连续"))
				return
			}
			nextOrd++
			seenBytes += int64(len(chunk))
			_, _ = h.Write(chunk)
			if _, wErr := pw.Write(chunk); wErr != nil {
				return
			}
		}
		if rErr := rows.Err(); rErr != nil {
			_ = pw.CloseWithError(rErr)
			return
		}
		if seenBytes != pBytes || (len(strings.TrimSpace(pDigest)) == 64 && !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), strings.TrimSpace(pDigest))) {
			_ = pw.CloseWithError(errors.New("旧版权威控制记录分块缺失或摘要不一致"))
			return
		}
	}()
	doc, err := streamjson.Parse(ctx, scratchDir, pr, budget, 256*resourcebudget.MiB)
	_ = pr.Close()
	if err != nil {
		return false, err
	}
	defer doc.Close()

	root := doc.Root()
	var h contract.ControlState
	for _, p := range []struct {
		k string
		v any
	}{{"schema", &h.Schema}, {"revision", &h.Revision}, {"active_composition", &h.ActiveComposition}, {"active_kernel_generation", &h.ActiveKernelGeneration}} {
		if e := nodeDecode(root, p.k, p.v); e != nil {
			return false, e
		}
	}
	info, hasInfo, infoErr := root.Field("information_control")
	if infoErr != nil {
		return false, infoErr
	}
	if hasInfo {
		if info.Kind != '{' {
			return false, errors.New("旧版权威控制记录 information_control 字段类型无效")
		}
		h.InformationControl = &contract.InformationControlState{}
		if e := nodeDecode(info, "system_id", &h.InformationControl.SystemID); e != nil {
			return false, e
		}
		if e := nodeDecode(info, "owner_id", &h.InformationControl.OwnerID); e != nil {
			return false, e
		}
		if e := nodeDecode(info, "deletion_revision", &h.InformationControl.DeletionRevision); e != nil {
			return false, e
		}
		if onPrincipal != nil {
			if vErr := visitArray(info, "principals", func(v streamjson.Node) error {
				var raw json.RawMessage
				if dErr := v.DecodeSmall(&raw, 256*1024); dErr != nil {
					return dErr
				}
				parsedPr, pErr := parseLegacyPrincipalRow("", raw)
				if pErr != nil {
					return pErr
				}
				return onPrincipal(parsedPr)
			}); vErr != nil {
				return false, vErr
			}
		}
		if onOperation != nil {
			if vErr := visitArray(info, "operations", func(v streamjson.Node) error {
				var raw json.RawMessage
				if dErr := v.DecodeSmall(&raw, 256*1024); dErr != nil {
					return dErr
				}
				if _, pErr := parseLegacyAuthorityOperationRow(false, "", "", raw); pErr != nil {
					return pErr
				}
				var op legacyAuthorityOpItem
				if uErr := json.Unmarshal(raw, &op); uErr != nil {
					return uErr
				}
				op.RawJSON = raw
				return onOperation(op)
			}); vErr != nil {
				return false, vErr
			}
		}
	}
	if onHeader != nil {
		onHeader(h)
	}
	return true, nil
}

func readLegacyControlRecordSystemIDLocked(ctx context.Context, lockedRoot, dbPath string) (string, error) {
	_, conn, cleanup, err := openReadOnlySQLiteNoMutate(ctx, dbPath)
	if err != nil {
		return "", err
	}
	defer cleanup()
	var sDir string
	if lockedRoot != "" {
		sDir, err = acquireRegisteredMigrationScratchLocked(lockedRoot)
		if err != nil {
			return "", err
		}
		defer func() { _ = sweepRegisteredMigrationScratchLocked(lockedRoot) }()
	} else {
		sDir, err = os.MkdirTemp("", "ownward-mig-ctrl-*")
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(sDir)
	}
	b, err := resourcebudget.New(8*resourcebudget.MiB, 2*resourcebudget.MiB)
	if err != nil {
		return "", err
	}
	var sysID string
	found, err := streamLegacyControlRecordAuthority(ctx, conn, sDir, b, func(cs contract.ControlState) {
		if cs.InformationControl != nil {
			sysID = strings.TrimSpace(cs.InformationControl.SystemID)
		}
	}, nil)
	if err != nil || !found {
		return "", err
	}
	return sysID, nil
}

func ensureLegacyAuthorityHeader(ctx context.Context, conn *sql.Conn, scratchDir string, budget *resourcebudget.Budget) error {
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS authority_header(singleton INTEGER PRIMARY KEY CHECK(singleton=1), data BLOB NOT NULL);`); err != nil {
		return err
	}
	var exists bool
	if err := conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM authority_header WHERE singleton=1)").Scan(&exists); err != nil || exists {
		return err
	}
	var hasCtrlRec bool
	if err := conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='control_records')").Scan(&hasCtrlRec); err != nil || !hasCtrlRec {
		return err
	}
	var parsedHeader contract.ControlState
	initedItemsTable := false
	ensureItemsCleared := func() error {
		if initedItemsTable {
			return nil
		}
		if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS authority_items(kind TEXT NOT NULL,id TEXT NOT NULL,sequence INTEGER NOT NULL,state TEXT NOT NULL,data BLOB NOT NULL,PRIMARY KEY(kind,id)) WITHOUT ROWID;`); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "DELETE FROM authority_items WHERE kind IN ('principals','operations')"); err != nil {
			return err
		}
		initedItemsTable = true
		return nil
	}
	prSeq := 0
	opSeq := 0
	found, err := streamLegacyControlRecordAuthorityWithPrincipals(ctx, conn, scratchDir, budget, func(cs contract.ControlState) {
		parsedHeader = cs
	}, func(pr legacyPrincipalItem) error {
		if err := ensureItemsCleared(); err != nil {
			return err
		}
		prSeq++
		_, iErr := conn.ExecContext(ctx, "INSERT OR REPLACE INTO authority_items VALUES('principals',?,?,'',?)", pr.ID, prSeq, []byte(pr.RawJSON))
		return iErr
	}, func(op legacyAuthorityOpItem) error {
		if err := ensureItemsCleared(); err != nil {
			return err
		}
		if len(op.RawJSON) == 0 || !json.Valid(op.RawJSON) {
			return errors.New("旧版权威控制操作原始审计记录无效")
		}
		parsedOp, pErr := parseLegacyAuthorityOperationRow(false, "", "", op.RawJSON)
		if pErr != nil {
			return pErr
		}
		opSeq++
		_, iErr := conn.ExecContext(ctx, "INSERT OR REPLACE INTO authority_items VALUES('operations',?,?,?,?)", parsedOp.id, opSeq, parsedOp.effState, []byte(op.RawJSON))
		return iErr
	})
	if err != nil || !found {
		return err
	}
	if parsedHeader.InformationControl != nil && !initedItemsTable {
		if err := ensureItemsCleared(); err != nil {
			return err
		}
	}
	data, err := encodePersistedControlHeader(parsedHeader)
	if err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, "INSERT INTO authority_header VALUES(1,?)", data)
	return err
}

// migrateV1ForgetOperationsTx losslessly migrates legacy forget_operations and
// authority_items(kind='operations') into v2 forget_operations & forget_targets
// using disk-backed SQLite TEMP staging tables (`PRAGMA temp_store=FILE`) and
// 64-operation keyset pagination, keeping Go heap strictly O(1) regardless of
// historical operation count or raw audit payload volume.
func migrateV1ForgetOperationsTx(ctx context.Context, tx *sql.Tx, systemID, instID string, delEpoch uint64) (int, uint64, error) {
	if err := validateUnderlyingForgetTables(ctx, tx); err != nil {
		return 0, delEpoch, err
	}

	if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS temp.mig_pending_approved;
 DROP TABLE IF EXISTS temp.mig_erasing_assets;
 DROP TABLE IF EXISTS temp.mig_forget_targets;
 DROP TABLE IF EXISTS temp.mig_forget_ops;
 CREATE TEMP TABLE mig_forget_ops(
  id TEXT PRIMARY KEY,
  principal TEXT NOT NULL,
  digest TEXT NOT NULL,
  state TEXT NOT NULL,
  status TEXT NOT NULL,
  targets INTEGER NOT NULL,
  terms INTEGER NOT NULL,
  err_str TEXT NOT NULL,
  has_audit INTEGER NOT NULL DEFAULT 0,
  del_epoch INTEGER NOT NULL DEFAULT 0
 ) WITHOUT ROWID;
 CREATE TEMP TABLE mig_forget_targets(
  operation TEXT NOT NULL,
  asset TEXT NOT NULL,
  revision INTEGER NOT NULL,
  PRIMARY KEY(operation, asset)
 ) WITHOUT ROWID;
 CREATE TEMP TABLE mig_erasing_assets(
  asset TEXT PRIMARY KEY
 ) WITHOUT ROWID;
 CREATE TEMP TABLE mig_pending_approved(
  seq INTEGER PRIMARY KEY,
  id TEXT NOT NULL UNIQUE,
  approver TEXT NOT NULL,
  approver_rev INTEGER NOT NULL,
  err_str TEXT NOT NULL,
  targets_json BLOB NOT NULL
 );`); err != nil {
		return 0, delEpoch, err
	}
	defer func() {
		_, _ = tx.ExecContext(ctx, "DROP TABLE IF EXISTS temp.mig_pending_approved; DROP TABLE IF EXISTS temp.mig_erasing_assets; DROP TABLE IF EXISTS temp.mig_forget_targets; DROP TABLE IF EXISTS temp.mig_forget_ops;")
	}()

	if _, err := tx.ExecContext(ctx, `INSERT INTO temp.mig_forget_ops(id, principal, digest, state, status, targets, terms, err_str, has_audit, del_epoch)
 SELECT id, principal, digest, state, '', targets, terms, '', 0, 0 FROM forget_operations`); err != nil {
		return 0, delEpoch, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO temp.mig_forget_targets(operation, asset, revision)
 SELECT t.operation, trim(t.asset), t.revision
 FROM forget_targets t JOIN forget_operations f ON f.id=t.operation
 WHERE f.state<>'staging'`); err != nil {
		return 0, delEpoch, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO temp.mig_erasing_assets(asset)
 SELECT t.asset FROM temp.mig_forget_targets t JOIN temp.mig_forget_ops f ON f.id=t.operation
 WHERE f.state IN ('cleaning','complete')`); err != nil {
		return 0, delEpoch, err
	}

	var hasAuthItems, hasAccPrincipals, hasInvJobs bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='authority_items')").Scan(&hasAuthItems); err != nil {
		return 0, delEpoch, err
	}
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='access_principals')").Scan(&hasAccPrincipals); err != nil {
		return 0, delEpoch, err
	}
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='invalidation_jobs')").Scan(&hasInvJobs); err != nil {
		return 0, delEpoch, err
	}

	replaceStagedTargets := func(opID string, targets []contract.AssetVersion) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM temp.mig_forget_targets WHERE operation=?", opID); err != nil {
			return err
		}
		for _, tv := range targets {
			if _, err := tx.ExecContext(ctx, "INSERT INTO temp.mig_forget_targets(operation, asset, revision) VALUES(?, ?, ?)", opID, tv.ID, tv.Revision); err != nil {
				return err
			}
		}
		return nil
	}
	addErasingTargets := func(targets []contract.AssetVersion) error {
		for _, tv := range targets {
			if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO temp.mig_erasing_assets(asset) VALUES(?)", tv.ID); err != nil {
				return err
			}
		}
		return nil
	}

	hasPendingApproved := false
	if hasAuthItems {
		type stagedAuthOp struct {
			seq         int64
			id          string
			effState    string
			approver    string
			approverRev uint64
			errStr      string
			targets     []contract.AssetVersion
		}
		const authPage = 64
		var lastSeq int64 = -1
		for {
			if err := ctx.Err(); err != nil {
				return 0, delEpoch, err
			}
			aRows, aErr := tx.QueryContext(ctx, `SELECT sequence, id, state, data FROM authority_items
 WHERE kind='operations' AND sequence > ? ORDER BY sequence ASC LIMIT ?`, lastSeq, authPage)
			if aErr != nil {
				return 0, delEpoch, aErr
			}
			var page []stagedAuthOp
			fetched := 0
			for aRows.Next() {
				var seq int64
				var id, st string
				var data []byte
				if sErr := aRows.Scan(&seq, &id, &st, &data); sErr != nil {
					aRows.Close()
					return 0, delEpoch, sErr
				}
				lastSeq = seq
				fetched++
				parsedOp, pErr := parseLegacyAuthorityOperationRow(true, id, st, data)
				if pErr != nil {
					aRows.Close()
					return 0, delEpoch, pErr
				}
				if !parsedOp.isForget {
					continue
				}
				page = append(page, stagedAuthOp{
					seq:         seq,
					id:          parsedOp.id,
					effState:    parsedOp.effState,
					approver:    parsedOp.approver,
					approverRev: parsedOp.approverRev,
					errStr:      parsedOp.errStr,
					targets:     parsedOp.targets,
				})
			}
			if rErr := aRows.Err(); rErr != nil {
				aRows.Close()
				return 0, delEpoch, rErr
			}
			aRows.Close()

			for _, item := range page {
				uState, uTargets, uErr := loadUnderlyingForgetOperation(ctx, tx, true, item.id)
				if uErr != nil {
					return 0, delEpoch, uErr
				}
				if uState != "" && uState != "staging" {
					if err := ensureMatchingForgetTargets(item.id, uTargets, item.targets); err != nil {
						return 0, delEpoch, err
					}
				}

				if item.effState == "approved" {
					if uState == "declined" {
						return 0, delEpoch, fmt.Errorf("旧版遗忘操作 %s 权威状态 approved 与底层状态 declined 冲突", item.id)
					}
					tb, mErr := json.Marshal(item.targets)
					if mErr != nil {
						return 0, delEpoch, mErr
					}
					if _, err := tx.ExecContext(ctx, `INSERT INTO temp.mig_pending_approved(seq, id, approver, approver_rev, err_str, targets_json)
 VALUES(?, ?, ?, ?, ?, ?)`, item.seq, item.id, item.approver, item.approverRev, item.errStr, tb); err != nil {
						return 0, delEpoch, err
					}
					hasPendingApproved = true
					continue
				}

				var existingState string
				qErr := tx.QueryRowContext(ctx, "SELECT state FROM temp.mig_forget_ops WHERE id=?", item.id).Scan(&existingState)
				if errors.Is(qErr, sql.ErrNoRows) {
					newState, newStatus := "", ""
					switch item.effState {
					case "stopping", "cleaning":
						newState, newStatus = "cleaning", "cleaning"
					case "completed":
						// Keep as cleaning if any target row still awaits physical deletion in assets/asset_originals.
						var anyResidual bool
						for _, tv := range item.targets {
							var existsLive bool
							if e := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM assets WHERE id=?) OR EXISTS(SELECT 1 FROM asset_originals WHERE asset=?)", tv.ID, tv.ID).Scan(&existsLive); e != nil {
								return 0, delEpoch, e
							}
							if existsLive {
								anyResidual = true
								break
							}
						}
						if anyResidual {
							newState, newStatus = "cleaning", "cleaning"
						} else {
							newState, newStatus = "complete", "completed"
						}
					case "declined", "superseded":
						newState, newStatus = "declined", "declined"
					case "awaiting_approval", "proposed", "staging":
						continue
					default:
						return 0, delEpoch, fmt.Errorf("旧版遗忘操作 %s 状态 %q 无效", item.id, item.effState)
					}
					if _, err := tx.ExecContext(ctx, `INSERT INTO temp.mig_forget_ops(id, principal, digest, state, status, targets, terms, err_str, has_audit, del_epoch)
 VALUES(?, ?, '', ?, ?, ?, 0, ?, 1, 0)`, item.id, contract.LocalPrincipalV2, newState, newStatus, len(item.targets), item.errStr); err != nil {
						return 0, delEpoch, err
					}
					if err := replaceStagedTargets(item.id, item.targets); err != nil {
						return 0, delEpoch, err
					}
					if newState == "cleaning" || newState == "complete" {
						if err := addErasingTargets(item.targets); err != nil {
							return 0, delEpoch, err
						}
					}
				} else if qErr != nil {
					return 0, delEpoch, qErr
				} else {
					updState := existingState
					updStatus := ""
					switch item.effState {
					case "stopping", "cleaning":
						if existingState == "declined" {
							return 0, delEpoch, fmt.Errorf("旧版遗忘操作 %s 权威状态 %q 与底层状态 declined 冲突", item.id, item.effState)
						}
						updState, updStatus = "cleaning", "cleaning"
					case "completed":
						if existingState == "declined" {
							return 0, delEpoch, fmt.Errorf("旧版遗忘操作 %s 权威状态 completed 与底层状态 declined 冲突", item.id)
						}
						if existingState == "complete" {
							updStatus = "completed"
						} else {
							updState, updStatus = "cleaning", "cleaning"
						}
					case "declined", "superseded":
						if existingState == "cleaning" || existingState == "complete" {
							return 0, delEpoch, fmt.Errorf("旧版遗忘操作 %s 权威状态 %q 与底层状态 %q 冲突", item.id, item.effState, existingState)
						}
						updState, updStatus = "declined", "declined"
					case "awaiting_approval", "proposed", "staging":
						if existingState == "cleaning" || existingState == "complete" {
							return 0, delEpoch, fmt.Errorf("旧版遗忘操作 %s 权威状态 %q 与底层状态 %q 冲突", item.id, item.effState, existingState)
						}
						if existingState == "declined" {
							if _, err := tx.ExecContext(ctx, "UPDATE temp.mig_forget_ops SET has_audit=1 WHERE id=?", item.id); err != nil {
								return 0, delEpoch, err
							}
						}
						continue
					default:
						return 0, delEpoch, fmt.Errorf("旧版遗忘操作 %s 状态 %q 无效", item.id, item.effState)
					}
					if _, err := tx.ExecContext(ctx, `UPDATE temp.mig_forget_ops SET state=?, status=CASE WHEN ?<>'' THEN ? ELSE status END, targets=?, err_str=?, has_audit=1 WHERE id=?`,
						updState, updStatus, updStatus, len(item.targets), item.errStr, item.id); err != nil {
						return 0, delEpoch, err
					}
					if err := replaceStagedTargets(item.id, item.targets); err != nil {
						return 0, delEpoch, err
					}
					if updState == "cleaning" || updState == "complete" {
						if err := addErasingTargets(item.targets); err != nil {
							return 0, delEpoch, err
						}
					}
				}
			}
			if fetched < authPage {
				break
			}
		}
	}

	if hasPendingApproved {
		principalCheck := func(approver string, approverRev uint64) (bool, error) {
			return verifyLegacyPrincipalApprovalOnQueryer(ctx, tx, hasAuthItems, hasAccPrincipals, false, false, approver, approverRev)
		}
		alreadyErasingCheck := func(assetID string) (bool, error) {
			var erasing bool
			err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM temp.mig_erasing_assets WHERE asset=?)", assetID).Scan(&erasing)
			return erasing, err
		}

		type pendingApprovedRow struct {
			seq         int64
			id          string
			approver    string
			approverRev uint64
			errStr      string
			targets     []contract.AssetVersion
		}
		var pSeq int64 = -1
		for {
			if err := ctx.Err(); err != nil {
				return 0, delEpoch, err
			}
			pRows, pErr := tx.QueryContext(ctx, `SELECT seq, id, approver, approver_rev, err_str, targets_json
 FROM temp.mig_pending_approved WHERE seq > ? ORDER BY seq ASC LIMIT 64`, pSeq)
			if pErr != nil {
				return 0, delEpoch, pErr
			}
			var pItems []pendingApprovedRow
			for pRows.Next() {
				var it pendingApprovedRow
				var tb []byte
				if sErr := pRows.Scan(&it.seq, &it.id, &it.approver, &it.approverRev, &it.errStr, &tb); sErr != nil {
					pRows.Close()
					return 0, delEpoch, sErr
				}
				if uErr := json.Unmarshal(tb, &it.targets); uErr != nil {
					pRows.Close()
					return 0, delEpoch, uErr
				}
				pSeq = it.seq
				pItems = append(pItems, it)
			}
			if rErr := pRows.Err(); rErr != nil {
				pRows.Close()
				return 0, delEpoch, rErr
			}
			pRows.Close()
			if len(pItems) == 0 {
				break
			}

			for _, item := range pItems {
				outcome, eErr := evaluateLegacyApprovedForget(ctx, tx, true, principalCheck, alreadyErasingCheck, item.id, item.approver, item.approverRev, item.targets)
				if eErr != nil {
					return 0, delEpoch, eErr
				}
				switch outcome {
				case legacyApprovedContinueExistingBarrier:
					if _, err := tx.ExecContext(ctx, "UPDATE temp.mig_forget_ops SET state='cleaning', status='cleaning', targets=?, err_str=?, has_audit=1 WHERE id=?",
						len(item.targets), item.errStr, item.id); err != nil {
						return 0, delEpoch, err
					}
					if err := replaceStagedTargets(item.id, item.targets); err != nil {
						return 0, delEpoch, err
					}
					if err := addErasingTargets(item.targets); err != nil {
						return 0, delEpoch, err
					}
				case legacyApprovedCommitFreshBarrier:
					var opTerms int64
					var qualifiedTargets []string
					seenQual := make(map[string]bool)
					for _, tv := range item.targets {
						var docTerms int64
						if err := tx.QueryRowContext(ctx, "SELECT coalesce((SELECT d.length FROM assets a JOIN lexical_documents d ON d.payload=a.payload WHERE a.id=?),0)", tv.ID).Scan(&docTerms); err != nil {
							return 0, delEpoch, err
						}
						if docTerms > 0 {
							opTerms += docTerms
						}
						qRows, qErr := tx.QueryContext(ctx, `SELECT DISTINCT l.target
 FROM assets a JOIN explicit_links l ON l.payload=a.payload
 WHERE a.id=? AND l.qualifies=1 AND l.target<>a.id`, tv.ID)
						if qErr != nil {
							return 0, delEpoch, qErr
						}
						for qRows.Next() {
							var qt string
							if sErr := qRows.Scan(&qt); sErr != nil {
								qRows.Close()
								return 0, delEpoch, sErr
							}
							if !seenQual[qt] {
								seenQual[qt] = true
								qualifiedTargets = append(qualifiedTargets, qt)
							}
						}
						if rErr := qRows.Err(); rErr != nil {
							qRows.Close()
							return 0, delEpoch, rErr
						}
						qRows.Close()
					}
					if _, err := tx.ExecContext(ctx, "UPDATE lexical_stats SET documents=max(0,documents-?),terms=max(0,terms-?) WHERE singleton=1", len(item.targets), opTerms); err != nil {
						return 0, delEpoch, err
					}
					if _, err := tx.ExecContext(ctx, "UPDATE store_meta SET value=value+1 WHERE key IN ('asset_epoch','run_epoch','operation_generation')"); err != nil {
						return 0, delEpoch, err
					}
					if _, err := tx.ExecContext(ctx, "UPDATE derived_state SET epoch=epoch+1 WHERE singleton=1"); err != nil {
						return 0, delEpoch, err
					}
					for _, qt := range qualifiedTargets {
						if _, err := tx.ExecContext(ctx, "INSERT INTO source_epochs(id,revision) VALUES(?,1) ON CONFLICT(id) DO UPDATE SET revision=revision+1", qt); err != nil {
							return 0, delEpoch, err
						}
						if hasInvJobs {
							if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO invalidation_jobs(asset,revision,snapshot,forget,cursor) VALUES(?,0,'',0,0)", qt); err != nil {
								return 0, delEpoch, err
							}
						}
					}
					delEpoch++
					if _, err := tx.ExecContext(ctx, `INSERT INTO temp.mig_forget_ops(id, principal, digest, state, status, targets, terms, err_str, has_audit, del_epoch)
 VALUES(?, ?, '', 'cleaning', 'cleaning', ?, ?, ?, 1, ?)
 ON CONFLICT(id) DO UPDATE SET
  state='cleaning', status='cleaning', targets=excluded.targets, terms=excluded.terms,
  err_str=excluded.err_str, has_audit=1, del_epoch=excluded.del_epoch`,
						item.id, contract.LocalPrincipalV2, len(item.targets), opTerms, item.errStr, delEpoch); err != nil {
						return 0, delEpoch, err
					}
					if err := replaceStagedTargets(item.id, item.targets); err != nil {
						return 0, delEpoch, err
					}
					if err := addErasingTargets(item.targets); err != nil {
						return 0, delEpoch, err
					}
				case legacyApprovedSupersededScopeChanged, legacyApprovedInvalidPrincipal:
					errMsg := strings.TrimSpace(item.errStr)
					if errMsg == "" {
						if outcome == legacyApprovedSupersededScopeChanged {
							errMsg = legacySupersedeForgetMessage
						} else {
							errMsg = legacyInvalidPrincipalForgetMessage
						}
					}
					if _, err := tx.ExecContext(ctx, `INSERT INTO temp.mig_forget_ops(id, principal, digest, state, status, targets, terms, err_str, has_audit, del_epoch)
 VALUES(?, ?, '', 'declined', 'declined', ?, 0, ?, 1, 0)
 ON CONFLICT(id) DO UPDATE SET
  state='declined', status='declined', targets=excluded.targets, terms=0,
  err_str=excluded.err_str, has_audit=1, del_epoch=0`,
						item.id, contract.LocalPrincipalV2, len(item.targets), errMsg); err != nil {
						return 0, delEpoch, err
					}
					if err := replaceStagedTargets(item.id, item.targets); err != nil {
						return 0, delEpoch, err
					}
				default:
					return 0, delEpoch, fmt.Errorf("未知的旧版批准遗忘判定结果 %d", outcome)
				}
			}
			if len(pItems) < 64 {
				break
			}
		}
	}

	if _, err := tx.ExecContext(ctx, `DROP VIEW IF EXISTS live_assets;
 DROP TABLE IF EXISTS forget_targets;
 DROP TABLE IF EXISTS forget_operations;
 CREATE TABLE forget_operations(
  id TEXT PRIMARY KEY,
  principal TEXT NOT NULL,
  instance_id TEXT NOT NULL DEFAULT '',
  deletion_epoch INTEGER NOT NULL DEFAULT 0,
  digest TEXT NOT NULL,
  target_hash TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL,
  status TEXT NOT NULL DEFAULT '',
  targets INTEGER NOT NULL DEFAULT 0,
  terms INTEGER NOT NULL DEFAULT 0,
  proposed_at INTEGER NOT NULL DEFAULT 0,
  request_json BLOB NOT NULL DEFAULT X'',
  error TEXT NOT NULL DEFAULT ''
 ) WITHOUT ROWID;
 CREATE TABLE forget_targets(operation TEXT NOT NULL REFERENCES forget_operations(id),asset TEXT NOT NULL,revision INTEGER NOT NULL,PRIMARY KEY(operation,asset)) WITHOUT ROWID;
 CREATE INDEX forget_target_asset ON forget_targets(asset,operation);
 CREATE VIEW live_assets AS SELECT a.* FROM assets a WHERE a.deleted=0 AND NOT EXISTS(SELECT 1 FROM forget_targets t JOIN forget_operations f ON f.id=t.operation WHERE t.asset=a.id AND f.state IN ('cleaning','complete'));`); err != nil {
		return 0, delEpoch, err
	}

	type opHeader struct {
		id, principal, digest, state, status, errStr string
		targets, hasAudit                            int
		terms                                        int64
		opDelEpoch                                   uint64
	}
	selTargetsStmt, err := tx.PrepareContext(ctx, "SELECT asset, revision FROM temp.mig_forget_targets WHERE operation=? ORDER BY asset ASC")
	if err != nil {
		return 0, delEpoch, err
	}
	defer selTargetsStmt.Close()
	insForgetOpStmt, err := tx.PrepareContext(ctx, `INSERT INTO forget_operations(
 id,principal,instance_id,deletion_epoch,digest,target_hash,state,status,targets,terms,proposed_at,request_json,error
) VALUES(?,?,?,?,?,'',?,?,?,?,0,?,?)`)
	if err != nil {
		return 0, delEpoch, err
	}
	defer insForgetOpStmt.Close()
	copyTargetsStmt, err := tx.PrepareContext(ctx, "INSERT OR IGNORE INTO forget_targets(operation,asset,revision) SELECT operation,asset,revision FROM temp.mig_forget_targets WHERE operation=?")
	if err != nil {
		return 0, delEpoch, err
	}
	defer copyTargetsStmt.Close()
	var selAuditStmt *sql.Stmt
	if hasAuthItems {
		selAuditStmt, err = tx.PrepareContext(ctx, "SELECT data FROM authority_items WHERE kind='operations' AND id=?")
		if err != nil {
			return 0, delEpoch, err
		}
		defer selAuditStmt.Close()
	}

	continued := 0
	const emitPage = 64
	cursor := ""
	for {
		if err := ctx.Err(); err != nil {
			return 0, delEpoch, err
		}
		oRows, err := tx.QueryContext(ctx, `SELECT id, principal, digest, state, status, targets, terms, err_str, has_audit, del_epoch
 FROM temp.mig_forget_ops WHERE id > ? ORDER BY id ASC LIMIT ?`, cursor, emitPage)
		if err != nil {
			return 0, delEpoch, err
		}
		var page []opHeader
		for oRows.Next() {
			var op opHeader
			if sErr := oRows.Scan(&op.id, &op.principal, &op.digest, &op.state, &op.status, &op.targets, &op.terms, &op.errStr, &op.hasAudit, &op.opDelEpoch); sErr != nil {
				oRows.Close()
				return 0, delEpoch, sErr
			}
			cursor = op.id
			page = append(page, op)
		}
		if rErr := oRows.Err(); rErr != nil {
			oRows.Close()
			return 0, delEpoch, rErr
		}
		oRows.Close()
		if len(page) == 0 {
			break
		}

		for _, op := range page {
			if op.state == "staging" {
				continue
			}
			if op.status == "" {
				switch op.state {
				case "cleaning":
					op.status = "cleaning"
				case "complete":
					op.status = "completed"
				case "declined":
					op.status = "declined"
				default:
					return 0, delEpoch, fmt.Errorf("旧版底层遗忘操作 %s 状态 %q 无效", op.id, op.state)
				}
			}

			var rawTargets []contract.AssetVersion
			tRows, tErr := selTargetsStmt.QueryContext(ctx, op.id)
			if tErr != nil {
				return 0, delEpoch, tErr
			}
			for tRows.Next() {
				var tv contract.AssetVersion
				if sErr := tRows.Scan(&tv.ID, &tv.Revision); sErr != nil {
					tRows.Close()
					return 0, delEpoch, sErr
				}
				rawTargets = append(rawTargets, tv)
			}
			if rErr := tRows.Err(); rErr != nil {
				tRows.Close()
				return 0, delEpoch, rErr
			}
			tRows.Close()

			canonTargets, cErr := canonicalForgetTargets(rawTargets)
			if cErr != nil {
				return 0, delEpoch, fmt.Errorf("旧版遗忘操作 %s 缺少可验证目标范围: %w", op.id, cErr)
			}
			v2Digest := computeForgetDigest(systemID, canonTargets)
			op.targets = len(canonTargets)

			var rawAudit []byte
			if op.hasAudit != 0 {
				if selAuditStmt == nil {
					return 0, delEpoch, errors.New("缺少旧版权威操作审计表，拒绝有损迁移")
				}
				if sErr := selAuditStmt.QueryRowContext(ctx, op.id).Scan(&rawAudit); sErr != nil {
					return 0, delEpoch, fmt.Errorf("读取旧版遗忘审计记录 %s 失败: %w", op.id, sErr)
				}
				if len(rawAudit) == 0 || !json.Valid(rawAudit) {
					return 0, delEpoch, fmt.Errorf("旧版遗忘审计记录 %s JSON 无效", op.id)
				}
			}
			envelope := struct {
				Targets     []contract.AssetVersion `json:"targets,omitempty"`
				LegacyAudit json.RawMessage         `json:"legacy_audit,omitempty"`
			}{
				Targets: canonTargets,
			}
			if len(rawAudit) > 0 && json.Valid(rawAudit) {
				envelope.LegacyAudit = json.RawMessage(rawAudit)
			}
			reqBytes, mErr := json.Marshal(envelope)
			if mErr != nil {
				return 0, delEpoch, mErr
			}
			if op.state == "cleaning" {
				continued++
			}
			effDelEpoch := delEpoch
			if op.opDelEpoch > 0 {
				effDelEpoch = op.opDelEpoch
			}
			if _, err := insForgetOpStmt.ExecContext(ctx,
				op.id, op.principal, instID, effDelEpoch, v2Digest, op.state, op.status, op.targets, op.terms, reqBytes, op.errStr); err != nil {
				return 0, delEpoch, err
			}
			if _, err := copyTargetsStmt.ExecContext(ctx, op.id); err != nil {
				return 0, delEpoch, err
			}
		}
		if len(page) < emitPage {
			break
		}
	}
	return continued, delEpoch, nil
}

// migrateV1OrganizationEpochsTx enforces the 3-step provenance & zero-qualifies
// check on all v1 organizations using a bounded SQLite TEMP index + keyset
// pagination (<= 256 rows per page), preserving 100% of authoritative assets
// in O(1) Go memory even on multi-hundred-thousand-asset databases.
func migrateV1OrganizationEpochsTx(ctx context.Context, tx *sql.Tx, systemID string) (int, int, error) {
	if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS temp.mig_proven_assets;
 CREATE TEMP TABLE mig_proven_assets(
  id TEXT NOT NULL,
  revision INTEGER NOT NULL,
  PRIMARY KEY(id, revision)
 ) WITHOUT ROWID;`); err != nil {
		return 0, 0, err
	}
	defer func() {
		_, _ = tx.ExecContext(ctx, "DROP TABLE IF EXISTS temp.mig_proven_assets")
	}()

	const receiptPage = 256
	curPrincipal, curID := "", ""
	for {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		rRows, err := tx.QueryContext(ctx, `SELECT principal, id, results FROM operation_receipts
 WHERE system=? AND (principal>? OR (principal=? AND id>?))
 ORDER BY principal ASC, id ASC LIMIT ?`, systemID, curPrincipal, curPrincipal, curID, receiptPage)
		if err != nil {
			return 0, 0, err
		}
		var batch []contract.AssetVersion
		fetched := 0
		for rRows.Next() {
			var p, rid string
			var data []byte
			if sErr := rRows.Scan(&p, &rid, &data); sErr != nil {
				rRows.Close()
				return 0, 0, sErr
			}
			curPrincipal, curID = p, rid
			fetched++
			var outcomes []contract.MutationOutcome
			if json.Unmarshal(data, &outcomes) != nil {
				continue
			}
			for _, out := range outcomes {
				if out.Error == "" && out.Asset.ID != "" && out.Asset.Revision > 0 {
					batch = append(batch, out.Asset)
				}
			}
		}
		if rErr := rRows.Err(); rErr != nil {
			rRows.Close()
			return 0, 0, rErr
		}
		rRows.Close()
		for _, av := range batch {
			if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO temp.mig_proven_assets(id, revision) VALUES(?, ?)", av.ID, av.Revision); err != nil {
				return 0, 0, err
			}
		}
		if fetched < receiptPage {
			break
		}
	}

	assetEpochSafe := func(assetID string, wantRev uint64) (uint64, bool, error) {
		var liveRev, srcEpoch uint64
		var isProven, hasQualifies bool
		e := tx.QueryRowContext(ctx, `SELECT
 a.revision,
 coalesce((SELECT revision FROM source_epochs WHERE id=a.id), 0),
 EXISTS(SELECT 1 FROM temp.mig_proven_assets p WHERE p.id=a.id AND p.revision=a.revision),
 EXISTS(SELECT 1 FROM explicit_links l WHERE l.target=a.id AND l.qualifies=1)
 FROM live_assets a WHERE a.id=? AND a.deleted=0`, assetID).Scan(&liveRev, &srcEpoch, &isProven, &hasQualifies)
		if errors.Is(e, sql.ErrNoRows) {
			return 0, false, nil
		}
		if e != nil {
			return 0, false, e
		}
		if wantRev != 0 && liveRev != wantRev {
			return 0, false, nil
		}
		if srcEpoch == 0 || srcEpoch != liveRev || !isProven || hasQualifies {
			return 0, false, nil
		}
		return srcEpoch, true, nil
	}

	type orgRow struct {
		id       int64
		genID    int64
		asset    string
		revision uint64
		state    string
	}
	const orgPage = 256
	var lastOrgID int64
	preserved := 0
	retired := 0
	for {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		oRows, err := tx.QueryContext(ctx, "SELECT id,gen_id,asset,revision,state FROM organizations WHERE id>? AND state<>'retired' ORDER BY id ASC LIMIT ?", lastOrgID, orgPage)
		if err != nil {
			return 0, 0, err
		}
		var page []orgRow
		for oRows.Next() {
			var o orgRow
			if sErr := oRows.Scan(&o.id, &o.genID, &o.asset, &o.revision, &o.state); sErr != nil {
				oRows.Close()
				return 0, 0, sErr
			}
			lastOrgID = o.id
			page = append(page, o)
		}
		if rErr := oRows.Err(); rErr != nil {
			oRows.Close()
			return 0, 0, rErr
		}
		oRows.Close()
		if len(page) == 0 {
			break
		}

		for _, o := range page {
			if o.state != "active" {
				if err := retireOrgInMigrationTx(ctx, tx, o.id, o.asset); err != nil {
					return 0, 0, err
				}
				retired++
				continue
			}
			var hdrBlob []byte
			if hErr := tx.QueryRowContext(ctx, "SELECT data FROM organization_headers WHERE organization=?", o.id).Scan(&hdrBlob); hErr == nil {
				if ch, dErr := decodeCompactHeaderBlob(hdrBlob); dErr == nil && ch.WorkRef != nil && ch.Receipt == nil {
					if err := retireOrgInMigrationTx(ctx, tx, o.id, o.asset); err != nil {
						return 0, 0, err
					}
					retired++
					continue
				}
			}

			var invalidV1 int
			if err := tx.QueryRowContext(ctx, `WITH RECURSIVE closure(id) AS (
 SELECT ? UNION SELECT target.id FROM closure x JOIN dependencies d ON d.organization=x.id JOIN organizations oo ON oo.id=x.id JOIN organizations target ON target.gen_id=oo.gen_id AND target.asset=d.asset AND target.state='active' WHERE d.snapshot<>''
) SELECT EXISTS(SELECT 1 FROM closure x JOIN organizations oo ON oo.id=x.id LEFT JOIN live_assets owner ON owner.id=oo.asset AND owner.deleted=0 WHERE owner.id IS NULL OR owner.revision<>oo.revision
 UNION ALL SELECT 1 FROM closure x JOIN dependencies d ON d.organization=x.id JOIN organizations owner ON owner.id=x.id LEFT JOIN live_assets a ON a.id=d.asset AND a.deleted=0 LEFT JOIN organizations target ON target.gen_id=owner.gen_id AND target.asset=d.asset AND target.state='active'
 WHERE a.id IS NULL OR (d.revision<>0 AND a.revision<>d.revision) OR (d.snapshot<>'' AND (target.snapshot IS NULL OR target.snapshot<>d.snapshot OR target.revision<>a.revision)))`, o.id).Scan(&invalidV1); err != nil {
				return 0, 0, err
			}
			if invalidV1 != 0 {
				if err := retireOrgInMigrationTx(ctx, tx, o.id, o.asset); err != nil {
					return 0, 0, err
				}
				retired++
				continue
			}

			type assetReq struct {
				id  string
				rev uint64
			}
			var closureAssets []assetReq
			cRows, err := tx.QueryContext(ctx, `WITH RECURSIVE closure(id) AS (
 SELECT ? UNION SELECT target.id FROM closure x JOIN dependencies d ON d.organization=x.id JOIN organizations oo ON oo.id=x.id JOIN organizations target ON target.gen_id=oo.gen_id AND target.asset=d.asset AND target.state='active' WHERE d.snapshot<>''
) SELECT oo.asset, oo.revision FROM closure x JOIN organizations oo ON oo.id=x.id
  UNION SELECT d.asset, d.revision FROM closure x JOIN dependencies d ON d.organization=x.id`, o.id)
			if err != nil {
				return 0, 0, err
			}
			for cRows.Next() {
				var ar assetReq
				if sErr := cRows.Scan(&ar.id, &ar.rev); sErr != nil {
					cRows.Close()
					return 0, 0, sErr
				}
				closureAssets = append(closureAssets, ar)
			}
			if rErr := cRows.Err(); rErr != nil {
				cRows.Close()
				return 0, 0, rErr
			}
			cRows.Close()

			allProven := true
			verifiedEpochs := make(map[string]uint64, len(closureAssets))
			for _, ar := range closureAssets {
				ep, ok, e := assetEpochSafe(ar.id, ar.rev)
				if e != nil {
					return 0, 0, e
				}
				if !ok {
					allProven = false
					break
				}
				verifiedEpochs[ar.id] = ep
			}
			if !allProven {
				if err := retireOrgInMigrationTx(ctx, tx, o.id, o.asset); err != nil {
					return 0, 0, err
				}
				retired++
				continue
			}

			if _, err := tx.ExecContext(ctx, "UPDATE organizations SET source_epoch=? WHERE id=?", verifiedEpochs[o.asset], o.id); err != nil {
				return 0, 0, err
			}
			dRows, err := tx.QueryContext(ctx, "SELECT asset,revision,snapshot FROM dependencies WHERE organization=?", o.id)
			if err != nil {
				return 0, 0, err
			}
			type depKey struct {
				asset, snap string
				rev         uint64
			}
			var deps []depKey
			for dRows.Next() {
				var dk depKey
				if sErr := dRows.Scan(&dk.asset, &dk.rev, &dk.snap); sErr != nil {
					dRows.Close()
					return 0, 0, sErr
				}
				deps = append(deps, dk)
			}
			dRows.Close()
			for _, dk := range deps {
				if _, err := tx.ExecContext(ctx, "UPDATE dependencies SET source_epoch=? WHERE organization=? AND asset=? AND revision=? AND snapshot=?", verifiedEpochs[dk.asset], o.id, dk.asset, dk.rev, dk.snap); err != nil {
					return 0, 0, err
				}
			}
			preserved++
		}
		if len(page) < orgPage {
			break
		}
	}
	return preserved, retired, nil
}

func retireOrgInMigrationTx(ctx context.Context, tx *sql.Tx, orgID int64, ownerAsset string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO organization_heads(gen_id,asset,organization)
 SELECT gen_id,asset,id FROM organizations WHERE id=? AND state='active'
 ON CONFLICT(gen_id,asset) DO UPDATE SET organization=excluded.organization`, orgID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE organizations SET state='retired' WHERE id=?", orgID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) VALUES('organization',?,'migration_qualifies_recheck')", formatIntID(orgID)); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO semantic_jobs(asset,revision,reason)
 SELECT id,revision,'migration_qualifies_recheck' FROM live_assets WHERE id=? AND deleted=0
 ON CONFLICT(asset) DO UPDATE SET revision=excluded.revision,reason=excluded.reason`, ownerAsset)
	return err
}

func drainVectorBlockInMigrationTx(ctx context.Context, tx *sql.Tx, blockID int64) error {
	var space string
	err := tx.QueryRowContext(ctx, "SELECT space FROM vector_blocks WHERE id=?", blockID).Scan(&space)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if space != "" {
		// Rescue surviving active neighbor vectors not covered by any other healthy active block
		// (excluding blocks that are themselves queued for vector_filter / vector_block repair).
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO vector_delta(organization,space)
 SELECT v.organization,b.space
 FROM vector_members m
 JOIN vector_blocks b ON b.id=m.block
 JOIN vectors v ON v.organization=m.organization
 JOIN organizations o ON o.id=v.organization AND o.state='active'
 WHERE m.block=?
 AND NOT EXISTS(
  SELECT 1 FROM vector_members m2
  JOIN vector_blocks b2 ON b2.id=m2.block AND b2.id<>b.id AND b2.state='active'
  WHERE m2.organization=v.organization
  AND NOT EXISTS(SELECT 1 FROM derived_reclaim dr WHERE dr.kind IN ('vector_filter','vector_block') AND dr.id=CAST(b2.id AS TEXT))
 )`, blockID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE vector_blocks SET state='retired' WHERE id=?", blockID); err != nil {
			return err
		}
	}
	for {
		more, err := deleteBatch(ctx, tx, "vector_members", "block", blockID, "block,ordinal", 256)
		if err != nil {
			return err
		}
		if !more {
			break
		}
	}
	loKey, hiKey := filterPageKeyBounds(blockID)
	for {
		res, err := tx.ExecContext(ctx, "DELETE FROM vector_filter_pages WHERE key IN (SELECT key FROM vector_filter_pages WHERE key>=? AND key<? LIMIT 256)", loKey, hiKey)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			break
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM vector_blocks WHERE id=?", blockID); err != nil {
		return err
	}
	if space != "" {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO derived_reclaim(kind,id,reason)
 SELECT 'vector_pack',?,'filter_repair'
 WHERE (SELECT count(*) FROM vector_delta WHERE space=?)>=256`, space, space); err != nil {
			return err
		}
	}
	return nil
}

func drainReclaimInMigrationTx(ctx context.Context, tx *sql.Tx) error {
	for {
		rows, err := tx.QueryContext(ctx, "SELECT id, CAST(id AS INTEGER) FROM derived_reclaim WHERE kind='organization' ORDER BY id LIMIT 256")
		if err != nil {
			return err
		}
		type orgCleanup struct {
			raw string
			oid int64
		}
		var batch []orgCleanup
		for rows.Next() {
			var c orgCleanup
			if err := rows.Scan(&c.raw, &c.oid); err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, c)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if len(batch) == 0 {
			break
		}
		for _, c := range batch {
			if c.oid > 0 {
				if _, err := retireContainingVectorBlocksTx(ctx, tx, c.oid); err != nil {
					return err
				}
				for _, tbl := range []string{"organization_chunks", "graph_links", "graph_units", "graph_names", "graph_explicit", "organization_contexts", "organization_headers", "vector_members", "vector_delta", "vectors", "dependencies"} {
					if _, err := tx.ExecContext(ctx, "DELETE FROM "+tbl+" WHERE organization=?", c.oid); err != nil {
						return err
					}
				}
				if _, err := tx.ExecContext(ctx, "DELETE FROM organizations WHERE id=?", c.oid); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM derived_reclaim WHERE kind='organization' AND id=?", c.raw); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM staging_owners WHERE kind='organization' AND id=?", c.raw); err != nil {
				return err
			}
		}
	}
	// Take over every pending vector_filter / vector_block task by recorded block ID in bounded batches:
	// rescue active neighbors, retire & clean block + filter pages, and clear ONLY each completed task.
	for {
		vRows, err := tx.QueryContext(ctx, "SELECT kind, id FROM derived_reclaim WHERE kind IN ('vector_filter','vector_block') ORDER BY (kind='vector_block'), kind, id LIMIT 256")
		if err != nil {
			return err
		}
		type vecTask struct {
			kind string
			raw  string
		}
		var tasks []vecTask
		for vRows.Next() {
			var t vecTask
			if err := vRows.Scan(&t.kind, &t.raw); err != nil {
				vRows.Close()
				return err
			}
			tasks = append(tasks, t)
		}
		if err := vRows.Err(); err != nil {
			vRows.Close()
			return err
		}
		vRows.Close()
		if len(tasks) == 0 {
			break
		}
		for _, task := range tasks {
			if blockID, pErr := parseIntID(task.raw); pErr == nil && blockID > 0 {
				if err := drainVectorBlockInMigrationTx(ctx, tx, blockID); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM derived_reclaim WHERE kind=? AND id=?", task.kind, task.raw); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM staging_owners WHERE kind=? AND id=?", task.kind, task.raw); err != nil {
				return err
			}
		}
	}
	// Clean any remaining non-active vector blocks (staging/ready/retired) in bounded batches.
	for {
		rRows, err := tx.QueryContext(ctx, "SELECT id FROM vector_blocks WHERE state<>'active' ORDER BY id LIMIT 256")
		if err != nil {
			return err
		}
		var retiredBlockIDs []int64
		for rRows.Next() {
			var bid int64
			if err := rRows.Scan(&bid); err != nil {
				rRows.Close()
				return err
			}
			retiredBlockIDs = append(retiredBlockIDs, bid)
		}
		if err := rRows.Err(); err != nil {
			rRows.Close()
			return err
		}
		rRows.Close()
		if len(retiredBlockIDs) == 0 {
			break
		}
		for _, bid := range retiredBlockIDs {
			if err := drainVectorBlockInMigrationTx(ctx, tx, bid); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM staging_owners WHERE kind='vector_block' AND id=?", formatIntID(bid)); err != nil {
				return err
			}
		}
	}
	// Reconcile vector_pack ledger so spaces below pack threshold with no depleted active block leave no stale no-op task.
	if _, err := tx.ExecContext(ctx, `DELETE FROM derived_reclaim
 WHERE kind='vector_pack'
 AND (SELECT count(*) FROM vector_delta WHERE space=derived_reclaim.id)<256
 AND NOT EXISTS(
  SELECT 1 FROM vector_blocks b
  WHERE b.space=derived_reclaim.id AND b.state='active'
  AND (SELECT count(*) FROM vector_members m JOIN organizations o ON o.id=m.organization AND o.state='active' WHERE m.block=b.id)*4<=b.members*3
 )`); err != nil {
		return err
	}
	// Fail-closed invariant: no active vector block may remain with missing member ordinals after migration drain.
	var brokenActiveBlocks int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM vector_blocks b
 WHERE b.state='active' AND (SELECT count(*) FROM vector_members m WHERE m.block=b.id)<>b.members`).Scan(&brokenActiveBlocks); err != nil {
		return err
	}
	if brokenActiveBlocks > 0 {
		return fmt.Errorf("迁移后仍存在 %d 个成员序号缺失的活动向量块", brokenActiveBlocks)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM staging_owners WHERE kind='organization'"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM reclaim_estimates WHERE kind='organization'"); err != nil {
		return err
	}

	for {
		pRows, err := tx.QueryContext(ctx, `SELECT payload FROM reclaim_jobs r
 WHERE NOT EXISTS(SELECT 1 FROM assets a WHERE a.payload=r.payload)
   AND NOT EXISTS(SELECT 1 FROM asset_originals o WHERE o.payload=r.payload)
 ORDER BY payload LIMIT 256`)
		if err != nil {
			return err
		}
		var pIDs []string
		for pRows.Next() {
			var pid string
			if err := pRows.Scan(&pid); err != nil {
				pRows.Close()
				return err
			}
			if pid != "" {
				pIDs = append(pIDs, pid)
			}
		}
		if err := pRows.Err(); err != nil {
			pRows.Close()
			return err
		}
		pRows.Close()
		if len(pIDs) == 0 {
			break
		}
		for _, pid := range pIDs {
			if _, err := tx.ExecContext(ctx, "DELETE FROM postings WHERE payload IN (SELECT id FROM lexical_payload_ids WHERE payload=?)", pid); err != nil {
				return err
			}
			for _, tbl := range []string{"content_chunks", "lexical_contexts", "explicit_links", "lexical_documents", "lexical_payload_ids"} {
				if _, err := tx.ExecContext(ctx, "DELETE FROM "+tbl+" WHERE payload=?", pid); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM reclaim_jobs WHERE payload=?", pid); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM staging_owners WHERE kind='payload' AND id=?", pid); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM reclaim_estimates WHERE kind='payload' AND id=?", pid); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM payloads WHERE id=?", pid); err != nil {
				return err
			}
		}
	}
	var sumEst int64
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(sum(bytes),0) FROM reclaim_estimates").Scan(&sumEst); err == nil {
		_, _ = tx.ExecContext(ctx, "UPDATE store_meta SET value=? WHERE key='reclaim_bytes'", sumEst)
	}
	return nil
}

func resolveCanonicalPathAllowNonExistent(p string) (string, error) {
	abs, err := filepath.Abs(strings.TrimSpace(p))
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	var tail []string
	cur := abs
	for {
		resolved, evalErr := filepath.EvalSymlinks(cur)
		if evalErr == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func rejectExportPathInsideDataRoot(dataRoot, targetPath string) error {
	if strings.TrimSpace(dataRoot) == "" {
		return nil
	}
	rCanon, err := resolveCanonicalPathAllowNonExistent(dataRoot)
	if err != nil {
		return err
	}
	tCanon, err := resolveCanonicalPathAllowNonExistent(targetPath)
	if err != nil {
		return err
	}
	rNorm, tNorm := rCanon, tCanon
	if runtime.GOOS == "windows" {
		rNorm = strings.ToLower(rNorm)
		tNorm = strings.ToLower(tNorm)
	}
	sep := string(filepath.Separator)
	rPrefix := strings.TrimRight(rNorm, `\/`) + sep
	tPrefix := strings.TrimRight(tNorm, `\/`) + sep
	if tNorm == rNorm || strings.HasPrefix(tNorm, rPrefix) {
		return errors.New("草稿导出目录或清单位于被迁移资料目录内部，迁移清理将导致导出草稿丢失；请指定资料目录之外的独立位置")
	}
	if strings.HasPrefix(rNorm, tPrefix) {
		return errors.New("草稿导出目录不能包含被迁移资料目录")
	}
	return nil
}

func isSafeDraftFilenameStem(id string) bool {
	if id == "" || len(id) > 160 || id == "." || id == ".." {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			continue
		}
		return false
	}
	return true
}

func canonicalDraftContentFile(id string) string {
	if isSafeDraftFilenameStem(id) && !strings.HasPrefix(id, "hex_") {
		return "drafts/" + id + ".txt"
	}
	return "drafts/hex_" + hex.EncodeToString([]byte(id)) + ".txt"
}

func feedDraftDigestItem(h io.Writer, it DraftExportItem) {
	b, _ := json.Marshal(struct {
		ID            string                    `json:"id"`
		Revision      uint64                    `json:"rev"`
		TargetID      string                    `json:"target"`
		TargetRev     uint64                    `json:"target_rev"`
		Kind          domain.InformationKind    `json:"kind"`
		UpdatedAt     string                    `json:"updated"`
		ContentSHA256 string                    `json:"sha256"`
		Contexts      []domain.Context          `json:"contexts,omitempty"`
		Relations     []domain.ExplicitRelation `json:"relations,omitempty"`
	}{it.ID, it.Revision, it.TargetID, it.TargetRevision, it.Kind, it.UpdatedAt, it.ContentSHA256, it.Contexts, it.Relations})
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(b)
}

func initDraftsDigestHasher(systemID string, workEpoch uint64) io.Writer {
	h := sha256.New()
	_, _ = h.Write([]byte("ownward-draft-export-v1\x00"))
	_, _ = h.Write([]byte(systemID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strconv.FormatUint(workEpoch, 10)))
	return h
}

// ExportDraftsFromDeployment exports all unpublished v1 owner_drafts strictly read-only
// and writes export-manifest.json containing (system_id, owner_work_epoch, drafts_digest).
func ExportDraftsFromDeployment(ctx context.Context, root, outputDir string) (DraftExportManifest, error) {
	var zero DraftExportManifest
	if !filepath.IsAbs(root) || !filepath.IsAbs(outputDir) {
		return zero, errors.New("资料目录与导出输出目录必须为绝对路径")
	}
	root = filepath.Clean(root)
	outputDir = filepath.Clean(outputDir)
	if err := rejectExportPathInsideDataRoot(root, outputDir); err != nil {
		return zero, err
	}
	var ptr storagePointer
	if err := readSmallJSON(filepath.Join(root, "storage.json"), &ptr); err != nil || !isValidActivePointer(ptr) {
		return zero, fmt.Errorf("读取存储指针失败: %w", err)
	}
	dbPath := filepath.Join(root, "stores", ptr.ID, "ownward.sqlite")
	m, err := exportDraftsFromSQLite(ctx, dbPath, outputDir)
	if !errors.Is(err, ErrNeedsExclusiveRecovery) {
		return m, err
	}
	// Source needs exclusive WAL/journal recovery: recover on a durably registered scratch copy without touching sourceDB!
	assets := filepath.Join(root, "assets")
	if mkErr := os.MkdirAll(assets, 0700); mkErr != nil {
		return zero, mkErr
	}
	lock, lErr := LockDirectory(filepath.Join(assets, ".ownward.lock"))
	if lErr != nil {
		return zero, lErr
	}
	defer lock.Close()
	if sErr := sweepRegisteredMigrationScratchLocked(root); sErr != nil {
		return zero, sErr
	}
	tmpDir, rErr := acquireRegisteredMigrationScratchLocked(root)
	if rErr != nil {
		return zero, rErr
	}
	tmpDB := filepath.Join(tmpDir, "ownward.sqlite")
	for _, suffix := range []string{"", "-wal", "-journal"} {
		sPath := dbPath + suffix
		if _, stErr := os.Stat(sPath); errors.Is(stErr, os.ErrNotExist) {
			continue
		} else if stErr != nil {
			_ = sweepRegisteredMigrationScratchLocked(root)
			return zero, stErr
		}
		if cErr := copyRegularFile(ctx, sPath, tmpDB+suffix); cErr != nil {
			_ = sweepRegisteredMigrationScratchLocked(root)
			return zero, cErr
		}
	}
	if recErr := recoverCopiedSQLiteWAL(ctx, tmpDB); recErr != nil {
		_ = sweepRegisteredMigrationScratchLocked(root)
		return zero, recErr
	}
	m, err = exportDraftsFromSQLite(ctx, tmpDB, outputDir)
	if sErr := sweepRegisteredMigrationScratchLocked(root); sErr != nil {
		return zero, sErr
	}
	return m, err
}

// ExportDraftsFromArchive exports all unpublished v1 owner_drafts from a .zip backup archive.
func ExportDraftsFromArchive(ctx context.Context, archivePath, outputDir string) (DraftExportManifest, error) {
	var zero DraftExportManifest
	if !filepath.IsAbs(archivePath) || !filepath.IsAbs(outputDir) {
		return zero, errors.New("备份路径与导出输出目录必须为绝对路径")
	}
	outputDir = filepath.Clean(outputDir)
	if err := rejectExportPathInsideDataRoot(archivePath, outputDir); err != nil {
		return zero, err
	}
	stage, err := os.MkdirTemp("", "ownward-draft-export-*")
	if err != nil {
		return zero, err
	}
	defer os.RemoveAll(stage)
	_, dbPath, err := extractArchiveToStage(ctx, archivePath, stage)
	if err != nil {
		return zero, err
	}
	return exportDraftsFromSQLite(ctx, dbPath, outputDir)
}

type rawDraftHeader struct {
	id, target, kindStr, created, updated, payload string
	rev, targetRev                                 uint64
}

func openDraftsReadOnlyDB(ctx context.Context, dbPath string) (*sql.Conn, func(), bool, string, uint64, error) {
	_, conn, cleanup, err := openReadOnlySQLiteNoMutate(ctx, dbPath)
	if err != nil {
		return nil, nil, false, "", 0, err
	}
	var hasDrafts bool
	if err := conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='owner_drafts')").Scan(&hasDrafts); err != nil {
		cleanup()
		if isSQLiteReadonlyRecovery(err) {
			return nil, nil, false, "", 0, ErrNeedsExclusiveRecovery
		}
		return nil, nil, false, "", 0, err
	}
	if !hasDrafts {
		return conn, cleanup, false, "", 0, nil
	}
	var sysID string
	var hdrBytes []byte
	if err := conn.QueryRowContext(ctx, "SELECT data FROM authority_header WHERE singleton=1").Scan(&hdrBytes); err == nil {
		if cs, dErr := decodePersistedControlHeader(hdrBytes); dErr == nil && cs.InformationControl != nil {
			sysID = cs.InformationControl.SystemID
		}
	}
	if sysID == "" {
		_ = conn.QueryRowContext(ctx, "SELECT system FROM access_header WHERE singleton=1").Scan(&sysID)
	}
	var workEpoch uint64
	_ = conn.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='owner_work_epoch'").Scan(&workEpoch)
	return conn, cleanup, true, sysID, workEpoch, nil
}

type verifiedPayloadMeta struct {
	contentBytes  int64
	detailsBytes  int64
	contentSHA256 string
}

func readVerifiedDraftPayloadMeta(ctx context.Context, conn *sql.Conn, payloadID string) (verifiedPayloadMeta, error) {
	var state, digest string
	var cBytes, dBytes int64
	err := conn.QueryRowContext(ctx, "SELECT state, content_bytes, details_bytes, digest FROM payloads WHERE id=?", payloadID).Scan(&state, &cBytes, &dBytes, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return verifiedPayloadMeta{}, fmt.Errorf("草稿关联的已提交载荷记录缺失（payload=%s）", payloadID)
	}
	if err != nil {
		return verifiedPayloadMeta{}, err
	}
	if state != "ready" && state != "published" {
		return verifiedPayloadMeta{}, fmt.Errorf("草稿关联载荷未处于已提交就绪态（state=%q）", state)
	}
	digest = strings.ToLower(strings.TrimSpace(digest))
	if cBytes < 0 || dBytes < 0 || len(digest) != 64 {
		return verifiedPayloadMeta{}, errors.New("草稿权威载荷记录长度或摘要损坏")
	}
	if _, hErr := hex.DecodeString(digest); hErr != nil {
		return verifiedPayloadMeta{}, errors.New("草稿权威载荷摘要编码损坏")
	}
	return verifiedPayloadMeta{contentBytes: cBytes, detailsBytes: dBytes, contentSHA256: digest}, nil
}

func readDraftDetails(ctx context.Context, conn *sql.Conn, payloadID string, expectedDetailsBytes int64) ([]domain.Context, []domain.ExplicitRelation, domain.Source, error) {
	if expectedDetailsBytes > 4*1024*1024 {
		return nil, nil, domain.Source{}, errors.New("草稿元数据超过有界上限")
	}
	var detBuf []byte
	dRows, err := conn.QueryContext(ctx, "SELECT ordinal, bytes FROM content_chunks WHERE payload=? AND part=1 ORDER BY ordinal", payloadID)
	if err != nil {
		return nil, nil, domain.Source{}, err
	}
	nextOrd := 0
	for dRows.Next() {
		var ord int
		var chunk []byte
		if sErr := dRows.Scan(&ord, &chunk); sErr != nil {
			dRows.Close()
			return nil, nil, domain.Source{}, sErr
		}
		if ord != nextOrd {
			dRows.Close()
			return nil, nil, domain.Source{}, errors.New("草稿元数据分块缺失或序号不连续")
		}
		nextOrd++
		if len(detBuf)+len(chunk) > 4*1024*1024 {
			dRows.Close()
			return nil, nil, domain.Source{}, errors.New("草稿元数据超过有界上限")
		}
		detBuf = append(detBuf, chunk...)
	}
	if rErr := dRows.Err(); rErr != nil {
		dRows.Close()
		return nil, nil, domain.Source{}, rErr
	}
	dRows.Close()
	if int64(len(detBuf)) != expectedDetailsBytes {
		return nil, nil, domain.Source{}, fmt.Errorf("草稿元数据分块字节数（%d）与已提交载荷记录（%d）不一致", len(detBuf), expectedDetailsBytes)
	}
	var det struct {
		Contexts  []domain.Context          `json:"contexts"`
		Relations []domain.ExplicitRelation `json:"explicit_relations"`
		Source    domain.Source             `json:"source"`
	}
	if len(detBuf) > 0 {
		if uErr := json.Unmarshal(detBuf, &det); uErr != nil {
			return nil, nil, domain.Source{}, uErr
		}
	}
	return det.Contexts, det.Relations, det.Source, nil
}

func streamDraftBodyFromSQLite(ctx context.Context, conn *sql.Conn, payloadID string, expectedBytes int64, expectedSHA256 string, dst io.Writer) (int64, string, error) {
	cRows, err := conn.QueryContext(ctx, "SELECT ordinal, bytes FROM content_chunks WHERE payload=? AND part=0 ORDER BY ordinal", payloadID)
	if err != nil {
		return 0, "", err
	}
	defer cRows.Close()
	h := sha256.New()
	var total int64
	nextOrd := 0
	for cRows.Next() {
		if err := ctx.Err(); err != nil {
			return 0, "", err
		}
		var ord int
		var chunk []byte
		if sErr := cRows.Scan(&ord, &chunk); sErr != nil {
			return 0, "", sErr
		}
		if ord != nextOrd {
			return 0, "", errors.New("草稿正文分块缺失或序号不连续，拒绝有损导出")
		}
		nextOrd++
		total += int64(len(chunk))
		if _, wErr := h.Write(chunk); wErr != nil {
			return 0, "", wErr
		}
		if dst != nil {
			if _, wErr := dst.Write(chunk); wErr != nil {
				return 0, "", wErr
			}
		}
	}
	if rErr := cRows.Err(); rErr != nil {
		return 0, "", rErr
	}
	actualHex := hex.EncodeToString(h.Sum(nil))
	if total != expectedBytes || !strings.EqualFold(actualHex, expectedSHA256) {
		return 0, "", fmt.Errorf("草稿正文分块已损坏或缺失（实际 %dB/%s，权威载荷记录 %dB/%s），拒绝有损导出或删源", total, actualHex, expectedBytes, expectedSHA256)
	}
	return total, actualHex, nil
}

func exportDraftsFromSQLite(ctx context.Context, dbPath, outputDir string) (DraftExportManifest, error) {
	var manifest DraftExportManifest
	outputDir = filepath.Clean(outputDir)
	if _, err := os.Lstat(outputDir); err == nil {
		if err := rejectSymlinkTree(outputDir); err != nil {
			return manifest, err
		}
		entries, rErr := os.ReadDir(outputDir)
		if rErr != nil {
			return manifest, rErr
		}
		if len(entries) > 0 {
			return manifest, errors.New("草稿导出输出目录必须为空目录或新目录")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return manifest, err
	}

	conn, cleanupDB, hasDrafts, sysID, workEpoch, err := openDraftsReadOnlyDB(ctx, dbPath)
	if err != nil {
		return manifest, err
	}
	defer cleanupDB()

	draftsDir := filepath.Join(outputDir, "drafts")
	if err := os.MkdirAll(draftsDir, 0700); err != nil {
		return manifest, err
	}

	itemsTmpPath := filepath.Join(outputDir, ".export-items.tmp")
	itemsTmp, err := os.OpenFile(itemsTmpPath, os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0600)
	if err != nil {
		return manifest, err
	}
	defer func() {
		_ = itemsTmp.Close()
		_ = os.Remove(itemsTmpPath)
	}()
	itemsBuf := bufio.NewWriterSize(itemsTmp, 32*1024)

	digestWriter := initDraftsDigestHasher(sysID, workEpoch)
	hasher := digestWriter.(interface{ Sum([]byte) []byte })

	count := 0
	var returnedItems []DraftExportItem
	if hasDrafts {
		const draftPage = 128
		cursor := ""
		for {
			if err := ctx.Err(); err != nil {
				return manifest, err
			}
			rows, qErr := conn.QueryContext(ctx, `SELECT d.id, d.revision, d.target, d.target_revision, d.kind, d.created, d.updated, d.payload
 FROM owner_drafts d WHERE d.id > ? ORDER BY d.id ASC LIMIT ?`, cursor, draftPage)
			if qErr != nil {
				return manifest, qErr
			}
			var page []rawDraftHeader
			for rows.Next() {
				var rd rawDraftHeader
				if sErr := rows.Scan(&rd.id, &rd.rev, &rd.target, &rd.targetRev, &rd.kindStr, &rd.created, &rd.updated, &rd.payload); sErr != nil {
					rows.Close()
					return manifest, sErr
				}
				cursor = rd.id
				page = append(page, rd)
			}
			if rErr := rows.Err(); rErr != nil {
				rows.Close()
				return manifest, rErr
			}
			rows.Close()
			if len(page) == 0 {
				break
			}

			for _, rd := range page {
				pMeta, pErr := readVerifiedDraftPayloadMeta(ctx, conn, rd.payload)
				if pErr != nil {
					return manifest, pErr
				}
				relFile := canonicalDraftContentFile(rd.id)
				targetFile := filepath.Join(outputDir, filepath.FromSlash(relFile))
				outFile, oErr := os.OpenFile(targetFile, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
				if oErr != nil {
					return manifest, oErr
				}
				bufOut := bufio.NewWriterSize(outFile, 32*1024)
				bodyBytes, contentHex, bErr := streamDraftBodyFromSQLite(ctx, conn, rd.payload, pMeta.contentBytes, pMeta.contentSHA256, bufOut)
				flushErr := bufOut.Flush()
				syncErr := outFile.Sync()
				closeErr := outFile.Close()
				if err := errors.Join(bErr, flushErr, syncErr, closeErr); err != nil {
					_ = os.Remove(targetFile)
					return manifest, err
				}

				ctxs, rels, src, detErr := readDraftDetails(ctx, conn, rd.payload, pMeta.detailsBytes)
				if detErr != nil {
					_ = os.Remove(targetFile)
					return manifest, detErr
				}
				it := DraftExportItem{
					ID:             rd.id,
					Revision:       rd.rev,
					TargetID:       rd.target,
					TargetRevision: rd.targetRev,
					Kind:           domain.InformationKind(rd.kindStr),
					CreatedAt:      rd.created,
					UpdatedAt:      rd.updated,
					ContentSHA256:  contentHex,
					ContentBytes:   bodyBytes,
					ContentFile:    relFile,
					Contexts:       ctxs,
					Relations:      rels,
					Source:         src,
				}
				feedDraftDigestItem(digestWriter, it)
				encodedItem, mErr := json.Marshal(it)
				if mErr != nil {
					return manifest, mErr
				}
				if count > 0 {
					if _, err := itemsBuf.WriteString(",\n    "); err != nil {
						return manifest, err
					}
				} else {
					if _, err := itemsBuf.WriteString("\n    "); err != nil {
						return manifest, err
					}
				}
				if _, err := itemsBuf.Write(encodedItem); err != nil {
					return manifest, err
				}
				if count < 256 {
					returnedItems = append(returnedItems, it)
				}
				count++
			}
			if len(page) < draftPage {
				break
			}
		}
	}

	if err := itemsBuf.Flush(); err != nil {
		return manifest, err
	}
	if _, err := itemsTmp.Seek(0, io.SeekStart); err != nil {
		return manifest, err
	}
	syncDirBestEffort(draftsDir)

	exportedAt := time.Now().UTC().Format(time.RFC3339Nano)
	finalDigest := hex.EncodeToString(hasher.Sum(nil))
	manifest = DraftExportManifest{
		Schema:         DraftExportManifestSchema,
		SystemID:       sysID,
		OwnerWorkEpoch: workEpoch,
		DraftCount:     count,
		DraftsDigest:   finalDigest,
		ExportedAt:     exportedAt,
		Items:          returnedItems,
	}

	manifestFinalPath := filepath.Join(outputDir, "export-manifest.json")
	manifestTmpPath := filepath.Join(outputDir, ".export-manifest.json.tmp")
	mf, err := os.OpenFile(manifestTmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return manifest, err
	}
	mw := bufio.NewWriterSize(mf, 32*1024)
	hdrMap := struct {
		Schema         string `json:"schema"`
		SystemID       string `json:"system_id"`
		OwnerWorkEpoch uint64 `json:"owner_work_epoch"`
		DraftCount     int    `json:"draft_count"`
		DraftsDigest   string `json:"drafts_digest"`
		ExportedAt     string `json:"exported_at"`
	}{DraftExportManifestSchema, sysID, workEpoch, count, finalDigest, exportedAt}
	hdrJSON, _ := json.MarshalIndent(hdrMap, "", "  ")
	// Replace trailing `}` with `,\n  "items": [` and stream itemsTmp!
	_, wErr := mw.Write(hdrJSON[:len(hdrJSON)-1])
	if wErr == nil {
		if count == 0 {
			_, wErr = mw.WriteString(",\n  \"items\": []\n}\n")
		} else {
			_, wErr = mw.WriteString(",\n  \"items\": [")
			if wErr == nil {
				_, wErr = copyContext(ctx, mw, itemsTmp)
			}
			if wErr == nil {
				_, wErr = mw.WriteString("\n  ]\n}\n")
			}
		}
	}
	wErr = errors.Join(wErr, mw.Flush(), mf.Sync(), mf.Close())
	if wErr != nil {
		_ = os.Remove(manifestTmpPath)
		return manifest, wErr
	}
	_ = itemsTmp.Close()
	_ = os.Remove(itemsTmpPath)
	if err := os.Rename(manifestTmpPath, manifestFinalPath); err != nil {
		_ = os.Remove(manifestTmpPath)
		return manifest, err
	}
	syncDirBestEffort(outputDir)
	return manifest, nil
}

func verifySQLiteDraftExportManifest(ctx context.Context, dbPath, manifestPath string) error {
	return verifySQLiteDraftExportManifestWithRoot(ctx, "", dbPath, manifestPath)
}

func streamFileDigestAndSize(ctx context.Context, path string) (int64, string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, "", err
	}
	if !info.Mode().IsRegular() {
		return 0, "", errors.New("草稿导出目标不是普通文件")
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 32*1024)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return 0, "", err
		}
		n, rErr := f.Read(buf)
		if n > 0 {
			total += int64(n)
			_, _ = h.Write(buf[:n])
		}
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			return 0, "", rErr
		}
	}
	return total, hex.EncodeToString(h.Sum(nil)), nil
}

func verifySQLiteDraftExportManifestWithRoot(ctx context.Context, dataRoot, dbPath, manifestPath string) error {
	if strings.TrimSpace(manifestPath) == "" {
		return errors.New("草稿导出清单路径无效")
	}
	absManifest, err := filepath.Abs(strings.TrimSpace(manifestPath))
	if err != nil {
		return errors.New("草稿导出清单路径无效")
	}
	absManifest = filepath.Clean(absManifest)
	exportRoot := filepath.Dir(absManifest)
	if dataRoot != "" {
		if err := rejectExportPathInsideDataRoot(dataRoot, absManifest); err != nil {
			return err
		}
		if err := rejectExportPathInsideDataRoot(dataRoot, exportRoot); err != nil {
			return err
		}
	}
	if err := rejectSymlinkTree(exportRoot); err != nil {
		return err
	}
	mInfo, err := os.Lstat(absManifest)
	if err != nil {
		return fmt.Errorf("读取草稿导出清单失败: %w", err)
	}
	if !mInfo.Mode().IsRegular() || mInfo.Size() > 256*1024*1024 {
		return errors.New("草稿导出清单文件类型或大小无效")
	}

	conn, cleanupDB, hasDrafts, sysID, workEpoch, err := openDraftsReadOnlyDB(ctx, dbPath)
	if err != nil {
		return err
	}
	defer cleanupDB()

	mf, err := os.Open(absManifest)
	if err != nil {
		return fmt.Errorf("打开草稿导出清单失败: %w", err)
	}
	defer mf.Close()

	dec := json.NewDecoder(bufio.NewReaderSize(mf, 32*1024))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return errors.New("草稿导出清单 JSON 格式无效")
	}

	var gotSchema, gotSystemID, gotDigest string
	var gotWorkEpoch uint64
	var gotDraftCount int
	hasDraftCount := false
	hasItemsField := false

	const sqlPageSize = 128
	var sqlPage []rawDraftHeader
	sqlIdx := 0
	sqlCursor := ""
	sqlExhausted := !hasDrafts
	nextLiveDraft := func() (rawDraftHeader, bool, error) {
		if sqlIdx < len(sqlPage) {
			v := sqlPage[sqlIdx]
			sqlIdx++
			return v, true, nil
		}
		if sqlExhausted {
			return rawDraftHeader{}, false, nil
		}
		sqlPage = sqlPage[:0]
		sqlIdx = 0
		rows, qErr := conn.QueryContext(ctx, `SELECT d.id, d.revision, d.target, d.target_revision, d.kind, d.created, d.updated, d.payload
 FROM owner_drafts d WHERE d.id > ? ORDER BY d.id ASC LIMIT ?`, sqlCursor, sqlPageSize)
		if qErr != nil {
			return rawDraftHeader{}, false, qErr
		}
		for rows.Next() {
			var rd rawDraftHeader
			if sErr := rows.Scan(&rd.id, &rd.rev, &rd.target, &rd.targetRev, &rd.kindStr, &rd.created, &rd.updated, &rd.payload); sErr != nil {
				rows.Close()
				return rawDraftHeader{}, false, sErr
			}
			sqlCursor = rd.id
			sqlPage = append(sqlPage, rd)
		}
		if rErr := rows.Err(); rErr != nil {
			rows.Close()
			return rawDraftHeader{}, false, rErr
		}
		rows.Close()
		if len(sqlPage) < sqlPageSize {
			sqlExhausted = true
		}
		if len(sqlPage) == 0 {
			return rawDraftHeader{}, false, nil
		}
		v := sqlPage[0]
		sqlIdx = 1
		return v, true, nil
	}

	digestWriter := initDraftsDigestHasher(sysID, workEpoch)
	hasher := digestWriter.(interface{ Sum([]byte) []byte })
	seenItems := 0
	prevID := ""
	seenTopKeys := map[string]bool{}

	for dec.More() {
		kTok, kErr := dec.Token()
		if kErr != nil {
			return errors.New("草稿导出清单键解析失败")
		}
		key, ok := kTok.(string)
		if !ok {
			return errors.New("草稿导出清单键类型无效")
		}
		if seenTopKeys[key] {
			return fmt.Errorf("草稿导出清单包含重复顶层字段 %q", key)
		}
		seenTopKeys[key] = true
		switch key {
		case "schema":
			if err := dec.Decode(&gotSchema); err != nil {
				return err
			}
		case "system_id":
			if err := dec.Decode(&gotSystemID); err != nil {
				return err
			}
		case "owner_work_epoch":
			if err := dec.Decode(&gotWorkEpoch); err != nil {
				return err
			}
		case "draft_count":
			if err := dec.Decode(&gotDraftCount); err != nil {
				return err
			}
			hasDraftCount = true
		case "drafts_digest":
			if err := dec.Decode(&gotDigest); err != nil {
				return err
			}
		case "exported_at":
			var gotExportedAt string
			if err := dec.Decode(&gotExportedAt); err != nil {
				return err
			}
		case "items":
			hasItemsField = true
			arrStart, aErr := dec.Token()
			if aErr != nil || arrStart != json.Delim('[') {
				return errors.New("草稿导出清单 items 必须为数组")
			}
			for dec.More() {
				if err := ctx.Err(); err != nil {
					return err
				}
				var it DraftExportItem
				if err := dec.Decode(&it); err != nil {
					return fmt.Errorf("解析草稿导出项失败: %w", err)
				}
				if it.ID == "" || (seenItems > 0 && it.ID <= prevID) {
					return errors.New("草稿导出清单条目顺序无效或含重复草稿身份")
				}
				prevID = it.ID
				cleanRel := filepath.ToSlash(filepath.Clean(filepath.FromSlash(it.ContentFile)))
				if cleanRel == "" || strings.HasPrefix(cleanRel, "../") || cleanRel == ".." || filepath.IsAbs(it.ContentFile) || !strings.HasPrefix(cleanRel, "drafts/") {
					return fmt.Errorf("草稿导出文件路径非法: %q", it.ContentFile)
				}
				fPath := filepath.Join(exportRoot, filepath.FromSlash(cleanRel))
				if dataRoot != "" {
					if err := rejectExportPathInsideDataRoot(dataRoot, fPath); err != nil {
						return err
					}
				}
				live, hasLive, lErr := nextLiveDraft()
				if lErr != nil {
					return lErr
				}
				if !hasLive || live.id != it.ID || live.rev != it.Revision || live.target != it.TargetID ||
					live.targetRev != it.TargetRevision || domain.InformationKind(live.kindStr) != it.Kind ||
					live.created != it.CreatedAt || live.updated != it.UpdatedAt {
					return errors.New("导出草稿后库内草稿已发生新增、删除、修改或修订变化，拒绝丢弃未重新导出的草稿")
				}
				pMeta, pErr := readVerifiedDraftPayloadMeta(ctx, conn, live.payload)
				if pErr != nil {
					return pErr
				}
				liveBytes, liveSHA, bErr := streamDraftBodyFromSQLite(ctx, conn, live.payload, pMeta.contentBytes, pMeta.contentSHA256, nil)
				if bErr != nil {
					return bErr
				}
				liveCtxs, liveRels, liveSrc, dErr := readDraftDetails(ctx, conn, live.payload, pMeta.detailsBytes)
				if dErr != nil {
					return dErr
				}
				diskBytes, diskSHA, fErr := streamFileDigestAndSize(ctx, fPath)
				if fErr != nil {
					return fmt.Errorf("草稿导出文件缺失或无法读取 (%s): %w", it.ContentFile, fErr)
				}
				if it.ContentBytes != liveBytes || diskBytes != liveBytes || it.ContentSHA256 != liveSHA || diskSHA != liveSHA {
					return fmt.Errorf("草稿导出文件长度或正文摘要不匹配 (%s)", it.ContentFile)
				}
				liveDigestProbe := initDraftsDigestHasher(sysID, workEpoch)
				manifestDigestProbe := initDraftsDigestHasher(sysID, workEpoch)
				feedDraftDigestItem(liveDigestProbe, DraftExportItem{
					ID: live.id, Revision: live.rev, TargetID: live.target, TargetRevision: live.targetRev,
					Kind: domain.InformationKind(live.kindStr), UpdatedAt: live.updated, ContentSHA256: liveSHA,
					Contexts: liveCtxs, Relations: liveRels, Source: liveSrc,
				})
				feedDraftDigestItem(manifestDigestProbe, it)
				if hex.EncodeToString(liveDigestProbe.(interface{ Sum([]byte) []byte }).Sum(nil)) !=
					hex.EncodeToString(manifestDigestProbe.(interface{ Sum([]byte) []byte }).Sum(nil)) ||
					it.Source != liveSrc {
					return errors.New("草稿导出清单元数据与库内草稿不一致")
				}
				feedDraftDigestItem(digestWriter, it)
				seenItems++
			}
			if endTok, eErr := dec.Token(); eErr != nil || endTok != json.Delim(']') {
				return errors.New("草稿导出清单 items 结尾无效")
			}
		default:
			return fmt.Errorf("草稿导出清单包含未知顶层字段 %q", key)
		}
	}

	if endObj, endErr := dec.Token(); endErr != nil || endObj != json.Delim('}') {
		return errors.New("草稿导出清单根 JSON 对象未完整闭合")
	}
	var trailing any
	if extraErr := dec.Decode(&trailing); extraErr != io.EOF {
		return errors.New("草稿导出清单尾部包含多余或损坏内容")
	}

	if _, extraLive, lErr := nextLiveDraft(); lErr != nil {
		return lErr
	} else if extraLive {
		return errors.New("导出草稿清单未完整覆盖库内全部未发布草稿，拒绝丢弃")
	}

	if gotSchema != DraftExportManifestSchema {
		return errors.New("草稿导出清单 schema 无效")
	}
	computedDigest := hex.EncodeToString(hasher.Sum(nil))
	if !hasDraftCount || !hasItemsField || gotSystemID != sysID || gotWorkEpoch != workEpoch || gotDraftCount != seenItems || gotDigest != computedDigest {
		return errors.New("导出草稿后库内草稿已发生新增、修改或修订变化，拒绝丢弃未重新导出的草稿")
	}
	return nil
}
