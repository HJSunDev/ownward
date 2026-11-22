package boundedstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
)

const (
	StorageFormatV1           = storageFormat // "ownward.sqlite-storage/v1"
	CurrentSQLiteFormat       = schemaVersion // 1
	MinSQLiteFormat           = 1
	AssetSchemaV1             = "ownward.information/v1"
	OwnerWorkSchemaV1         = contract.OwnerWorkSchema
	CurrentDerivedSchema      = "ownward.derived/v5"
	CurrentDerivedLayout      = 1
	SupportedVectorDimensions = vectorDimensions // 512

	UpgradingMarkerFormat = "ownward.deployment-marker/upgrading-v1"
	DerivedStateEmpty     = "empty"
	DerivedStatePopulated = "populated"
)

var (
	ErrFormatUpgradeRequired  = errors.New("数据库物理格式需要显式升级")
	ErrNeedsExclusiveRecovery = errors.New("资料存在上次异常退出遗留的未恢复日志，需要经正式入口独占恢复或升级")
	ErrUpgradeIncomplete      = errors.New("资料升级尚未完成，请使用升级入口续接或取消")
)

const compatSchema = `
CREATE TABLE IF NOT EXISTS store_compat(
 key TEXT PRIMARY KEY,
 value TEXT NOT NULL
) WITHOUT ROWID;
INSERT OR IGNORE INTO store_meta VALUES('write_seq',0),('business_write_seq',0);
`

// DataContract is the durable compatibility contract decoupled from
// release-wide audit identities.
type DataContract struct {
	StorageFormat    string   `json:"storage_format"`
	SQLiteFormat     int      `json:"sqlite_format"`
	MinSQLiteFormat  int      `json:"min_sqlite_format"`
	AssetSchema      string   `json:"asset_schema"`
	ControlSchemas   []string `json:"control_schemas"`
	OwnerWorkSchema  string   `json:"owner_work_schema"`
	DerivedSchema    string   `json:"derived_schema"`
	DerivedLayout    int      `json:"derived_layout"`
	VectorCapability string   `json:"vector_capability,omitempty"`
	VectorSpace      string   `json:"vector_space,omitempty"`
	VectorDimensions int      `json:"vector_dimensions,omitempty"`
}

func CurrentDataContract(vectorCapability, vectorSpace string, vectorDimensions int) DataContract {
	return DataContract{
		StorageFormat:    StorageFormatV1,
		SQLiteFormat:     CurrentSQLiteFormat,
		MinSQLiteFormat:  MinSQLiteFormat,
		AssetSchema:      AssetSchemaV1,
		ControlSchemas:   []string{contract.ControlStateSchema, contract.UserControlStateSchema, contract.AccessControlStateSchema},
		OwnerWorkSchema:  OwnerWorkSchemaV1,
		DerivedSchema:    CurrentDerivedSchema,
		DerivedLayout:    CurrentDerivedLayout,
		VectorCapability: strings.TrimSpace(vectorCapability),
		VectorSpace:      strings.TrimSpace(vectorSpace),
		VectorDimensions: vectorDimensions,
	}
}

func (c DataContract) Validate() error {
	if c.StorageFormat != StorageFormatV1 {
		return fmt.Errorf("不支持的存储格式 %q", c.StorageFormat)
	}
	if c.SQLiteFormat < MinSQLiteFormat || c.SQLiteFormat > CurrentSQLiteFormat {
		return fmt.Errorf("不支持的 SQLite 格式版本 %d", c.SQLiteFormat)
	}
	if c.AssetSchema != AssetSchemaV1 {
		return fmt.Errorf("不支持的资产契约 %q", c.AssetSchema)
	}
	if c.OwnerWorkSchema != OwnerWorkSchemaV1 {
		return fmt.Errorf("不支持的私有文稿契约 %q", c.OwnerWorkSchema)
	}
	if c.DerivedSchema != CurrentDerivedSchema {
		return fmt.Errorf("不支持的派生契约 %q", c.DerivedSchema)
	}
	if c.DerivedLayout < 1 {
		return fmt.Errorf("无效的派生布局代次 %d", c.DerivedLayout)
	}
	if (c.VectorSpace == "") != (c.VectorDimensions == 0) {
		return errors.New("向量空间与维度声明不一致")
	}
	if c.VectorDimensions < 0 {
		return fmt.Errorf("无效的向量维度 %d", c.VectorDimensions)
	}
	return nil
}

