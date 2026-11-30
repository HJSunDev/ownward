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
	NewSystemID         bool
	DropDrafts          bool
	DraftExportManifest string
	DataContract        *DataContract
	InitialControl      *contract.ControlState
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
	revision := snapshot.ControlRevision
	if e = stripArchiveDerived(ctx, snapshot.Path); e != nil {
		return e
	}
	snapshot.SHA256, e = sourceDigest(ctx, snapshot.Path)
	if e != nil {
		return e
	}
	var id string
	if e = s.writer.QueryRowContext(ctx, "SELECT id FROM storage_migration WHERE activated=1").Scan(&id); e != nil {
		return e
	}
	if e = os.MkdirAll(filepath.Dir(destination), 0700); e != nil {
		return e
	}
	f, e := os.CreateTemp(filepath.Dir(destination), ".backup-*.tmp")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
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
	return s.write(workContext(ctx, controlWork), func(tx *sql.Tx) error {
		if e := management(ctx, tx); e != nil {
			return e
		}
		var current uint64
		if e := tx.QueryRowContext(ctx, "SELECT coalesce((SELECT revision FROM access_header WHERE singleton=1),0)").Scan(&current); e != nil {
			return e
		}
		if current != revision {
			return errors.New("备份期间控制状态已改变")
		}
		return os.Link(f.Name(), destination)
	})
}

func RestoreArchive(ctx context.Context, path, destination string, options Options) (contract.ControlState, error) {
	return RestoreArchiveWithOptions(ctx, path, destination, RestoreOptions{Options: options})
}

