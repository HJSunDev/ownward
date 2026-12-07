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
	CurrentDerivedSchema      = "ownward.derived/v5"
	CurrentDerivedLayout      = 1
	SupportedVectorDimensions = vectorDimensions // 512

	DerivedStateEmpty     = "empty"
	DerivedStatePopulated = "populated"
)

var (
	ErrNeedsExclusiveRecovery = errors.New("资料存在上次异常退出遗留的未恢复日志，需要经正式入口独占恢复")
	ErrDerivedRebuildRequired = errors.New("派生索引契约或向量空间已更新，请运行 ownward rebuild 从零重建派生索引")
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
		ControlSchemas:   []string{contract.ControlStateSchema, contract.UserControlStateSchema},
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
	if c.SQLiteFormat != CurrentSQLiteFormat {
		return fmt.Errorf("不支持的 SQLite 格式版本 %d", c.SQLiteFormat)
	}
	if c.AssetSchema != AssetSchemaV1 {
		return fmt.Errorf("不支持的资产契约 %q", c.AssetSchema)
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

func (c DataContract) CompatibilityDigest() string {
	schemas := append([]string(nil), c.ControlSchemas...)
	sort.Strings(schemas)
	canonical := struct {
		StorageFormat  string   `json:"storage_format"`
		SQLiteFormat   int      `json:"sqlite_format"`
		AssetSchema    string   `json:"asset_schema"`
		ControlSchemas []string `json:"control_schemas"`
		DerivedSchema  string   `json:"derived_schema"`
		DerivedLayout  int      `json:"derived_layout"`
		VectorSpace    string   `json:"vector_space"`
		VectorDims     int      `json:"vector_dimensions"`
	}{
		StorageFormat:  c.StorageFormat,
		SQLiteFormat:   c.SQLiteFormat,
		AssetSchema:    c.AssetSchema,
		ControlSchemas: schemas,
		DerivedSchema:  c.DerivedSchema,
		DerivedLayout:  c.DerivedLayout,
		VectorSpace:    c.VectorSpace,
		VectorDims:     c.VectorDimensions,
	}
	b, _ := json.Marshal(canonical)
	sum := sha256.Sum256(b)
	return "compat:" + hex.EncodeToString(sum[:16])
}

type StoreStamp struct {
	SystemID         string `json:"system_id,omitempty"`
	HasWriteSeq      bool   `json:"has_write_seq"`
	WriteSeq         uint64 `json:"write_seq"`
	BusinessWriteSeq uint64 `json:"business_write_seq"`
	AssetEpoch       uint64 `json:"asset_epoch"`
	ControlRevision  uint64 `json:"control_revision"`
	DeletionEpoch    uint64 `json:"deletion_epoch"`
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
	Root                   string                         `json:"root"`
	Kind                   DeploymentKind                 `json:"kind"`
	StoreID                string                         `json:"store_id,omitempty"`
	MarkerFormat           string                         `json:"marker_format,omitempty"`
	MarkerID               string                         `json:"marker_id,omitempty"`
	SQLiteFormat           int                            `json:"sqlite_format,omitempty"`
	PageSize               int                            `json:"page_size,omitempty"`
	AutoVacuum             int                            `json:"auto_vacuum,omitempty"`
	StructureValid         bool                           `json:"structure_valid"`
	StructureIssue         string                         `json:"structure_issue,omitempty"`
	HasStoreCompat         bool                           `json:"has_store_compat"`
	StoreCompat            map[string]string              `json:"store_compat,omitempty"`
	DerivedStateMode       string                         `json:"derived_state_mode,omitempty"`
	HasControl             bool                           `json:"has_control"`
	ControlState           contract.ControlState          `json:"-"`
	ControlSummary         *contract.PublicControlSummary `json:"control_state,omitempty"`
	HasAccessHeader        bool                           `json:"-"`
	AccessSystemID         string                         `json:"-"`
	ActiveGenerationID     string                         `json:"active_generation_id,omitempty"`
	ActiveVectorSpace      string                         `json:"active_vector_space,omitempty"`
	ActiveVectorDimensions int                            `json:"active_vector_dimensions,omitempty"`
	Generations            []GenerationInspect            `json:"generations,omitempty"`
	RegisteredRebuildGen   string                         `json:"registered_rebuild_gen,omitempty"`
	LiveAssetCount         int                            `json:"live_asset_count"`
	ArchivedAssetCount     int                            `json:"archived_asset_count"`
	OrganizationCount      int                            `json:"organization_count"`
	VectorCount            int                            `json:"vector_count"`
	HasPendingPurge        bool                           `json:"has_pending_purge"`
	HasUnfinishedInit      bool                           `json:"has_unfinished_init,omitempty"`
	Stamp                  StoreStamp                     `json:"stamp"`
}

type InspectOptions struct {
	LockHeld    bool
	LiveInspect func(context.Context, string) (DeploymentInspection, bool, error)
}

func isSQLiteReadonlyRecovery(err error) bool {
	if err == nil {
		return false
	}
	var sqliteErr interface{ Code() int }
	if errors.As(err, &sqliteErr) {
		switch sqliteErr.Code() {
		case 264, 776, 1288:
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
		return code == 5 || code == 6
	}
	return false
}

func isSQLiteDefiniteInvalidFile(err error) bool {
	if err == nil {
		return false
	}
	var sqliteErr interface{ Code() int }
	if errors.As(err, &sqliteErr) {
		code := sqliteErr.Code() & 255
		return code == 11 || code == 26
	}
	return false
}

// InspectDeployment inspects a data directory strictly read-only without
// modifying files, deleting .init.json, or creating copies.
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
	if _, _, hasUnpubRestore, uErr := findUnpublishedRestoreJournal(root); uErr != nil {
		return DeploymentInspection{}, uErr
	} else if hasUnpubRestore {
		out.Kind = DeploymentPendingRestore
		return out, nil
	}

	var pointer storagePointer
	pointerErr := readSmallJSON(filepath.Join(root, "storage.json"), &pointer)
	if errors.Is(pointerErr, os.ErrNotExist) {
		if _, initErr := os.Lstat(filepath.Join(root, ".init.json")); initErr == nil {
			out.Kind = DeploymentUnsupported
			out.HasUnfinishedInit = true
			out.StructureValid = false
			out.StructureIssue = "uninitialized_incomplete: 资料初始化上次未完成，需持独占锁重新打开以自动清理"
			return out, nil
		} else if !errors.Is(initErr, os.ErrNotExist) {
			return DeploymentInspection{}, initErr
		}
		if _, _, hasUnpubInit := findUnpublishedInitJournal(root); hasUnpubInit {
			out.Kind = DeploymentUnsupported
			out.HasUnfinishedInit = true
			out.StructureValid = false
			out.StructureIssue = "uninitialized_incomplete: 资料初始化上次未完成，需持独占锁重新打开以自动清理"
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
		out.StructureIssue = "资料目录非空但缺少活动存储指针，拒绝作为新库打开"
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
		if marker.Format != ActiveMarkerFormat || marker.ID != pointer.ID {
			out.StructureValid = false
			out.StructureIssue = "存储隔离标记与活动存储身份不一致"
			return out, nil
		}
	} else if !errors.Is(mErr, os.ErrNotExist) {
		out.StructureValid = false
		out.StructureIssue = fmt.Sprintf("隔离标记无效: %v", mErr)
		return out, nil
	} else {
		out.StructureValid = false
		out.StructureIssue = "缺少活动存储隔离标记"
		return out, nil
	}

	dbPath := filepath.Join(root, "stores", pointer.ID, "ownward.sqlite")
	if _, err := os.Stat(dbPath); err != nil {
		out.StructureValid = false
		out.StructureIssue = fmt.Sprintf("活动存储缺失: %v", err)
		return out, nil
	}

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

	if !locked && opt.LiveInspect != nil {
		if live, ok, err := opt.LiveInspect(ctx, root); err == nil && ok {
			live.MarkerFormat = out.MarkerFormat
			live.MarkerID = out.MarkerID
			return live, nil
		}
	}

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
	_, shmStatErr := os.Lstat(dbPath + "-shm")
	hadSHM := shmStatErr == nil
	slash := filepath.ToSlash(dbPath)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	u := url.URL{Scheme: "file", Path: slash, RawQuery: "mode=ro"}
	err = inspectSQLiteOnce(ctx, u.String(), &out)
	if !hadSHM {
		_ = os.Remove(dbPath + "-shm")
	}
	if err != nil {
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

func IsDefiniteInvalidSQLiteError(err error) bool {
	return isSQLiteDefiniteInvalidFile(err)
}

func (s *Store) InspectLiveStore(ctx context.Context, root string) (DeploymentInspection, error) {
	out := DeploymentInspection{
		Root:    filepath.Clean(root),
		Kind:    DeploymentSQLite,
		StoreID: s.storeID,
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
	var rawFormat string
	if err = q.QueryRowContext(ctx, "SELECT CAST(value AS TEXT) FROM store_meta WHERE key='format'").Scan(&rawFormat); err != nil {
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
	if out.SQLiteFormat != CurrentSQLiteFormat {
		out.StructureIssue = fmt.Sprintf("不支持的数据库格式版本 %d（要求 sqlite_format=%d）", out.SQLiteFormat, CurrentSQLiteFormat)
		return nil
	}
	if out.PageSize != 16384 || out.AutoVacuum != 2 {
		out.StructureIssue = fmt.Sprintf("数据库物理参数不匹配 (page_size=%d, auto_vacuum=%d)", out.PageSize, out.AutoVacuum)
		return nil
	}

	if shapeErr := verifySQLiteShape(ctx, q); shapeErr != nil {
		var si structureIssueError
		if errors.As(shapeErr, &si) {
			out.StructureIssue = si.msg
			return nil
		}
		return shapeErr
	}
	if out.StoreID != "" {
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
			out.StructureIssue = "存储副本身份与活动身份记录不匹配"
			return nil
		}
	}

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

	if tables["authority_header"] {
		var data []byte
		err := q.QueryRowContext(ctx, "SELECT data FROM authority_header WHERE singleton=1 AND length(data)<=524288").Scan(&data)
		if err == nil {
			cs, uErr := decodePersistedControlHeader(data)
			if uErr != nil {
				out.StructureIssue = fmt.Sprintf("权威控制头解析失败: %v", uErr)
				return nil
			}
			cs.ConfirmSecret = ""
			if vErr := cs.Validate(); vErr != nil {
				out.StructureIssue = fmt.Sprintf("权威控制头校验失败: %v", vErr)
				return nil
			}
			summary := cs.PublicSummary()
			out.HasControl = true
			out.ControlState = cs
			out.ControlSummary = &summary
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}

	if tables["access_header"] {
		var accSys string
		if err := q.QueryRowContext(ctx, "SELECT system FROM access_header WHERE singleton=1").Scan(&accSys); err == nil {
			out.HasAccessHeader = true
			out.AccessSystemID = strings.TrimSpace(accSys)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if out.HasControl && out.ControlState.InformationControl != nil && out.HasAccessHeader {
		ctrlSys := strings.TrimSpace(out.ControlState.InformationControl.SystemID)
		if ctrlSys != "" && out.AccessSystemID != "" && ctrlSys != out.AccessSystemID {
			out.StructureIssue = "权威控制头与访问控制头体系身份不一致"
			return nil
		}
	}

	if tables["rebuild_state"] {
		var rebuildGen string
		err := q.QueryRowContext(ctx, "SELECT generation FROM rebuild_state WHERE singleton=1").Scan(&rebuildGen)
		if err == nil {
			out.RegisteredRebuildGen = rebuildGen
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}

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

	if tables["live_assets"] {
		if err := q.QueryRowContext(ctx, "SELECT count(*) FROM live_assets").Scan(&out.LiveAssetCount); err != nil {
			return err
		}
	}
	if tables["searchable_assets"] {
		if err := q.QueryRowContext(ctx, "SELECT count(*) FROM searchable_assets WHERE lifecycle_state=1").Scan(&out.ArchivedAssetCount); err != nil {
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

	if tables["purge_operations"] {
		if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM purge_operations WHERE state='cleaning')").Scan(&out.HasPendingPurge); err != nil {
			return err
		}
	}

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

	if mode, ok := out.StoreCompat["derived_state_mode"]; ok {
		out.DerivedStateMode = mode
	} else if out.OrganizationCount == 0 && out.VectorCount == 0 && out.ActiveVectorSpace == "" {
		out.DerivedStateMode = DerivedStateEmpty
	} else {
		out.DerivedStateMode = DerivedStatePopulated
	}

	stamp, sErr := readStoreStampWithTables(ctx, q, tables)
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
		var sys string
		var cr, de int64
		if err := q.QueryRowContext(ctx, "SELECT system, revision, deletion_epoch FROM access_header WHERE singleton=1").Scan(&sys, &cr, &de); err == nil {
			st.SystemID = strings.TrimSpace(sys)
			st.ControlRevision = uint64(cr)
			st.DeletionEpoch = uint64(de)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return st, err
		}
	}
	var metaDel int64
	if err := q.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='deletion_epoch'").Scan(&metaDel); err == nil {
		if uint64(metaDel) > st.DeletionEpoch {
			st.DeletionEpoch = uint64(metaDel)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return st, err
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

func extractInspectedDataContract(ins DeploymentInspection, target DataContract) (DataContract, error) {
	src := DataContract{
		StorageFormat:    StorageFormatV1,
		SQLiteFormat:     ins.SQLiteFormat,
		MinSQLiteFormat:  MinSQLiteFormat,
		AssetSchema:      AssetSchemaV1,
		ControlSchemas:   target.ControlSchemas,
		DerivedSchema:    CurrentDerivedSchema,
		DerivedLayout:    CurrentDerivedLayout,
		VectorSpace:      ins.ActiveVectorSpace,
		VectorDimensions: ins.ActiveVectorDimensions,
	}
	if ins.HasStoreCompat {
		if val, ok := ins.StoreCompat["storage_format"]; ok && val != "" {
			src.StorageFormat = val
		}
		if val, ok := ins.StoreCompat["asset_schema"]; ok && val != "" {
			src.AssetSchema = val
		}
		if val, ok := ins.StoreCompat["vector_capability"]; ok && val != "" {
			src.VectorCapability = val
		}
		if val, ok := ins.StoreCompat["derived_schema"]; ok && val != "" {
			src.DerivedSchema = val
		}
		if val, ok := ins.StoreCompat["derived_layout"]; ok && val != "" {
			parsed, err := strconv.Atoi(val)
			if err != nil || parsed < 1 {
				return src, fmt.Errorf("资料库记录的派生布局代次无效：%q", val)
			}
			src.DerivedLayout = parsed
		}
	}
	return src, nil
}

func isCurrentDerivedContractQueryer(ctx context.Context, q queryer) (bool, error) {
	var ds string
	if e := q.QueryRowContext(ctx, "SELECT value FROM store_compat WHERE key='derived_schema'").Scan(&ds); e == nil {
		if strings.TrimSpace(ds) != "" && strings.TrimSpace(ds) != CurrentDerivedSchema {
			return false, nil
		}
	} else if !errors.Is(e, sql.ErrNoRows) {
		return false, e
	}
	var dl string
	if e := q.QueryRowContext(ctx, "SELECT value FROM store_compat WHERE key='derived_layout'").Scan(&dl); e == nil {
		if strings.TrimSpace(dl) != "" {
			parsed, pErr := strconv.Atoi(strings.TrimSpace(dl))
			if pErr != nil || parsed != CurrentDerivedLayout {
				return false, nil
			}
		}
	} else if !errors.Is(e, sql.ErrNoRows) {
		return false, e
	}
	return true, nil
}

// IsCurrentDerivedContract reports whether store_compat matches CurrentDerivedSchema
// and CurrentDerivedLayout so rebuild knows whether old organizations can be reused.
func (s *Store) IsCurrentDerivedContract(ctx context.Context) (bool, error) {
	var compatible bool
	err := s.view(ctx, func(q queryer) error {
		var e error
		compatible, e = isCurrentDerivedContractQueryer(ctx, q)
		return e
	})
	return compatible, err
}

// ValidateAuthoritativeStoreContract validates sqlite_format == 1 structure,
// control identity, storage_format, asset_schema, and upper derived_layout bound.
// Returns (needsDerivedRebuild=true, nil) when authoritative contracts are intact
// and only derived_schema, derived_layout (< target), or vector_space differ.
func ValidateAuthoritativeStoreContract(ins DeploymentInspection, target DataContract) (bool, error) {
	if err := target.Validate(); err != nil {
		return false, err
	}
	if !ins.StructureValid {
		if ins.StructureIssue != "" {
			return false, fmt.Errorf("资料库结构校验未通过：%s", ins.StructureIssue)
		}
		return false, errors.New("资料库结构无效，拒绝打开")
	}
	if ins.SQLiteFormat != CurrentSQLiteFormat {
		return false, fmt.Errorf("不支持的 SQLite 格式版本 %d（要求 sqlite_format=%d）", ins.SQLiteFormat, CurrentSQLiteFormat)
	}
	if !ins.HasControl {
		return false, errors.New("资料库缺少唯一的权威控制头记录，拒绝打开")
	}
	known := false
	for _, cs := range target.ControlSchemas {
		if ins.ControlState.Schema == cs {
			known = true
			break
		}
	}
	if !known {
		return false, fmt.Errorf("不支持的权威控制状态版本 %q", ins.ControlState.Schema)
	}
	if err := ins.ControlState.Validate(); err != nil {
		return false, err
	}
	if ins.ControlState.InformationControl == nil || strings.TrimSpace(ins.ControlState.InformationControl.SystemID) == "" {
		return false, errors.New("资料库权威控制头缺少体系身份")
	}
	sysID := strings.TrimSpace(ins.ControlState.InformationControl.SystemID)
	if !ins.HasAccessHeader || ins.AccessSystemID != sysID {
		return false, errors.New("资料库权威控制头与访问控制头体系身份不一致")
	}

	src, err := extractInspectedDataContract(ins, target)
	if err != nil {
		return false, err
	}
	if src.StorageFormat != target.StorageFormat || src.AssetSchema != target.AssetSchema {
		return false, fmt.Errorf("资料库权威契约与当前程序不兼容（storage=%s, asset=%s）", src.StorageFormat, src.AssetSchema)
	}
	if src.DerivedLayout > target.DerivedLayout {
		return false, fmt.Errorf("资料库派生布局代次（%d）高于当前程序支持上限（%d）", src.DerivedLayout, target.DerivedLayout)
	}

	switch ins.DerivedStateMode {
	case DerivedStateEmpty:
		if ins.OrganizationCount > 0 || ins.VectorCount > 0 || ins.ActiveVectorSpace != "" {
			return false, errors.New("资料库标记为空派生状态但仍含派生或向量数据，结构不一致")
		}
		if ins.HasStoreCompat {
			if _, hasDS := ins.StoreCompat["derived_schema"]; hasDS && src.DerivedSchema != target.DerivedSchema {
				return true, nil
			}
			if _, hasDL := ins.StoreCompat["derived_layout"]; hasDL && src.DerivedLayout < target.DerivedLayout {
				return true, nil
			}
		}
		return false, nil
	case DerivedStatePopulated:
		if target.VectorSpace == "" && (ins.ActiveVectorSpace != "" || ins.VectorCount > 0) {
			return false, errors.New("该资料库包含向量检索契约，不能以无向量的 basic 模式打开")
		}
		if src.DerivedSchema != target.DerivedSchema || src.DerivedLayout < target.DerivedLayout {
			return true, nil
		}
		if target.VectorSpace != "" && ins.ActiveVectorDimensions > 0 && target.VectorDimensions > 0 && ins.ActiveVectorDimensions != target.VectorDimensions {
			return true, nil
		}
		if target.VectorSpace != "" && ins.ActiveVectorSpace != "" && ins.ActiveVectorSpace != target.VectorSpace {
			return true, nil
		}
		return false, nil
	default:
		return false, fmt.Errorf("不支持的派生状态标记 %q", ins.DerivedStateMode)
	}
}