// CompatibilityDigest returns a deterministic digest for wire compatibility
// checks (remote clients and compatible service upgrades).
func (c DataContract) CompatibilityDigest() string {
	schemas := append([]string(nil), c.ControlSchemas...)
	sort.Strings(schemas)
	canonical := struct {
		StorageFormat   string   `json:"storage_format"`
		SQLiteFormat    int      `json:"sqlite_format"`
		AssetSchema     string   `json:"asset_schema"`
		ControlSchemas  []string `json:"control_schemas"`
		OwnerWorkSchema string   `json:"owner_work_schema"`
		DerivedSchema   string   `json:"derived_schema"`
		DerivedLayout   int      `json:"derived_layout"`
		VectorSpace     string   `json:"vector_space"`
		VectorDims      int      `json:"vector_dimensions"`
	}{
		StorageFormat:   c.StorageFormat,
		SQLiteFormat:    c.SQLiteFormat,
		AssetSchema:     c.AssetSchema,
		ControlSchemas:  schemas,
		OwnerWorkSchema: c.OwnerWorkSchema,
		DerivedSchema:   c.DerivedSchema,
		DerivedLayout:   c.DerivedLayout,
		VectorSpace:     c.VectorSpace,
		VectorDims:      c.VectorDimensions,
	}
	b, _ := json.Marshal(canonical)
	sum := sha256.Sum256(b)
	return "compat:" + hex.EncodeToString(sum[:16])
}

// StoreStamp captures the complete committed state sequence of a store.
type StoreStamp struct {
	HasWriteSeq      bool   `json:"has_write_seq"`
	WriteSeq         uint64 `json:"write_seq"`
	BusinessWriteSeq uint64 `json:"business_write_seq"`
	AssetEpoch       uint64 `json:"asset_epoch"`
	ControlRevision  uint64 `json:"control_revision"`
	DeletionEpoch    uint64 `json:"deletion_epoch"`
	WorkRevision     uint64 `json:"work_revision"`
	DerivedEpoch     uint64 `json:"derived_epoch"`
	Generation       string `json:"generation,omitempty"`
}

type DeploymentKind string

const (
	DeploymentFresh          DeploymentKind = "fresh"
	DeploymentUnsupported    DeploymentKind = "unsupported"
	DeploymentPendingRestore DeploymentKind = "pending_restore"
	DeploymentSQLite         DeploymentKind = "sqlite"
)

type GenerationInspect struct {
	ID           string `json:"id"`
	Space        string `json:"space"`
	State        string `json:"state"`
	VectorCount  int    `json:"vector_count"`
	Dimensions   int    `json:"dimensions"`
	CorruptMixed bool   `json:"corrupt_mixed,omitempty"`
}

type DeploymentInspection struct {
	Root                   string                `json:"root"`
	Kind                   DeploymentKind        `json:"kind"`
	StoreID                string                `json:"store_id,omitempty"`
	MarkerFormat           string                `json:"marker_format,omitempty"`
	MarkerID               string                `json:"marker_id,omitempty"`
	SQLiteFormat           int                   `json:"sqlite_format,omitempty"`
	PendingFormatUpgrade   bool                  `json:"pending_format_upgrade,omitempty"`
	PageSize               int                   `json:"page_size,omitempty"`
	AutoVacuum             int                   `json:"auto_vacuum,omitempty"`
	StructureValid         bool                  `json:"structure_valid"`
	StructureIssue         string                `json:"structure_issue,omitempty"`
	HasStoreCompat         bool                  `json:"has_store_compat"`
	StoreCompat            map[string]string     `json:"store_compat,omitempty"`
	DerivedStateMode       string                `json:"derived_state_mode,omitempty"`
	HasControl             bool                  `json:"has_control"`
	ControlState           contract.ControlState `json:"control_state"`
	ActiveGenerationID     string                `json:"active_generation_id,omitempty"`
	ActiveVectorSpace      string                `json:"active_vector_space,omitempty"`
	ActiveVectorDimensions int                   `json:"active_vector_dimensions,omitempty"`
	Generations            []GenerationInspect   `json:"generations,omitempty"`
	RegisteredRebuildGen   string                `json:"registered_rebuild_gen,omitempty"`
	LiveAssetCount         int                   `json:"live_asset_count"`
	OrganizationCount      int                   `json:"organization_count"`
	VectorCount            int                   `json:"vector_count"`
	HasPendingForget       bool                  `json:"has_pending_forget"`
	ActiveUpgradeSessions  int                   `json:"active_upgrade_sessions"`
	Stamp                  StoreStamp            `json:"stamp"`
	HasUpgradeJournal      bool                  `json:"has_upgrade_journal"`
	UpgradeJournal         *UpgradeJournal       `json:"upgrade_journal,omitempty"`
}

type InspectOptions struct {
	LockHeld    bool
	LiveInspect func(context.Context, string) (DeploymentInspection, bool, error)
}