// RestoreArchiveWithOptions installs a verified backup into an empty deployment,
// enforcing owner_drafts prechecks, frozen/retired --new-system-id fork rules,
// and unconditional regeneration of (instance_id, confirm_secret).
func RestoreArchiveWithOptions(ctx context.Context, path, destination string, opts RestoreOptions) (contract.ControlState, error) {
	var zero contract.ControlState
	if !filepath.IsAbs(destination) || !filepath.IsAbs(path) {
		return zero, errors.New("恢复路径必须为绝对路径")
	}
	destination = filepath.Clean(destination)
	if blocked, reason, bErr := checkLegacyBlockingArtifacts(destination); bErr != nil {
		return zero, bErr
	} else if blocked {
		return zero, errors.New(reason)
	}
	if opts.Budget == nil {
		var err error
		opts.Budget, err = resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
		if err != nil {
			return zero, err
		}
	}
	if e := os.MkdirAll(filepath.Dir(destination), 0700); e != nil {
		return zero, e
	}
	stage, e := os.MkdirTemp(filepath.Dir(destination), ".storage-restore-*")
	if e != nil {
		return zero, e
	}
	defer os.RemoveAll(stage)

	meta, dbpath, e := extractArchiveToStage(ctx, path, stage)
	if e != nil {
		return zero, e
	}

	stageIns, iErr := InspectStoreCopy(ctx, stage, meta.ID)
	if iErr != nil {
		return zero, fmt.Errorf("校验备份数据库结构失败: %w", iErr)
	}
	if !stageIns.StructureValid {
		return zero, fmt.Errorf("备份数据库结构无效: %s", stageIns.StructureIssue)
	}
	if stageIns.LegacyFrozen || stageIns.LegacyRetired {
		if !opts.NewSystemID {
			return zero, errors.New("该备份源自已冻结或已退役体系，拒绝按原体系身份可写恢复；若需分叉为全新独立体系，请显式传入 --new-system-id")
		}
	}
	if stageIns.OwnerDraftCount > 0 {
		if !opts.DropDrafts || opts.DraftExportManifest == "" {
			return zero, fmt.Errorf("备份包含 %d 份未发布草稿；请先运行 `ownward export-drafts --archive %s --output <dir>` 导出草稿，再携带 `--drop-drafts --draft-export <manifest>` 恢复", stageIns.OwnerDraftCount, path)
		}
		if err := verifySQLiteDraftExportManifestWithRoot(ctx, destination, dbpath, opts.DraftExportManifest); err != nil {
			return zero, err
		}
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
	if srcDC, cErr := extractInspectedDataContract(stageIns, dc); cErr != nil {
		return zero, cErr
	} else if srcDC.StorageFormat != dc.StorageFormat || srcDC.AssetSchema != dc.AssetSchema || srcDC.DerivedSchema != dc.DerivedSchema || srcDC.DerivedLayout > dc.DerivedLayout {
		return zero, fmt.Errorf("备份数据库数据契约与当前程序不兼容（storage=%s, asset=%s, derived=%s）", srcDC.StorageFormat, srcDC.AssetSchema, srcDC.DerivedSchema)
	}

	if stageIns.SQLiteFormat == 1 {
		if err := convertSQLiteV1ToV2(ctx, dbpath, meta.ID, initial, dc, opts.Budget); err != nil {
			return zero, fmt.Errorf("升级备份 v1 存储结构至 v2 失败: %w", err)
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
		e = sanitizeRestoredStore(ctx, s, initial, opts.DataContract, opts.NewSystemID)
	}
	if e == nil {
		zero, e = (&ControlAuthority{s}).readControlState()
	}
	e = errors.Join(e, s.Close())
	if e != nil {
		return contract.ControlState{}, e
	}

	if _, jStatErr := os.Lstat(filepath.Join(destination, "restore.json")); errors.Is(jStatErr, os.ErrNotExist) {
		blank, bErr := isBlankDeploymentRoot(destination)
		if bErr != nil {
			return zero, bErr
		}
		if !blank {
			return zero, errors.New("恢复目标必须为空")
		}
	}
	if e = os.MkdirAll(filepath.Join(destination, "assets"), 0700); e != nil {
		return zero, e
	}
	lock, e := LockDirectory(filepath.Join(destination, "assets", ".ownward.lock"))
	if e != nil {
		return zero, e
	}
	defer lock.Close()

	journalPath := filepath.Join(destination, "restore.json")
	journal := struct {
		Archive     deploymentArchive `json:"archive"`
		NewSystemID bool              `json:"new_system_id,omitempty"`
	}{meta, opts.NewSystemID}
	previous := journal
	journalErr := readSmallJSON(journalPath, &previous)
	if journalErr == nil {
		if previous != journal {
			return zero, errors.New("恢复中的备份身份或参数不同")
		}
		if e = rejectSymlinkTree(filepath.Join(destination, "stores", meta.ID)); e != nil {
			return zero, e
		}
	} else if !errors.Is(journalErr, os.ErrNotExist) {
		return zero, journalErr
	} else {
		blank, bErr := isBlankDeploymentRoot(destination)
		if bErr != nil {
			return zero, bErr
		}
		if !blank {
			return zero, errors.New("恢复目标必须为空")
		}
		if e = writeDurableJSON(journalPath, journal); e != nil {
			return zero, e
		}
	}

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
	if e = os.Remove(journalPath); e != nil {
		return zero, e
	}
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

func sanitizeRestoredStore(ctx context.Context, s *Store, initial contract.ControlState, dc *DataContract, forkNewSystem bool) error {
	instID, err := newInstanceID()
	if err != nil {
		return err
	}
	confirmSecret, err := newSecretHex()
	if err != nil {
		return err
	}
	var forkedSysID string
	if forkNewSystem {
		forkedSysID, err = newSystemID()
		if err != nil {
			return err
		}
	}
	if err := s.write(withAuditSeq(ctx), func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, "DELETE FROM controlled_copies; DELETE FROM rebuild_state;"); e != nil {
			return e
		}
		// Clear uncommitted/declined proposals so cross-instance old proposals and codes never apply.
		if _, e := tx.ExecContext(ctx, "DELETE FROM forget_targets WHERE operation IN (SELECT id FROM forget_operations WHERE state IN ('proposed','declined','staging'))"); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "DELETE FROM forget_operations WHERE state IN ('proposed','declined','staging')"); e != nil {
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
		if aErr := tx.QueryRowContext(ctx, "SELECT system FROM access_header WHERE singleton=1").Scan(&accSys); aErr != nil && !errors.Is(aErr, sql.ErrNoRows) {
			return aErr
		}
		accSys = strings.TrimSpace(accSys)
		cs.Schema = contract.UserControlStateSchema
		cs.Access = nil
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
		cs.InformationControl.SystemID = strings.TrimSpace(cs.InformationControl.SystemID)
		if forkNewSystem {
			cs.InformationControl.SystemID = forkedSysID
			cs.InformationControl.DeletionRevision++
			cs.Revision = 1
			if _, e := tx.ExecContext(ctx, "DELETE FROM operation_receipts"); e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, "UPDATE store_meta SET value=value+1 WHERE key='operation_generation'"); e != nil {
				return e
			}
		} else {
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
					return errors.New("备份缺少权威控制体系身份，拒绝按原体系恢复；如需分叉请传入 --new-system-id")
				}
				sysID, sErr := newSystemID()
				if sErr != nil {
					return sErr
				}
				cs.InformationControl.SystemID = sysID
			}
			cs.Revision++
		}
		if _, e := tx.ExecContext(ctx, "INSERT INTO access_header(singleton,system,revision,deletion_epoch,stopping) VALUES(1,?,?,?,0) ON CONFLICT(singleton) DO UPDATE SET system=excluded.system,revision=excluded.revision,deletion_epoch=max(access_header.deletion_epoch,excluded.deletion_epoch),stopping=0",
			cs.InformationControl.SystemID, cs.Revision, cs.InformationControl.DeletionRevision); e != nil {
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
	options.DeferForgetCompletion = true
	options.DeferProbingMutations = true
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