// validateControlHeader validates the split authority_header JSON stored in
// SQLite (where Principals/Operations/Cancelled live in authority_items).
func validateControlHeader(s contract.ControlState) error {
	if (s.Schema != contract.ControlStateSchema && s.Schema != contract.UserControlStateSchema && s.Schema != contract.AccessControlStateSchema) || s.Revision == 0 || strings.TrimSpace(s.ActiveComposition) == "" || strings.TrimSpace(s.ActiveKernelGeneration) == "" {
		return errors.New("权威控制头无效")
	}
	if s.InformationControl != nil {
		if s.Schema != contract.UserControlStateSchema && s.Schema != contract.AccessControlStateSchema {
			return errors.New("用户控制状态必须采用 v2 或 v3 契约")
		}
		if strings.TrimSpace(s.InformationControl.SystemID) == "" || strings.TrimSpace(s.InformationControl.OwnerID) == "" {
			return errors.New("权威控制头缺少体系或所有者身份")
		}
		if s.Schema == contract.AccessControlStateSchema {
			if s.Access == nil {
				return errors.New("跨地点控制状态缺失")
			}
			if err := s.Access.Validate(); err != nil {
				return err
			}
		} else if s.Access != nil {
			return errors.New("跨地点状态必须采用 v3 契约")
		}
		return nil
	}
	if s.Schema == contract.UserControlStateSchema || s.Schema == contract.AccessControlStateSchema || s.Access != nil {
		return errors.New("用户控制状态缺失")
	}
	return nil
}

func isSQLiteReadonlyRecovery(err error) bool {
	if err == nil {
		return false
	}
	var sqliteErr interface{ Code() int }
	if errors.As(err, &sqliteErr) {
		switch sqliteErr.Code() {
		case 264, 776, 1288: // SQLITE_READONLY_RECOVERY, SQLITE_READONLY_ROLLBACK, SQLITE_READONLY_CANTINIT
			return true
		}
	}
	msg := err.Error()
	return strings.Contains(msg, "READONLY_RECOVERY") ||
		strings.Contains(msg, "READONLY_ROLLBACK") ||
		strings.Contains(msg, "READONLY_CANTINIT")
}

func isSQLiteBusy(err error) bool {
	if err == nil {
		return false
	}
	var sqliteErr interface{ Code() int }
	if errors.As(err, &sqliteErr) {
		code := sqliteErr.Code() & 255
		return code == 5 || code == 6 // BUSY or LOCKED
	}
	return false
}

// isSQLiteDefiniteInvalidFile returns true ONLY when SQLite read the file bytes
// and positively determined it is corrupted or not a SQLite database (NOTADB=26,
// CORRUPT=11), never for BUSY/LOCKED, CANTOPEN, IOERR, or cancellation.
func isSQLiteDefiniteInvalidFile(err error) bool {
	if err == nil {
		return false
	}
	var sqliteErr interface{ Code() int }
	if errors.As(err, &sqliteErr) {
		code := sqliteErr.Code() & 255
		return code == 11 || code == 26 // SQLITE_CORRUPT or SQLITE_NOTADB
	}
	return false
}

// InspectDeployment inspects a data directory strictly read-only without
// upgrading SQLite format, modifying schema/run_epoch, or creating untracked
// temporary plaintext copies.
func InspectDeployment(ctx context.Context, root string, opts ...InspectOptions) (DeploymentInspection, error) {
	var opt InspectOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	if !filepath.IsAbs(root) {
		return DeploymentInspection{}, errors.New("资料路径必须为绝对路径")
	}
	root = filepath.Clean(root)
	out := DeploymentInspection{Root: root}

	if _, err := os.Lstat(filepath.Join(root, "restore.json")); err == nil {
		out.Kind = DeploymentPendingRestore
		return out, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return DeploymentInspection{}, err
	}

	if journal, jErr := ReadUpgradeJournal(root); jErr == nil {
		out.HasUpgradeJournal = true
		out.UpgradeJournal = &journal
	} else if !errors.Is(jErr, os.ErrNotExist) {
		out.Kind = DeploymentSQLite
		out.StructureValid = false
		out.StructureIssue = fmt.Sprintf("升级日志损坏: %v", jErr)
		return out, nil
	}

	var pointer storagePointer
	pointerErr := readSmallJSON(filepath.Join(root, "storage.json"), &pointer)
	if errors.Is(pointerErr, os.ErrNotExist) {
		if _, initErr := os.Lstat(filepath.Join(root, ".init.json")); initErr == nil {
			out.Kind = DeploymentFresh
			out.StructureValid = true
			return out, nil
		}
		blank, bErr := isBlankDeploymentRoot(root)
		if bErr != nil {
			return DeploymentInspection{}, fmt.Errorf("检查资料目录失败: %w", bErr)
		}
		if blank {
			out.Kind = DeploymentFresh
			out.StructureValid = true
			return out, nil
		}
		out.Kind = DeploymentUnsupported
		out.StructureValid = false
		out.StructureIssue = "资料目录非空但缺少首版活动存储指针，拒绝作为新库打开或隐式迁移"
		return out, nil
	}
	if pointerErr != nil {
		out.Kind = DeploymentSQLite
		out.StructureValid = false
		out.StructureIssue = fmt.Sprintf("活动存储指针无效: %v", pointerErr)
		return out, nil
	}

	out.Kind = DeploymentSQLite
	if pointer.Format != storageFormat || !validStoreID(pointer.ID) {
		out.StructureValid = false
		out.StructureIssue = "活动存储身份无效"
		return out, nil
	}
	out.StoreID = pointer.ID

	var marker storagePointer
	if mErr := readSmallJSON(filepath.Join(root, "assets", "manifest.json"), &marker); mErr == nil {
		out.MarkerFormat = marker.Format
		out.MarkerID = marker.ID
	} else if !errors.Is(mErr, os.ErrNotExist) {
		out.StructureValid = false
		out.StructureIssue = fmt.Sprintf("隔离标记无效: %v", mErr)
		return out, nil
	}

	if out.MarkerFormat != UpgradingMarkerFormat {
		if out.MarkerFormat != ActiveMarkerFormat || out.MarkerID != pointer.ID {
			out.StructureValid = false
			out.StructureIssue = "存储隔离标记与活动存储身份不一致"
			return out, nil
		}
	}

	dbPath := filepath.Join(root, "stores", pointer.ID, "ownward.sqlite")
	if _, err := os.Stat(dbPath); err != nil {
		out.StructureValid = false
		out.StructureIssue = fmt.Sprintf("活动存储缺失: %v", err)
		return out, nil
	}

	// Branch 1: Acquire non-blocking assets/.ownward.lock (or reuse LockHeld).
	var tempLock interface{ Close() error }
	locked := opt.LockHeld
	if !locked {
		lockPath := filepath.Join(root, "assets", ".ownward.lock")
		if _, statErr := os.Stat(filepath.Dir(lockPath)); statErr == nil {
			if l, err := LockDirectory(lockPath); err == nil {
				tempLock = l
				locked = true
				defer tempLock.Close()
			}
		}
	}

	// Branch 2: If lock is busy (live service running), prefer collaborative live inspect endpoint.
	if !locked && opt.LiveInspect != nil {
		if live, ok, err := opt.LiveInspect(ctx, root); err == nil && ok {
			live.HasUpgradeJournal = out.HasUpgradeJournal
			live.UpgradeJournal = out.UpgradeJournal
			live.MarkerFormat = out.MarkerFormat
			live.MarkerID = out.MarkerID
			return live, nil
		}
	}

	// Determine whether BOTH WAL and rollback journal are absent or 0 bytes while quiescent (safe for mode=ro&immutable=1).
	useImmutable := false
	if locked {
		walInfo, walErr := os.Stat(dbPath + "-wal")
		jrnlInfo, jrnlErr := os.Stat(dbPath + "-journal")
		noWAL := errors.Is(walErr, os.ErrNotExist) || (walErr == nil && walInfo.Size() == 0)
		noJrnl := errors.Is(jrnlErr, os.ErrNotExist) || (jrnlErr == nil && jrnlInfo.Size() == 0)
		if noWAL && noJrnl {
			useImmutable = true
		}
	}

	if err := inspectSQLiteFile(ctx, root, dbPath, pointer, useImmutable, &out); err != nil {
		if isSQLiteReadonlyRecovery(err) {
			return out, ErrNeedsExclusiveRecovery
		}
		return out, err
	}
	return out, nil
}

func inspectSQLiteFile(ctx context.Context, root, dbPath string, pointer storagePointer, immutable bool, out *DeploymentInspection) error {
	slash := filepath.ToSlash(dbPath)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	rawQuery := "mode=ro"
	if immutable {
		rawQuery = "mode=ro&immutable=1"
	}
	u := url.URL{Scheme: "file", Path: slash, RawQuery: rawQuery}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(time.Duration(attempt) * 150 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		err := inspectSQLiteOnce(ctx, u.String(), out)
		if err == nil {
			// Verify active storage pointer did not switch mid-inspection.
			var after storagePointer
			if pErr := readSmallJSON(filepath.Join(root, "storage.json"), &after); pErr != nil {
				return pErr
			}
			if after != pointer {
				return errors.New("资料正在切换，请重试")
			}
			return nil
		}
		lastErr = err
		if !isSQLiteBusy(err) {
			return err
		}
	}
	return lastErr
}

func inspectSQLiteOnce(ctx context.Context, dsn string, out *DeploymentInspection) error {
	db, err := sql.Open("sqlite", dsn)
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
	if _, err = conn.ExecContext(ctx, "PRAGMA query_only=ON; PRAGMA mmap_size=0; PRAGMA cache_size=-512; PRAGMA busy_timeout=1000;"); err != nil {
		return err
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return populateInspectionFromQueryer(ctx, tx, out)
}

// InspectStoreCopy performs a strictly read-only inspection (mode=ro,
// PRAGMA query_only=ON, zero locks, zero background maintenance) of a specific
// stores/<storeID>/ownward.sqlite copy. Used to verify recovery sources before
// rollback deletions (R14-1) and target SystemID during publishing resume (R14-5).
func InspectStoreCopy(ctx context.Context, root, storeID string) (DeploymentInspection, error) {
	if !validStoreID(storeID) {
		return DeploymentInspection{}, errors.New("存储副本身份无效")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return DeploymentInspection{}, err
	}
	dbPath := filepath.Join(absRoot, "stores", storeID, "ownward.sqlite")
	if _, err := os.Stat(dbPath); err != nil {
		return DeploymentInspection{}, fmt.Errorf("存储副本 %s 不存在或不可读: %w", storeID, err)
	}
	out := DeploymentInspection{
		Root:    absRoot,
		Kind:    DeploymentSQLite,
		StoreID: storeID,
	}
	slash := filepath.ToSlash(dbPath)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	u := url.URL{Scheme: "file", Path: slash, RawQuery: "mode=ro"}
	if err := inspectSQLiteOnce(ctx, u.String(), &out); err != nil {
		if isSQLiteReadonlyRecovery(err) {
			return out, ErrNeedsExclusiveRecovery
		}
		return out, err
	}
	if !out.StructureValid {
		if out.StructureIssue != "" {
			return out, errors.New(out.StructureIssue)
		}
		return out, fmt.Errorf("存储副本 %s 结构无效", storeID)
	}
	return out, nil
}

// IsDefiniteInvalidSQLiteError reports whether err is SQLITE_CORRUPT or SQLITE_NOTADB.
func IsDefiniteInvalidSQLiteError(err error) bool {
	return isSQLiteDefiniteInvalidFile(err)
}

// InspectStoreCopyAsSource performs a strictly read-only inspection (mode=ro,
// PRAGMA query_only=ON) of stores/<copyStoreID>/ownward.sqlite while validating
// its durable storage_migration ownership against expectedSourceID. Used right
// after CopyQuiescentStore recovers an isolated copy and strictly BEFORE
// SanitizeUpgradeTarget rewrites identity or contracts.
func InspectStoreCopyAsSource(ctx context.Context, root, copyStoreID, expectedSourceID string) (DeploymentInspection, error) {
	if !validStoreID(copyStoreID) || !validStoreID(expectedSourceID) {
		return DeploymentInspection{}, errors.New("存储副本或源存储身份无效")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return DeploymentInspection{}, err
	}
	dbPath := filepath.Join(absRoot, "stores", copyStoreID, "ownward.sqlite")
	if _, err := os.Stat(dbPath); err != nil {
		return DeploymentInspection{}, fmt.Errorf("存储副本 %s 不存在或不可读: %w", copyStoreID, err)
	}
	out := DeploymentInspection{
		Root:         absRoot,
		Kind:         DeploymentSQLite,
		StoreID:      expectedSourceID,
		MarkerFormat: ActiveMarkerFormat,
		MarkerID:     expectedSourceID,
	}
	slash := filepath.ToSlash(dbPath)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	u := url.URL{Scheme: "file", Path: slash, RawQuery: "mode=ro"}
	if err := inspectSQLiteOnce(ctx, u.String(), &out); err != nil {
		if isSQLiteReadonlyRecovery(err) {
			return out, ErrNeedsExclusiveRecovery
		}
		return out, err
	}
	return out, nil
}

// ReadStoreSystemID reads the authoritative SystemID of a specific store copy
// strictly read-only without mutating pointers, locks, or maintenance state.
func ReadStoreSystemID(ctx context.Context, root, storeID string) (string, error) {
	ins, err := InspectStoreCopy(ctx, root, storeID)
	if err != nil {
		return "", err
	}
	if !ins.HasControl || ins.ControlState.InformationControl == nil {
		return "", nil
	}
	return strings.TrimSpace(ins.ControlState.InformationControl.SystemID), nil
}

// InspectLiveStore produces a DeploymentInspection directly from an already-open
// Store's consistent reader connection (used by the collaborative live inspect endpoint).
func (s *Store) InspectLiveStore(ctx context.Context, root string) (DeploymentInspection, error) {
	out := DeploymentInspection{
		Root:    filepath.Clean(root),
		Kind:    DeploymentSQLite,
		StoreID: s.storeID,
	}
	if journal, err := ReadUpgradeJournal(out.Root); err == nil {
		out.HasUpgradeJournal = true
		out.UpgradeJournal = &journal
	}
	var marker storagePointer
	if err := readSmallJSON(filepath.Join(out.Root, "assets", "manifest.json"), &marker); err == nil {
		out.MarkerFormat = marker.Format
		out.MarkerID = marker.ID
	}
	err := s.view(ctx, func(q queryer) error {
		return populateInspectionFromQueryer(ctx, q, &out)
	})
	return out, err
}

// testBeforeInspectFormatReadHook is nil in production; used by cancellation
// tests to cancel ctx immediately before reading store_meta.format.
var testBeforeInspectFormatReadHook func()

func populateInspectionFromQueryer(ctx context.Context, q queryer, out *DeploymentInspection) error {
	out.StructureValid = false
	out.StructureIssue = ""

	if err := q.QueryRowContext(ctx, "PRAGMA page_size").Scan(&out.PageSize); err != nil {
		return err
	}
	if err := q.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&out.AutoVacuum); err != nil {
		return err
	}

	tables := map[string]bool{}
	rows, err := q.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type IN ('table','view')")
	if err != nil {
		return err
	}
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		tables[name] = true
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	if !tables["store_meta"] {
		out.StructureIssue = "缺少 store_meta 元数据表"
		return nil
	}
	if hook := testBeforeInspectFormatReadHook; hook != nil {
		hook()
	}
	var rawFormat string
	if err = q.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='format'").Scan(&rawFormat); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			out.StructureIssue = "缺少数据库格式版本"
			return nil
		}
		return err
	}
	parsedFormat, parseErr := strconv.Atoi(strings.TrimSpace(rawFormat))
	if parseErr != nil {
		out.StructureIssue = fmt.Sprintf("数据库格式版本无效: %q", rawFormat)
		return nil
	}
	out.SQLiteFormat = parsedFormat
	if out.SQLiteFormat < MinSQLiteFormat || out.SQLiteFormat > CurrentSQLiteFormat {
		out.StructureIssue = fmt.Sprintf("不支持的数据库格式版本 %d", out.SQLiteFormat)
		return nil
	}
	if out.PageSize != 16384 || out.AutoVacuum != 2 {
		out.StructureIssue = fmt.Sprintf("数据库物理参数不匹配 (page_size=%d, auto_vacuum=%d)", out.PageSize, out.AutoVacuum)
		return nil
	}

	if shapeErr := verifyFirstVersionSQLiteShape(ctx, q); shapeErr != nil {
		var si structureIssueError
		if errors.As(shapeErr, &si) {
			out.StructureIssue = si.msg
			return nil
		}
		return shapeErr
	}
	if out.StoreID != "" {
		if !tables["storage_migration"] {
			out.StructureIssue = "缺少活动身份记录表 storage_migration"
			return nil
		}
		var migCount, activated int
		var migID string
		if err := q.QueryRowContext(ctx, "SELECT count(*) FROM storage_migration").Scan(&migCount); err != nil {
			return err
		}
		if migCount != 1 {
			out.StructureIssue = "活动身份记录数量无效"
			return nil
		}
		if err := q.QueryRowContext(ctx, "SELECT id,activated FROM storage_migration LIMIT 1").Scan(&migID, &activated); err != nil {
			return err
		}
		if migID != out.StoreID || activated != 1 {
			out.StructureIssue = "存储副本身份与活动迁移记录不匹配"
			return nil
		}
	}

	// Read store_compat if present.
	out.StoreCompat = map[string]string{}
	if tables["store_compat"] {
		out.HasStoreCompat = true
		cRows, err := q.QueryContext(ctx, "SELECT key, value FROM store_compat")
		if err != nil {
			return err
		}
		for cRows.Next() {
			var k, v string
			if err = cRows.Scan(&k, &v); err != nil {
				cRows.Close()
				return err
			}
			out.StoreCompat[k] = v
		}
		if err = cRows.Err(); err != nil {
			cRows.Close()
			return err
		}
		cRows.Close()
	}

	// Read control state from authority_header.
	if tables["authority_header"] {
		var data []byte
		err := q.QueryRowContext(ctx, "SELECT data FROM authority_header WHERE singleton=1 AND length(data)<=524288").Scan(&data)
		if err == nil {
			var cs contract.ControlState
			if uErr := json.Unmarshal(data, &cs); uErr != nil {
				out.StructureIssue = fmt.Sprintf("权威控制头解析失败: %v", uErr)
				return nil
			}
			if vErr := validateControlHeader(cs); vErr != nil {
				out.StructureIssue = fmt.Sprintf("权威控制头校验失败: %v", vErr)
				return nil
			}
			out.HasControl = true
			out.ControlState = cs
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}

	// Read registered rebuild candidate generation if rebuild_state exists.
	if tables["rebuild_state"] {
		var rebuildGen string
		err := q.QueryRowContext(ctx, "SELECT generation FROM rebuild_state WHERE singleton=1").Scan(&rebuildGen)
		if err == nil {
			out.RegisteredRebuildGen = rebuildGen
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}

	// Active generation.
	if tables["derived_state"] && tables["generations"] {
		var activeGen, activeSpace string
		err = q.QueryRowContext(ctx, "SELECT g.id, g.space FROM derived_state d JOIN generations g ON g.id=d.generation WHERE d.singleton=1").Scan(&activeGen, &activeSpace)
		if err == nil {
			out.ActiveGenerationID = activeGen
			out.ActiveVectorSpace = activeSpace
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}

	// Counts.
	if tables["live_assets"] {
		if err := q.QueryRowContext(ctx, "SELECT count(*) FROM live_assets WHERE deleted=0").Scan(&out.LiveAssetCount); err != nil {
			return err
		}
	} else if tables["assets"] {
		if err := q.QueryRowContext(ctx, "SELECT count(*) FROM assets WHERE deleted=0").Scan(&out.LiveAssetCount); err != nil {
			return err
		}
	}
	if tables["organizations"] {
		if err := q.QueryRowContext(ctx, "SELECT count(*) FROM organizations WHERE state<>'retired'").Scan(&out.OrganizationCount); err != nil {
			return err
		}
	}
	if tables["vectors"] {
		if err := q.QueryRowContext(ctx, "SELECT count(*) FROM vectors").Scan(&out.VectorCount); err != nil {
			return err
		}
	}

	if tables["forget_operations"] {
		if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM forget_operations WHERE state='cleaning')").Scan(&out.HasPendingForget); err != nil {
			return err
		}
	}
	if tables["upgrade_sessions"] {
		if err := q.QueryRowContext(ctx, "SELECT count(*) FROM upgrade_sessions WHERE state='active'").Scan(&out.ActiveUpgradeSessions); err != nil {
			return err
		}
	}

	// Per-generation vector consistency validation (active, registered building, retired).
	var gens []GenerationInspect
	if tables["generations"] {
		gRows, err := q.QueryContext(ctx, "SELECT id, space, state FROM generations ORDER BY id")
		if err != nil {
			return err
		}
		for gRows.Next() {
			var g GenerationInspect
			if err = gRows.Scan(&g.ID, &g.Space, &g.State); err != nil {
				gRows.Close()
				return err
			}
			gens = append(gens, g)
		}
		if err = gRows.Err(); err != nil {
			gRows.Close()
			return err
		}
		gRows.Close()

		for i := range gens {
			g := &gens[i]
			if g.State == "retired" {
				continue
			}
			var vecCount, badVecs, badDelta, badBlocks int
			err := q.QueryRowContext(ctx, `SELECT
 count(*),
 coalesce(sum(CASE WHEN length(v.data)=0 OR length(v.data)>? OR length(v.digest)<>32 THEN 1 ELSE 0 END),0),
 (SELECT count(*) FROM vector_delta vd JOIN organizations o2 ON o2.id=vd.organization JOIN generations g2 ON g2.seq=o2.gen_id WHERE g2.id=? AND o2.state<>'retired' AND vd.space<>?),
 (SELECT count(*) FROM vector_members vm JOIN vector_blocks vb ON vb.id=vm.block JOIN organizations o3 ON o3.id=vm.organization JOIN generations g3 ON g3.seq=o3.gen_id WHERE g3.id=? AND o3.state<>'retired' AND vb.state='active' AND (vb.space<>? OR vb.dimensions<>?))
 FROM vectors v JOIN organizations o ON o.id=v.organization JOIN generations g ON g.seq=o.gen_id
 WHERE g.id=? AND o.state<>'retired'`,
				vectorDimensions*4+1, g.ID, g.Space, g.ID, g.Space, vectorDimensions, g.ID).Scan(&vecCount, &badVecs, &badDelta, &badBlocks)
			if err != nil {
				return err
			}
			g.VectorCount = vecCount
			if vecCount > 0 {
				g.Dimensions = vectorDimensions
				if badVecs > 0 || badDelta > 0 || badBlocks > 0 {
					g.CorruptMixed = true
					out.StructureIssue = fmt.Sprintf("世代 %s 内部向量空间或维度不一致", g.ID)
					return nil
				}
			}
			if g.ID == out.ActiveGenerationID {
				out.ActiveVectorDimensions = g.Dimensions
			}
		}
	}
	out.Generations = gens

	// DerivedStateMode: explicit in store_compat if present, otherwise strictly inferred from verified structure.
	if mode, ok := out.StoreCompat["derived_state_mode"]; ok {
		out.DerivedStateMode = mode
	} else if out.OrganizationCount == 0 && out.VectorCount == 0 && out.ActiveVectorSpace == "" {
		out.DerivedStateMode = DerivedStateEmpty
	} else {
		out.DerivedStateMode = DerivedStatePopulated
	}

	// Read StoreStamp (using already-verified table existence map so optional
	// tables absent in stripped/legacy layouts never mask real SQLite read errors).
	stampQ := q
	if wrap := testInspectStampQueryerHook; wrap != nil {
		stampQ = wrap(q)
	}
	stamp, sErr := readStoreStampWithTables(ctx, stampQ, tables)
	if sErr != nil {
		return sErr
	}
	out.Stamp = stamp
	if err := ctx.Err(); err != nil {
		return err
	}

	out.StructureValid = true
	return nil
}

// testInspectStampQueryerHook is nil in production; used by fault-injection tests
// to inject transient SQLite IOERR on specific stamp queries.
var testInspectStampQueryerHook func(queryer) queryer

func ReadStoreStamp(ctx context.Context, q queryer) (StoreStamp, error) {
	return readStoreStampWithTables(ctx, q, nil)
}

func readStoreStampWithTables(ctx context.Context, q queryer, knownTables map[string]bool) (StoreStamp, error) {
	var st StoreStamp
	var ws int64
	if err := q.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='write_seq'").Scan(&ws); err == nil {
		st.HasWriteSeq = true
		st.WriteSeq = uint64(ws)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return st, err
	}
	var bws int64
	if err := q.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='business_write_seq'").Scan(&bws); err == nil {
		st.BusinessWriteSeq = uint64(bws)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return st, err
	}
	var ae int64
	if err := q.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='asset_epoch'").Scan(&ae); err == nil {
		st.AssetEpoch = uint64(ae)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return st, err
	}
	var owe int64
	if err := q.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='owner_work_epoch'").Scan(&owe); err == nil {
		st.WorkRevision = uint64(owe)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return st, err
	}

	hasAccessHeader := false
	if knownTables != nil {
		hasAccessHeader = knownTables["access_header"]
	} else {
		var err error
		hasAccessHeader, err = tableExistsQueryer(ctx, q, "access_header")
		if err != nil {
			return st, err
		}
	}
	if hasAccessHeader {
		var cr, de int64
		if err := q.QueryRowContext(ctx, "SELECT revision, deletion_epoch FROM access_header WHERE singleton=1").Scan(&cr, &de); err == nil {
			st.ControlRevision = uint64(cr)
			st.DeletionEpoch = uint64(de)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return st, err
		}
	}

	hasDerivedState := false
	if knownTables != nil {
		hasDerivedState = knownTables["derived_state"]
	} else {
		var err error
		hasDerivedState, err = tableExistsQueryer(ctx, q, "derived_state")
		if err != nil {
			return st, err
		}
	}
	if hasDerivedState {
		var gen string
		var dep int64
		if err := q.QueryRowContext(ctx, "SELECT generation, epoch FROM derived_state WHERE singleton=1").Scan(&gen, &dep); err == nil {
			st.Generation = gen
			st.DerivedEpoch = uint64(dep)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return st, err
		}
	}
	return st, nil
}

// StoreStamp reads the current committed state stamp from an open Store.
func (s *Store) StoreStamp(ctx context.Context) (StoreStamp, error) {
	var st StoreStamp
	err := s.view(ctx, func(q queryer) error {
		var e error
		st, e = ReadStoreStamp(ctx, q)
		return e
	})
	return st, err
}

func writeStoreCompatTx(ctx context.Context, tx *sql.Tx, dc DataContract, derivedMode string) error {
	if _, err := tx.ExecContext(ctx, compatSchema); err != nil {
		return err
	}
	entries := map[string]string{
		"storage_format":     dc.StorageFormat,
		"asset_schema":       dc.AssetSchema,
		"owner_work_schema":  dc.OwnerWorkSchema,
		"derived_state_mode": derivedMode,
	}
	if derivedMode == DerivedStatePopulated {
		entries["derived_schema"] = dc.DerivedSchema
		entries["derived_layout"] = strconv.Itoa(dc.DerivedLayout)
		if dc.VectorCapability != "" {
			entries["vector_capability"] = dc.VectorCapability
		}
	}
	for k, v := range entries {
		if _, err := tx.ExecContext(ctx, "INSERT INTO store_compat(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", k, v); err != nil {
			return err
		}
	}
	if derivedMode == DerivedStateEmpty {
		if _, err := tx.ExecContext(ctx, "DELETE FROM store_compat WHERE key IN ('derived_schema','derived_layout','vector_capability')"); err != nil {
			return err
		}
	}
	return nil
}

// RecordStoreCompat persists the target DataContract into store_compat under
// audit sequence classification (without incrementing business_write_seq).
func (s *Store) RecordStoreCompat(ctx context.Context, dc DataContract) error {
	return s.write(withAuditSeq(ctx), func(tx *sql.Tx) error {
		var hasGen bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM derived_state WHERE singleton=1)").Scan(&hasGen); err != nil {
			return err
		}
		mode := DerivedStateEmpty
		if hasGen {
			mode = DerivedStatePopulated
		}
		return writeStoreCompatTx(ctx, tx, dc, mode)
	})
}

// VerifyQuiescentSessionActive inspects a quiescent source store strictly
// read-only (caller holds L3) to confirm that the exact (sessionID, fenceToken)
// is still active and was not revoked by a concurrent forget or cancel.
func VerifyQuiescentSessionActive(ctx context.Context, root, storeID, sessionID, fenceToken string) (bool, error) {
	if !filepath.IsAbs(root) || !validStoreID(storeID) || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(fenceToken) == "" {
		return false, nil
	}
	dbPath := filepath.Join(filepath.Clean(root), "stores", storeID, "ownward.sqlite")
	slash := filepath.ToSlash(dbPath)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	rawQuery := "mode=ro"
	if walInfo, walErr := os.Stat(dbPath + "-wal"); errors.Is(walErr, os.ErrNotExist) || (walErr == nil && walInfo.Size() == 0) {
		rawQuery = "mode=ro&immutable=1"
	}
	u := url.URL{Scheme: "file", Path: slash, RawQuery: rawQuery}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return false, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "PRAGMA query_only=ON; PRAGMA mmap_size=0; PRAGMA cache_size=-512; PRAGMA busy_timeout=1000;"); err != nil {
		return false, err
	}
	var state, storedFence string
	err = conn.QueryRowContext(ctx, "SELECT state,fence_token FROM upgrade_sessions WHERE id=?", sessionID).Scan(&state, &storedFence)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		if isSQLiteReadonlyRecovery(err) {
			return false, ErrNeedsExclusiveRecovery
		}
		return false, err
	}
	return state == "active" && storedFence == fenceToken, nil
}
