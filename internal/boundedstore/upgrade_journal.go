package boundedstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const UpgradeJournalSchema = "ownward.storage-upgrade/v1"

const (
	UpgradeModeExclusiveLegacy     = "exclusive_legacy"
	UpgradeModeCollaborativeOnline = "collaborative_online"
)

const (
	UpgradePhaseIsolating        = "isolating"
	UpgradePhaseCopying          = "copying"
	UpgradePhaseUpgrading        = "upgrading"
	UpgradePhasePrepared         = "prepared"
	UpgradePhaseCatchingUp       = "catching_up"
	UpgradePhaseVerifying        = "verifying"
	UpgradePhasePublishing       = "publishing"
	UpgradePhaseActivating       = "activating"
	UpgradePhaseAdmitting        = "admitting_handoff"
	UpgradePhaseActivated        = "activated"
	UpgradePhaseCommitting       = "committing"
	UpgradePhaseRollingBack      = "rolling_back"
	UpgradePhaseRestoringService = "restoring_service"
)

const (
	CopyRoleSourceRetained    = "source_retained"
	CopyRoleCandidate         = "candidate"
	CopyRoleFinalCatchup      = "final_catchup"
	CopyRoleRollbackCandidate = "rollback_candidate"
)

const (
	CopyStateAllocated = "allocated"
	CopyStateReady     = "ready"
	CopyStateActive    = "active"
	CopyStateDeleting  = "deleting"
	CopyStateDeleted   = "deleted"
)

const (
	RollbackStateRetained = "retained"
	RollbackStateDeleting = "deleting"
	RollbackStateDeleted  = "deleted"
)

const (
	EntryStateNotApplicable = "not_applicable"
	EntryStatePending       = "pending"
	EntryStateUpdated       = "updated"
)

// UpgradeJournal is the single durable state machine governing copy lifecycle,
// data switching, and program/service/entrypoint joint activation.
type UpgradeJournal struct {
	Schema                    string            `json:"schema"`
	ID                        string            `json:"id"`
	Mode                      string            `json:"mode"`
	Phase                     string            `json:"phase"`
	SourceID                  string            `json:"source_id"`
	TargetID                  string            `json:"target_id"`
	RollbackTargetID          string            `json:"rollback_target_id,omitempty"`
	SourceFormat              int               `json:"source_format"`
	TargetFormat              int               `json:"target_format"`
	SourceComposition         string            `json:"source_composition"`
	SourceKernelGeneration    string            `json:"source_kernel_generation"`
	SourceContract            DataContract      `json:"source_contract"`
	TargetComposition         string            `json:"target_composition"`
	TargetKernelGeneration    string            `json:"target_kernel_generation"`
	TargetContract            DataContract      `json:"target_contract"`
	Reasons                   []string          `json:"reasons,omitempty"`
	SessionID                 string            `json:"session_id,omitempty"`
	FenceToken                string            `json:"fence_token,omitempty"`
	SnapshotStamp             StoreStamp        `json:"snapshot_stamp"`
	SwitchBaselineBusinessSeq uint64            `json:"switch_baseline_business_seq,omitempty"`
	RollbackSourceState       string            `json:"rollback_source_state"`
	EntryState                string            `json:"entry_state"`
	KeepRollback              bool              `json:"keep_rollback"`
	Copies                    []UpgradeCopy     `json:"copies"`
	Activation                UpgradeActivation `json:"activation"`
	CreatedAt                 string            `json:"created_at"`
	UpdatedAt                 string            `json:"updated_at,omitempty"`
}

type UpgradeCopy struct {
	ID               string `json:"id"`
	Role             string `json:"role"`
	State            string `json:"state"`
	SessionID        string `json:"session_id,omitempty"`
	SHA256           string `json:"sha256,omitempty"`
	ReclaimID        string `json:"reclaim_id,omitempty"`
	BlockedSignature string `json:"blocked_signature,omitempty"`
}

type UpgradeActivation struct {
	Kind                      string            `json:"kind"` // "cli" | "desktop_install" | "managed_service"
	WasServiceRunning         bool              `json:"was_service_running,omitempty"`
	OldExecutable             string            `json:"old_executable,omitempty"`
	NewExecutable             string            `json:"new_executable,omitempty"`
	ServiceIdentity           string            `json:"service_identity,omitempty"`
	ProbePID                  int               `json:"probe_pid,omitempty"`
	ServiceHealthy            bool              `json:"service_healthy,omitempty"`
	Admitted                  bool              `json:"admitted,omitempty"`
	DesktopStatePath          string            `json:"desktop_state_path,omitempty"`
	OldDesktopState           json.RawMessage   `json:"old_desktop_state,omitempty"`
	NewDesktopState           json.RawMessage   `json:"new_desktop_state,omitempty"`
	PreexistingDesktopEntries []string          `json:"preexisting_desktop_entries,omitempty"`
	PreexistingDesktopBackups map[string][]byte `json:"preexisting_desktop_backups,omitempty"`
	ServiceRoot               string            `json:"service_root,omitempty"`
	OldServiceConfig          json.RawMessage   `json:"old_service_config,omitempty"`
}

func UpgradeJournalPath(root string) string {
	return filepath.Join(filepath.Clean(root), "upgrade.json")
}

func SessionLockPath(root, sessionID string) (string, error) {
	if !validStoreID(sessionID) {
		return "", errors.New("升级会话身份无效")
	}
	return filepath.Join(filepath.Clean(root), "runtime", "session-"+sessionID+".lock"), nil
}

func SessionRevokedPath(root, sessionID string) (string, error) {
	if !validStoreID(sessionID) {
		return "", errors.New("升级会话身份无效")
	}
	return filepath.Join(filepath.Clean(root), "runtime", "session-"+sessionID+".revoked"), nil
}

func (j UpgradeJournal) Validate() error {
	if j.Schema != UpgradeJournalSchema {
		return fmt.Errorf("不支持的升级日志格式 %q", j.Schema)
	}
	if !validStoreID(j.ID) {
		return errors.New("升级操作身份无效")
	}
	if !validStoreID(j.SourceID) {
		return errors.New("升级源存储身份无效")
	}
	if j.TargetID != "" && !validStoreID(j.TargetID) {
		return errors.New("升级目标存储身份无效")
	}
	if j.RollbackTargetID != "" && !validStoreID(j.RollbackTargetID) {
		return errors.New("回退目标存储身份无效")
	}
	if j.SessionID != "" && !validStoreID(j.SessionID) {
		return errors.New("升级会话身份无效")
	}
	for _, c := range j.Copies {
		if !validStoreID(c.ID) {
			return fmt.Errorf("升级副本身份无效: %q", c.ID)
		}
		if c.SessionID != "" && !validStoreID(c.SessionID) {
			return fmt.Errorf("升级副本会话身份无效: %q", c.SessionID)
		}
		if c.ReclaimID != "" && !validStoreID(c.ReclaimID) {
			return fmt.Errorf("升级副本回收凭据身份无效: %q", c.ReclaimID)
		}
	}
	return nil
}

func ReadUpgradeJournal(root string) (UpgradeJournal, error) {
	var j UpgradeJournal
	if err := readSmallJSON(UpgradeJournalPath(root), &j); err != nil {
		return UpgradeJournal{}, err
	}
	if err := j.Validate(); err != nil {
		return UpgradeJournal{}, err
	}
	return j, nil
}

func WriteUpgradeJournal(root string, j UpgradeJournal) error {
	if err := j.Validate(); err != nil {
		return err
	}
	j.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	return writeDurableJSON(UpgradeJournalPath(root), j)
}

func RemoveUpgradeJournal(root string) error {
	err := os.Remove(UpgradeJournalPath(root))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

const HandoverJournalSchema = "ownward.handover-activation/v1"

// HandoverJournal durably tracks a compatible zero-migration service/entrypoint
// handover so crashes or probe failures never strand a live probing service,
// leave mutated admission identity or partial entrypoints un-restored, or lose
// the original executable/config needed for rollback.
type HandoverJournal struct {
	Schema                   string            `json:"schema"`
	SourceComposition        string            `json:"source_composition,omitempty"`
	SourceKernelGeneration   string            `json:"source_kernel_generation,omitempty"`
	SourceHasStoreCompat     bool              `json:"source_has_store_compat,omitempty"`
	SourceStoreCompat        map[string]string `json:"source_store_compat,omitempty"`
	HasBaselineBusinessSeq   bool              `json:"has_baseline_business_seq,omitempty"`
	BaselineBusinessWriteSeq uint64            `json:"baseline_business_write_seq,omitempty"`
	TargetComposition        string            `json:"target_composition"`
	StoreID                  string            `json:"store_id"`
	Phase                    string            `json:"phase"` // "switching" | "probing" | "entry_updating" | "entry_updated" | "admitting_handoff" | "rolling_back" | "restoring_service"
	StoreTouched             bool              `json:"store_touched,omitempty"`
	EntryDirty               bool              `json:"entry_dirty,omitempty"`
	EntryUpdated             bool              `json:"entry_updated,omitempty"`
	TargetAdmitted           bool              `json:"target_admitted,omitempty"`
	Activation               UpgradeActivation `json:"activation"`
	CreatedAt                string            `json:"created_at"`
	UpdatedAt                string            `json:"updated_at,omitempty"`
}

func HandoverJournalPath(root string) string {
	return filepath.Join(filepath.Clean(root), "runtime", "handover.json")
}

func ReadHandoverJournal(root string) (HandoverJournal, error) {
	var h HandoverJournal
	if err := readSmallJSON(HandoverJournalPath(root), &h); err != nil {
		return HandoverJournal{}, err
	}
	if h.Schema != HandoverJournalSchema {
		return HandoverJournal{}, fmt.Errorf("不支持的切换日志格式 %q", h.Schema)
	}
	return h, nil
}

func WriteHandoverJournal(root string, h HandoverJournal) error {
	if h.Schema == "" {
		h.Schema = HandoverJournalSchema
	}
	if err := os.MkdirAll(filepath.Dir(HandoverJournalPath(root)), 0o700); err != nil {
		return err
	}
	h.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	return writeDurableJSON(HandoverJournalPath(root), h)
}

func RemoveHandoverJournal(root string) error {
	err := os.Remove(HandoverJournalPath(root))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// RecordDirectHandoverAdmitted persists an audit-only marker (never advancing
// business_write_seq) proving that serviceIdentity flipped admitting=true on
// this store during a compatible zero-migration handover. This lets a retry
// reconcile forward cleanly even if the HTTP /admit response was lost and the
// target service subsequently exited with zero business writes.
func (s *Store) RecordDirectHandoverAdmitted(ctx context.Context, serviceIdentity string) error {
	if strings.TrimSpace(serviceIdentity) == "" {
		return nil
	}
	return s.write(withAuditSeq(ctx), func(tx *sql.Tx) error {
		_, e1 := tx.ExecContext(ctx, "INSERT INTO store_compat(key,value) VALUES('last_handover_service',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", serviceIdentity)
		_, e2 := tx.ExecContext(ctx, "INSERT INTO store_compat(key,value) VALUES('last_handover_admitted','true') ON CONFLICT(key) DO UPDATE SET value='true'")
		return errors.Join(e1, e2)
	})
}

// AdmitDirectHandover atomically serializes compatible zero-migration admission
// under upgradeJournalMu: validates target/service identity, honors cancellation
// strictly BEFORE gate flip, runs flipAndPublish, and then completes post-flip
// server obligations (durable audit marker + admitted maintenance activation)
// independent of transient client request disconnects (R14-3).
func (s *Store) AdmitDirectHandover(ctx context.Context, targetStoreID, serviceIdentity, expectedServiceIdentity string, flipAndPublish func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if expectedServiceIdentity != "" && serviceIdentity != "" && serviceIdentity != expectedServiceIdentity {
		return errors.New("service identity mismatch")
	}
	if targetStoreID != "" && s.StoreID() != "" && targetStoreID != s.StoreID() {
		return errors.New("target store mismatch")
	}
	admitSvc := strings.TrimSpace(serviceIdentity)
	if admitSvc == "" {
		admitSvc = expectedServiceIdentity
	}
	flipped := false
	defer func() {
		if flipped {
			// Once the live business gate has opened, admitted maintenance and
			// upper-layer product cleanup MUST ALWAYS be activated even if
			// subsequent persistence returns an error.
			s.EnableForgetCompletion()
		}
	}()
	s.upgradeJournalMu.Lock()
	defer s.upgradeJournalMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if flipAndPublish != nil {
		if err := flipAndPublish(); err != nil {
			return err
		}
	}
	flipped = true
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return s.RecordDirectHandoverAdmitted(commitCtx, admitSvc)
}

// ClearDirectHandoverAdmitted clears any prior direct-handover admission marker
// before starting a new target probing service so stale receipts from earlier
// handovers can never be confused with the current attempt.
func (s *Store) ClearDirectHandoverAdmitted(ctx context.Context) error {
	return s.write(withAuditSeq(ctx), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM store_compat WHERE key IN ('last_handover_service','last_handover_admitted')")
		return err
	})
}

// RegisterCopy records a copy ID with State="allocated" (monotonically never
// downgrading a deleted copy). Must be persisted BEFORE MkdirAll.
func (j *UpgradeJournal) RegisterCopy(copyItem UpgradeCopy) error {
	if !validStoreID(copyItem.ID) {
		return errors.New("副本身份无效")
	}
	for i := range j.Copies {
		if j.Copies[i].ID == copyItem.ID {
			if j.Copies[i].State == CopyStateDeleted {
				return errors.New("拒绝复活已删除的副本记录")
			}
			if copyItem.Role != "" {
				j.Copies[i].Role = copyItem.Role
			}
			if copyItem.State != "" {
				j.Copies[i].State = copyItem.State
			}
			if copyItem.SessionID != "" {
				j.Copies[i].SessionID = copyItem.SessionID
			}
			if copyItem.SHA256 != "" {
				j.Copies[i].SHA256 = copyItem.SHA256
			}
			return nil
		}
	}
	if copyItem.State == "" {
		copyItem.State = CopyStateAllocated
	}
	j.Copies = append(j.Copies, copyItem)
	return nil
}

// SetCopyState updates an existing copy state monotonically (deleted is terminal,
// and cannot be entered while a ReclaimID directory is still pending).
func (j *UpgradeJournal) SetCopyState(id, state string) {
	for i := range j.Copies {
		if j.Copies[i].ID == id {
			if j.Copies[i].State == CopyStateDeleted {
				return
			}
			if state == CopyStateDeleted && j.Copies[i].ReclaimID != "" {
				return
			}
			j.Copies[i].State = state
			return
		}
	}
}

// MarkCopyVerifiedDeleted transitions copy id to CopyStateDeleted ONLY after
// confirming that no pending ReclaimID takeover remains AND stores/<id> is
// physically absent on disk.
func (j *UpgradeJournal) MarkCopyVerifiedDeleted(root, activeStoreID, id string) error {
	cleanRoot := filepath.Clean(root)
	if id == activeStoreID {
		return errors.New("拒绝将活动存储标记为已删除")
	}
	for i := range j.Copies {
		if j.Copies[i].ID != id {
			continue
		}
		if j.Copies[i].ReclaimID != "" {
			return fmt.Errorf("存储副本 %s 仍有待回收目录 %s，拒绝标记已删除", id, j.Copies[i].ReclaimID)
		}
		if _, err := os.Stat(filepath.Join(cleanRoot, "stores", id)); !errors.Is(err, os.ErrNotExist) {
			if err == nil {
				return fmt.Errorf("存储副本 %s 仍在磁盘上，拒绝标记已删除", id)
			}
			return err
		}
		j.Copies[i].State = CopyStateDeleted
		j.Copies[i].BlockedSignature = ""
		return nil
	}
	return nil
}

func (j *UpgradeJournal) SetCopySHA256(id, digest string) {
	for i := range j.Copies {
		if j.Copies[i].ID == id {
			j.Copies[i].SHA256 = digest
			return
		}
	}
}

// FindCopy returns the current UpgradeCopy metadata for id if present.
func (j UpgradeJournal) FindCopy(id string) (UpgradeCopy, bool) {
	for i := range j.Copies {
		if j.Copies[i].ID == id {
			return j.Copies[i], true
		}
	}
	return UpgradeCopy{}, false
}

// RemoveCopyEntry removes an ephemeral verification probe copy from j.Copies
// ONLY AFTER DeleteStoreCopyDir has confirmed its physical directory is absent.
func (j *UpgradeJournal) RemoveCopyEntry(id string) {
	for i := range j.Copies {
		if j.Copies[i].ID == id {
			j.Copies = append(j.Copies[:i], j.Copies[i+1:]...)
			return
		}
	}
}

// ClaimCopyReclaimID atomically claims a unique 48-hex reclaim directory ID for
// a verified retained source copy (compare-and-swap: if ReclaimID was already
// claimed by an earlier or concurrent attempt, returns the existing ReclaimID
// without overwriting it).
func (j *UpgradeJournal) ClaimCopyReclaimID(id, proposedReclaimID string) (string, error) {
	if !validStoreID(proposedReclaimID) {
		return "", fmt.Errorf("无效的回收凭据身份 %q", proposedReclaimID)
	}
	for i := range j.Copies {
		if j.Copies[i].ID != id {
			continue
		}
		if j.Copies[i].State == CopyStateDeleted {
			return "", nil
		}
		if j.Copies[i].ReclaimID != "" {
			return j.Copies[i].ReclaimID, nil
		}
		j.Copies[i].ReclaimID = proposedReclaimID
		j.Copies[i].BlockedSignature = ""
		return proposedReclaimID, nil
	}
	return "", fmt.Errorf("未找到待回收副本记录 %s", id)
}

// ClearCopyReclaimIDMatch clears ReclaimID ONLY if it still matches expectedReclaimID,
// refusing to clobber a distinct active reclaim capability.
func (j *UpgradeJournal) ClearCopyReclaimIDMatch(id, expectedReclaimID string) error {
	for i := range j.Copies {
		if j.Copies[i].ID != id {
			continue
		}
		if j.Copies[i].ReclaimID == "" {
			return nil
		}
		if j.Copies[i].ReclaimID != expectedReclaimID {
			return fmt.Errorf("副本 %s 回收凭据已变更为 %s（原预期 %s），拒绝覆盖", id, j.Copies[i].ReclaimID, expectedReclaimID)
		}
		j.Copies[i].ReclaimID = ""
		return nil
	}
	return nil
}

// SetCopyReclaimID sets an initial ReclaimID when empty (test/fixture helper;
// never overwrites an existing non-empty ReclaimID).
func (j *UpgradeJournal) SetCopyReclaimID(id, reclaimID string) {
	for i := range j.Copies {
		if j.Copies[i].ID == id {
			if reclaimID == "" {
				j.Copies[i].ReclaimID = ""
				return
			}
			if j.Copies[i].ReclaimID == "" {
				j.Copies[i].ReclaimID = reclaimID
				j.Copies[i].BlockedSignature = ""
			}
			return
		}
	}
}

// SetCopyBlockedSignature records the directory metadata signature ONLY when no
// ReclaimID takeover is active and structural/ownership verification positively
// proved disqualification (never for transient BUSY/lock/IO errors).
func (j *UpgradeJournal) SetCopyBlockedSignature(id, signature string) {
	for i := range j.Copies {
		if j.Copies[i].ID == id {
			if j.Copies[i].ReclaimID != "" {
				return
			}
			j.Copies[i].BlockedSignature = signature
			return
		}
	}
}

// AllPendingCopiesBlockedUnchanged returns true when there is at least one
// un-deleted non-active copy in j.Copies AND every un-deleted non-active copy
// has no pending ReclaimID takeover and has a non-empty BlockedSignature matching
// the current on-disk directory metadata signature (zero SQLite reads, zero copies).
func (j UpgradeJournal) AllPendingCopiesBlockedUnchanged(root, activeStoreID string) bool {
	cleanRoot := filepath.Clean(root)
	hasPending := false
	for _, c := range j.Copies {
		if c.ID == activeStoreID || c.State == CopyStateDeleted {
			continue
		}
		hasPending = true
		if c.ReclaimID != "" || c.BlockedSignature == "" {
			return false
		}
		sig, err := computeDirMetadataSignature(filepath.Join(cleanRoot, "stores", c.ID))
		if err != nil || sig != c.BlockedSignature {
			return false
		}
	}
	return hasPending
}

func (j UpgradeJournal) AllNonActiveCopiesDeleted(activeStoreID string) bool {
	for _, c := range j.Copies {
		if c.ID == activeStoreID {
			continue
		}
		if c.State != CopyStateDeleted || c.ReclaimID != "" {
			return false
		}
	}
	return true
}

// CanDeleteJournal enforces the single terminal journal-deletion rule:
//   - For post-switch journals (activeStoreID == TargetID): Admitted && EntryState != pending && all non-active Copies deleted.
//   - For pre-switch cancelled/revoked journals (activeStoreID == SourceID): EntryState != pending && all non-active Copies deleted.
func (j UpgradeJournal) CanDeleteJournal(activeStoreID string) bool {
	if !j.AllNonActiveCopiesDeleted(activeStoreID) {
		return false
	}
	if j.EntryState == EntryStatePending {
		return false
	}
	if activeStoreID == j.TargetID && !j.Activation.Admitted {
		return false
	}
	return true
}

// DeleteStoreCopyDir strictly validates storeID != activeStoreID, 48-hex ID,
// same stores/ parent, no symlink traversal, removes the directory, and
// confirms os.Stat returns ErrNotExist.
func DeleteStoreCopyDir(root, activeStoreID, targetCopyID string) error {
	if !filepath.IsAbs(root) {
		return errors.New("资料路径必须为绝对路径")
	}
	if !validStoreID(targetCopyID) {
		return fmt.Errorf("拒绝删除非法存储身份 %q", targetCopyID)
	}
	if targetCopyID == activeStoreID {
		return errors.New("拒绝删除当前活动存储")
	}
	target := filepath.Join(filepath.Clean(root), "stores", targetCopyID)
	if err := rejectSymlinkTree(target); err != nil {
		return err
	}
	if err := os.RemoveAll(target); err != nil {
		return err
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return fmt.Errorf("存储副本 %s 未能物理删除", targetCopyID)
		}
		return err
	}
	return nil
}

// StoreID returns the store's active 48-hex deployment ID if known.
func (s *Store) StoreID() string { return s.storeID }

// RootDir returns the deployment root directory if opened via OpenDeployment.
func (s *Store) RootDir() string { return s.root }

// UpgradeSessionInfo describes a registered Regime B online preparation session.
type UpgradeSessionInfo struct {
	SessionID         string     `json:"session_id"`
	TargetStoreID     string     `json:"target_store_id"`
	FenceToken        string     `json:"fence_token"`
	SnapshotStamp     StoreStamp `json:"snapshot_stamp"`
	InitialCopySHA256 string     `json:"initial_copy_sha256"`
}

// StartUpgradeSession runs on a live Regime B source service:
// 1. Takes a controlled snapshot via Store.Snapshot (protected by controlled_copies & freezeCopy).
// 2. Allocates a target candidate store ID and durably registers it in upgrade.json.Copies (State=allocated) BEFORE MkdirAll.
// 3. Records active upgrade_sessions row in SQLite and installs the verified snapshot into stores/<cand-id>/ownward.sqlite.
// 4. Advances upgrade.json to Phase="upgrading" and returns session details.
func (s *Store) StartUpgradeSession(ctx context.Context, req UpgradeJournal) (UpgradeSessionInfo, error) {
	if s.root == "" || !validStoreID(s.storeID) {
		return UpgradeSessionInfo{}, errors.New("当前存储不支持在线升级会话")
	}
	if req.TargetComposition == "" || req.TargetKernelGeneration == "" {
		return UpgradeSessionInfo{}, errors.New("升级会话缺少目标组合身份")
	}
	sessionID, err := newID()
	if err != nil {
		return UpgradeSessionInfo{}, err
	}
	candID, err := newID()
	if err != nil {
		return UpgradeSessionInfo{}, err
	}
	fenceToken, err := newID()
	if err != nil {
		return UpgradeSessionInfo{}, err
	}
	opID := req.ID
	if !validStoreID(opID) {
		opID, err = newID()
		if err != nil {
			return UpgradeSessionInfo{}, err
		}
	}

	// Step 1: Take consistent source snapshot under existing controlled_copies protection.
	snap, err := s.Snapshot(ctx)
	if err != nil {
		return UpgradeSessionInfo{}, err
	}
	copyID := strings.TrimSuffix(filepath.Base(snap.Path), ".sqlite")
	defer func() {
		s.releaseTemporaryCopy(ctx, copyID, false)
	}()

	// Step 1.5: Acquire external L4 BEFORE registering upgrade.json / upgrade_sessions
	// or creating stores/<cand-id>, and hold L4 across the entire initial copy and any
	// revocation cleanup! This strictly serializes initial candidate creation against
	// cleanUpgradeCopiesForForget (lock order: workAdmission -> maintenanceBatch -> L4 -> upgradeJournalMu -> writeMu),
	// making it impossible for a late creator to materialize files after forget marked them deleted!
	if err := os.MkdirAll(filepath.Join(s.root, "runtime"), 0o700); err != nil {
		return UpgradeSessionInfo{}, err
	}
	lockPath, err := SessionLockPath(s.root, sessionID)
	if err != nil {
		return UpgradeSessionInfo{}, err
	}
	l4, err := LockDirectory(lockPath)
	if err != nil {
		return UpgradeSessionInfo{}, fmt.Errorf("获取升级会话初始化锁失败: %w", err)
	}
	defer func() {
		if l4 != nil {
			_ = l4.Close()
		}
	}()

	// Step 2: Under short upgradeJournalMu (while holding L4), verify no conflicting upgrade and register Copies[cand] BEFORE MkdirAll.
	s.upgradeJournalMu.Lock()
	if existing, jErr := ReadUpgradeJournal(s.root); jErr == nil {
		s.upgradeJournalMu.Unlock()
		return UpgradeSessionInfo{}, fmt.Errorf("已有未完成的升级操作 %s (%s)，请先续接、提交或取消", existing.ID, existing.Phase)
	} else if !errors.Is(jErr, os.ErrNotExist) {
		s.upgradeJournalMu.Unlock()
		return UpgradeSessionInfo{}, jErr
	}

	journal := req
	journal.Schema = UpgradeJournalSchema
	journal.ID = opID
	journal.Mode = UpgradeModeCollaborativeOnline
	journal.Phase = UpgradePhaseCopying
	journal.SourceID = s.storeID
	journal.TargetID = candID
	journal.SessionID = sessionID
	journal.FenceToken = fenceToken
	journal.SnapshotStamp = snap.Stamp
	journal.RollbackSourceState = RollbackStateRetained
	if journal.EntryState == "" {
		journal.EntryState = EntryStateNotApplicable
	}
	journal.CreatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	journal.Copies = []UpgradeCopy{
		{ID: s.storeID, Role: CopyRoleSourceRetained, State: CopyStateActive},
		{ID: candID, Role: CopyRoleCandidate, State: CopyStateAllocated, SessionID: sessionID},
	}
	if err := WriteUpgradeJournal(s.root, journal); err != nil {
		s.upgradeJournalMu.Unlock()
		return UpgradeSessionInfo{}, err
	}
	s.upgradeJournalMu.Unlock()

	// Register cancel watch channel BEFORE SQLite activation so even a CommitForget
	// landing immediately after Step 3 commits cancels Step 4 before a single byte is copied!
	cancelCh := make(chan struct{})
	s.upgradeSessionCancelMu.Lock()
	if s.upgradeSessionCancels == nil {
		s.upgradeSessionCancels = map[string]chan struct{}{}
	}
	s.upgradeSessionCancels[sessionID] = cancelCh
	s.upgradeSessionCancelMu.Unlock()

	// Step 3: Register active upgrade_sessions in SQLite (bookkeepingWork: does not bump write_seq).
	if err := s.write(withBookkeepingSeq(workContext(ctx, controlWork)), func(tx *sql.Tx) error {
		if e := management(ctx, tx); e != nil {
			return e
		}
		var pendingForget bool
		if e := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM forget_operations WHERE state='cleaning')").Scan(&pendingForget); e != nil {
			return e
		}
		if pendingForget {
			return errors.New("遗忘清理尚未完成，拒绝建立升级会话")
		}
		var nowSeq int64
		if e := tx.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='write_seq'").Scan(&nowSeq); e != nil {
			return e
		}
		if uint64(nowSeq) != snap.Stamp.WriteSeq {
			return errors.New("快照期间控制状态已变化，请重试")
		}
		_, e := tx.ExecContext(ctx, "INSERT INTO upgrade_sessions(id,target_store,fence_token,state,created_at) VALUES(?,?,?,'active',?)", sessionID, candID, fenceToken, time.Now().UnixMilli())
		return e
	}); err != nil {
		s.rollbackFailedSessionStart(candID, sessionID, false)
		return UpgradeSessionInfo{}, err
	}

	if hook := s.upgradeSessionBeforeCopyHook; hook != nil {
		hook()
	}

	// Step 4 (STILL holding L4!): Copy snapshot file into stores/<cand-id>/ownward.sqlite
	// with immediate cancellation if CommitForget revokes the session mid-copy.
	copyCtx, cancelCopy := context.WithCancel(ctx)
	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-cancelCh:
			cancelCopy()
		case <-stopWatch:
		case <-copyCtx.Done():
		}
	}()
	abortCopy := func(cause error, revoked bool) (UpgradeSessionInfo, error) {
		close(stopWatch)
		cancelCopy()
		// Clean up candidate directory WHILE STILL HOLDING L4 so forget cannot see
		// a recreated directory after L4 is released!
		s.rollbackFailedSessionStart(candID, sessionID, revoked)
		return UpgradeSessionInfo{}, cause
	}
	select {
	case <-cancelCh:
		return abortCopy(ErrSessionRevoked, true)
	default:
	}

	candDir := filepath.Join(s.root, "stores", candID)
	if err := os.MkdirAll(candDir, 0o700); err != nil {
		return abortCopy(err, false)
	}
	candInit := filepath.Join(candDir, "ownward.sqlite.init")
	candPath := filepath.Join(candDir, "ownward.sqlite")
	if err := copyFileSynced(copyCtx, snap.Path, candInit); err != nil {
		select {
		case <-cancelCh:
			return abortCopy(ErrSessionRevoked, true)
		default:
			return abortCopy(err, false)
		}
	}
	if err := replaceDurable(candInit, candPath); err != nil {
		return abortCopy(err, false)
	}
	close(stopWatch)
	cancelCopy()

	if hook := s.upgradeSessionAfterCopyHook; hook != nil {
		hook()
	}

	// Step 5 (STILL holding L4!): Re-verify session is still active under controlWork;
	// if revoked by CommitForget before or during Step 4, physically delete candDir
	// BEFORE releasing L4!
	var active bool
	checkErr := s.view(workContext(ctx, controlWork), func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM upgrade_sessions WHERE id=? AND state='active')", sessionID).Scan(&active)
	})
	if checkErr != nil || !active {
		s.rollbackFailedSessionStart(candID, sessionID, true)
		if checkErr != nil {
			return UpgradeSessionInfo{}, checkErr
		}
		return UpgradeSessionInfo{}, ErrSessionRevoked
	}

	s.upgradeJournalMu.Lock()
	if current, rErr := ReadUpgradeJournal(s.root); rErr == nil && current.ID == opID {
		current.Phase = UpgradePhaseUpgrading
		current.SetCopySHA256(candID, snap.SHA256)
		_ = WriteUpgradeJournal(s.root, current)
	}
	s.upgradeJournalMu.Unlock()

	return UpgradeSessionInfo{
		SessionID:         sessionID,
		TargetStoreID:     candID,
		FenceToken:        fenceToken,
		SnapshotStamp:     snap.Stamp,
		InitialCopySHA256: snap.SHA256,
	}, nil
}

func (s *Store) rollbackFailedSessionStart(candID, sessionID string, revoked bool) {
	s.upgradeSessionCancelMu.Lock()
	delete(s.upgradeSessionCancels, sessionID)
	s.upgradeSessionCancelMu.Unlock()
	delErr := DeleteStoreCopyDir(s.root, s.storeID, candID)
	if delErr == nil {
		if revoked {
			if revPath, rErr := SessionRevokedPath(s.root, sessionID); rErr == nil {
				_ = os.WriteFile(revPath, []byte("deleted\n"), 0o600)
			}
		}
		_ = s.write(withBookkeepingSeq(workContext(context.Background(), controlWork)), func(tx *sql.Tx) error {
			_, e := tx.ExecContext(context.Background(), "DELETE FROM upgrade_sessions WHERE id=?", sessionID)
			return e
		})
	} else {
		_ = s.write(withBookkeepingSeq(workContext(context.Background(), controlWork)), func(tx *sql.Tx) error {
			_, e := tx.ExecContext(context.Background(), "UPDATE upgrade_sessions SET state='revoked' WHERE id=?", sessionID)
			return e
		})
	}
	s.upgradeJournalMu.Lock()
	if j, err := ReadUpgradeJournal(s.root); err == nil && j.SessionID == sessionID {
		if delErr == nil {
			j.SetCopyState(candID, CopyStateDeleted)
			if j.CanDeleteJournal(s.storeID) {
				_ = RemoveUpgradeJournal(s.root)
			} else {
				_ = WriteUpgradeJournal(s.root, j)
			}
		} else {
			j.SetCopyState(candID, CopyStateDeleting)
			_ = WriteUpgradeJournal(s.root, j)
		}
	}
	s.upgradeJournalMu.Unlock()
}

// WatchUpgradeSession blocks until the session is revoked or ctx is cancelled.
func (s *Store) WatchUpgradeSession(ctx context.Context, sessionID string) (revoked bool, err error) {
	var state string
	err = s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT state FROM upgrade_sessions WHERE id=?", sessionID).Scan(&state)
	})
	if errors.Is(err, sql.ErrNoRows) || (err == nil && state != "active") {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	s.upgradeSessionCancelMu.Lock()
	ch := s.upgradeSessionCancels[sessionID]
	s.upgradeSessionCancelMu.Unlock()
	if ch == nil {
		return false, nil
	}
	select {
	case <-ch:
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

var ErrSessionRevoked = errors.New("升级会话已被遗忘或取消操作撤回")

// VerifyUpgradeSessionActive verifies that sessionID + fenceToken belong to a
// currently active (non-revoked) online upgrade session.
func (s *Store) VerifyUpgradeSessionActive(ctx context.Context, sessionID, fenceToken string) error {
	if strings.TrimSpace(sessionID) == "" || strings.TrimSpace(fenceToken) == "" {
		return ErrSessionRevoked
	}
	var state, storedFence string
	err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT state,fence_token FROM upgrade_sessions WHERE id=?", sessionID).Scan(&state, &storedFence)
	})
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (state != "active" || storedFence != fenceToken)) {
		return ErrSessionRevoked
	}
	return err
}

// AdvanceUpgradeProgress is called by the Regime B upgrader on the live source
// service to advance upgrade.json strictly inside short upgradeJournalMu while
// verifying the session has not been revoked.
func (s *Store) AdvanceUpgradeProgress(ctx context.Context, sessionID, fenceToken, nextPhase, copyState string) error {
	if s.root == "" {
		return errors.New("当前存储未绑定部署根目录")
	}
	s.upgradeJournalMu.Lock()
	defer s.upgradeJournalMu.Unlock()

	var state, targetStore, storedFence string
	err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT state,target_store,fence_token FROM upgrade_sessions WHERE id=?", sessionID).Scan(&state, &targetStore, &storedFence)
	})
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (state != "active" || storedFence != fenceToken)) {
		return ErrSessionRevoked
	}
	if err != nil {
		return err
	}
	j, err := ReadUpgradeJournal(s.root)
	if err != nil {
		return err
	}
	if j.SessionID != sessionID || j.FenceToken != fenceToken {
		return ErrSessionRevoked
	}
	for _, c := range j.Copies {
		if c.ID == targetStore && (c.State == CopyStateDeleting || c.State == CopyStateDeleted) {
			return ErrSessionRevoked
		}
	}
	if nextPhase != "" {
		j.Phase = nextPhase
	}
	if copyState != "" {
		j.SetCopyState(targetStore, copyState)
	}
	return WriteUpgradeJournal(s.root, j)
}

// revokeUpgradeSessionsLockedTx runs inside CommitForget's transaction to
// atomically mark all active upgrade sessions revoked.
func (s *Store) revokeUpgradeSessionsTx(ctx context.Context, tx *sql.Tx) ([]string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id FROM upgrade_sessions WHERE state='active'")
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(ids) == 0 {
		return nil, nil
	}
	if _, err := tx.ExecContext(ctx, "UPDATE upgrade_sessions SET state='revoked' WHERE state='active'"); err != nil {
		return nil, err
	}
	return ids, nil
}

// signalRevokedUpgradeSessions broadcasts cancellation and writes external
// .revoked markers outside the SQLite transaction.
func (s *Store) signalRevokedUpgradeSessions(ids []string) {
	if len(ids) == 0 {
		return
	}
	for _, id := range ids {
		if s.root != "" {
			if p, err := SessionRevokedPath(s.root, id); err == nil {
				_ = os.MkdirAll(filepath.Dir(p), 0o700)
				_ = os.WriteFile(p, []byte("revoked\n"), 0o600)
			}
		}
		s.upgradeSessionCancelMu.Lock()
		if ch, ok := s.upgradeSessionCancels[id]; ok {
			close(ch)
			delete(s.upgradeSessionCancels, id)
		}
		s.upgradeSessionCancelMu.Unlock()
	}
}

type copyDeleteWork struct {
	CopyID         string
	SessionID      string
	RetainedSource bool
}

func (s *Store) deleteUpgradeJournalCopyDir(ctx context.Context, targetCopyID string, isRetainedSource, autoSkipUnchangedBlocked bool) error {
	return DeleteUpgradeJournalCopyDir(ctx, s.root, s.storeID, targetCopyID, isRetainedSource, autoSkipUnchangedBlocked, func(fn func(*UpgradeJournal) error) error {
		s.upgradeJournalMu.Lock()
		defer s.upgradeJournalMu.Unlock()
		j, err := ReadUpgradeJournal(s.root)
		if err != nil {
			return err
		}
		if err := fn(&j); err != nil {
			return err
		}
		return WriteUpgradeJournal(s.root, j)
	})
}

// cleanUpgradeCopiesForForget implements the exact R5-2 / R6-1 two-short-critical-section
// protocol: NEVER holds upgradeJournalMu across L4 wait or os.RemoveAll; purges
// ALL non-active copies regardless of journal phase; deletes upgrade.json ONLY
// when CanDeleteJournal(s.storeID) holds.
func (s *Store) cleanUpgradeCopiesForForget(ctx context.Context) (bool, error) {
	if s.root == "" || !validStoreID(s.storeID) {
		return false, nil
	}

	// Short critical section #1: collect all revoked sessions & non-active journal copies, mark deleting, release mutex!
	s.upgradeJournalMu.Lock()
	var work []copyDeleteWork
	seen := map[string]bool{}

	// 1) Revoked upgrade_sessions in SQLite (survives crashes!).
	var sessionRows []copyDeleteWork
	err := s.view(ctx, func(q queryer) error {
		rows, e := q.QueryContext(ctx, "SELECT id,target_store FROM upgrade_sessions WHERE state IN ('active','revoked')")
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var sid, tid string
			if e = rows.Scan(&sid, &tid); e != nil {
				return e
			}
			sessionRows = append(sessionRows, copyDeleteWork{CopyID: tid, SessionID: sid})
		}
		return rows.Err()
	})
	if err != nil {
		s.upgradeJournalMu.Unlock()
		return false, err
	}
	for _, w := range sessionRows {
		if w.CopyID == s.storeID {
			s.upgradeJournalMu.Unlock()
			return false, errors.New("拒绝删除当前活动存储")
		}
		if !seen[w.CopyID] {
			seen[w.CopyID] = true
			work = append(work, w)
		}
	}

	// 2) Non-active copies in upgrade.json (covers activated, activating, committing, etc., regardless of phase!).
	journal, jErr := ReadUpgradeJournal(s.root)
	hasJournal := jErr == nil
	if jErr != nil && !errors.Is(jErr, os.ErrNotExist) {
		s.upgradeJournalMu.Unlock()
		return false, jErr
	}
	if hasJournal {
		changed := false
		for i := range journal.Copies {
			c := &journal.Copies[i]
			if c.ID == s.storeID || c.State == CopyStateDeleted {
				continue
			}
			if c.State != CopyStateDeleting {
				c.State = CopyStateDeleting
				changed = true
			}
			isRetained := c.Role == CopyRoleSourceRetained || (journal.SourceID != "" && c.ID == journal.SourceID)
			if !seen[c.ID] {
				seen[c.ID] = true
				work = append(work, copyDeleteWork{CopyID: c.ID, SessionID: c.SessionID, RetainedSource: isRetained})
			} else if isRetained {
				for k := range work {
					if work[k].CopyID == c.ID {
						work[k].RetainedSource = true
					}
				}
			}
		}
		if journal.RollbackSourceState == RollbackStateRetained && len(work) > 0 {
			journal.RollbackSourceState = RollbackStateDeleting
			changed = true
		}
		if changed {
			if err := WriteUpgradeJournal(s.root, journal); err != nil {
				s.upgradeJournalMu.Unlock()
				return false, err
			}
		}
	}
	s.upgradeJournalMu.Unlock()

	if len(work) == 0 {
		return false, nil
	}

	// Out-of-lock physical cleanup: signal revocation, wait for external L4 (if session), delete directory, verify ErrNotExist!
	for _, item := range work {
		if item.SessionID != "" {
			// Ensure revoked in SQLite & signal upgrader.
			_ = s.write(withBookkeepingSeq(workContext(ctx, controlWork)), func(tx *sql.Tx) error {
				_, e := tx.ExecContext(ctx, "UPDATE upgrade_sessions SET state='revoked' WHERE id=?", item.SessionID)
				return e
			})
			s.signalRevokedUpgradeSessions([]string{item.SessionID})

			lockPath, err := SessionLockPath(s.root, item.SessionID)
			if err != nil {
				return false, err
			}
			_ = os.MkdirAll(filepath.Dir(lockPath), 0o700)
			// Acquire external L4 (waits cleanly for upgrader to close handles or exit).
			var l4 io.Closer
			deadline := time.Now().Add(15 * time.Second)
			for {
				l4, err = LockDirectory(lockPath)
				if err == nil {
					break
				}
				if time.Now().After(deadline) {
					return false, fmt.Errorf("等待升级会话 %s 释放文件句柄超时: %w", item.SessionID, err)
				}
				timer := time.NewTimer(50 * time.Millisecond)
				select {
				case <-ctx.Done():
					timer.Stop()
					return false, ctx.Err()
				case <-timer.C:
				}
			}
			delErr := s.deleteUpgradeJournalCopyDir(ctx, item.CopyID, item.RetainedSource, true)
			if delErr == nil {
				if revPath, rErr := SessionRevokedPath(s.root, item.SessionID); rErr == nil {
					_ = os.WriteFile(revPath, []byte("deleted\n"), 0o600)
				}
				delErr = s.write(withBookkeepingSeq(workContext(ctx, controlWork)), func(tx *sql.Tx) error {
					_, e := tx.ExecContext(ctx, "DELETE FROM upgrade_sessions WHERE id=?", item.SessionID)
					return e
				})
			}
			_ = l4.Close()
			if delErr != nil {
				return false, delErr
			}
		} else {
			if err := s.deleteUpgradeJournalCopyDir(ctx, item.CopyID, item.RetainedSource, true); err != nil {
				return false, err
			}
		}
	}

	// Short critical section #2: mark verified deleted & remove journal ONLY when CanDeleteJournal holds!
	s.upgradeJournalMu.Lock()
	defer s.upgradeJournalMu.Unlock()
	if current, err := ReadUpgradeJournal(s.root); err == nil {
		for _, item := range work {
			if mErr := current.MarkCopyVerifiedDeleted(s.root, s.storeID, item.CopyID); mErr != nil {
				return false, mErr
			}
		}
		if current.AllNonActiveCopiesDeleted(s.storeID) {
			current.RollbackSourceState = RollbackStateDeleted
		}
		if current.CanDeleteJournal(s.storeID) {
			if err := RemoveUpgradeJournal(s.root); err != nil {
				return false, err
			}
		} else {
			if err := WriteUpgradeJournal(s.root, current); err != nil {
				return false, err
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return true, nil
}

// AdmitResult reports the idempotent outcome of /__ownward/control/admit.
type AdmitResult struct {
	Admitted            bool   `json:"admitted"`
	Finalized           bool   `json:"finalized"`
	Phase               string `json:"phase"`
	RollbackSourceState string `json:"rollback_source_state"`
}

// AdmitUpgrade implements the exact R6-1 serialized admission & cleanup protocol
// inside upgradeJournalMu (with out-of-lock directory removal for auto-commit).
// flipAndPublish is executed INSIDE upgradeJournalMu to flip admitting=true and
// publish runtime/mcp-service.json atomically with the journal transition.
func (s *Store) AdmitUpgrade(ctx context.Context, opID, targetStoreID, serviceIdentity string, alreadyAdmitting func() bool, flipAndPublish func() error) (AdmitResult, error) {
	if s.root == "" || !validStoreID(s.storeID) {
		return AdmitResult{}, errors.New("当前存储未绑定部署根目录")
	}
	if !validStoreID(opID) || !validStoreID(targetStoreID) || strings.TrimSpace(serviceIdentity) == "" {
		return AdmitResult{}, errors.New("开放业务参数无效")
	}
	if targetStoreID != s.storeID {
		return AdmitResult{}, errors.New("目标存储身份与当前活动服务不匹配")
	}
	admittedOK := false
	defer func() {
		if admittedOK {
			s.EnableForgetCompletion()
		}
	}()

	s.upgradeJournalMu.Lock()
	j, err := ReadUpgradeJournal(s.root)
	if errors.Is(err, os.ErrNotExist) {
		// Distinguish completed known operation vs unknown operation_id:
		// Check last_admitted_op recorded in store_compat under audit metadata.
		var recordedOp, recordedSvc string
		_ = s.view(ctx, func(q queryer) error {
			_ = q.QueryRowContext(ctx, "SELECT value FROM store_compat WHERE key='last_upgrade_op'").Scan(&recordedOp)
			_ = q.QueryRowContext(ctx, "SELECT value FROM store_compat WHERE key='last_upgrade_service'").Scan(&recordedSvc)
			return nil
		})
		s.upgradeJournalMu.Unlock()
		if recordedOp == opID && (recordedSvc == "" || recordedSvc == serviceIdentity) && alreadyAdmitting != nil && alreadyAdmitting() {
			admittedOK = true
			return AdmitResult{Admitted: true, Finalized: true, Phase: "committed", RollbackSourceState: RollbackStateDeleted}, nil
		}
		return AdmitResult{}, errors.New("未找到匹配的待开放升级操作")
	}
	if err != nil {
		s.upgradeJournalMu.Unlock()
		return AdmitResult{}, err
	}
	if j.ID != opID || j.TargetID != targetStoreID || j.Activation.ServiceIdentity != serviceIdentity {
		s.upgradeJournalMu.Unlock()
		return AdmitResult{}, errors.New("升级操作身份或目标实例不匹配")
	}
	if j.EntryState == EntryStatePending {
		s.upgradeJournalMu.Unlock()
		return AdmitResult{}, errors.New("产品入口更新尚未完成，暂不允许开放收口")
	}

	// Step 3 (inside upgradeJournalMu): flip admitting=true & publish mcp-service.json.
	if flipAndPublish != nil {
		if err := flipAndPublish(); err != nil {
			s.upgradeJournalMu.Unlock()
			return AdmitResult{}, err
		}
	}
	admittedOK = true

	// Record idempotent op receipt in store_compat (audit seq: does not bump business_write_seq).
	// Post-flip durable persistence must not be aborted by a transient client HTTP disconnect.
	commitCtx, cancelCommit := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	_ = s.write(withAuditSeq(commitCtx), func(tx *sql.Tx) error {
		_, e1 := tx.ExecContext(commitCtx, "INSERT INTO store_compat(key,value) VALUES('last_upgrade_op',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", opID)
		_, e2 := tx.ExecContext(commitCtx, "INSERT INTO store_compat(key,value) VALUES('last_upgrade_service',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", serviceIdentity)
		return errors.Join(e1, e2)
	})
	cancelCommit()

	j.Activation.Admitted = true

	// Monotonic state decision based on real current RollbackSourceState & Copies!
	if j.RollbackSourceState == RollbackStateDeleted && j.AllNonActiveCopiesDeleted(s.storeID) {
		// Branch A: rollback source already irreversibly deleted (e.g. concurrent finishForget).
		if j.CanDeleteJournal(s.storeID) {
			if err := RemoveUpgradeJournal(s.root); err != nil {
				s.upgradeJournalMu.Unlock()
				return AdmitResult{}, err
			}
			s.upgradeJournalMu.Unlock()
			return AdmitResult{Admitted: true, Finalized: true, Phase: "committed", RollbackSourceState: RollbackStateDeleted}, nil
		}
		if err := WriteUpgradeJournal(s.root, j); err != nil {
			s.upgradeJournalMu.Unlock()
			return AdmitResult{}, err
		}
		s.upgradeJournalMu.Unlock()
		return AdmitResult{Admitted: true, Finalized: false, Phase: j.Phase, RollbackSourceState: RollbackStateDeleted}, nil
	}

	if j.KeepRollback {
		// Never revert deleting -> retained!
		if j.RollbackSourceState == RollbackStateDeleting {
			if err := WriteUpgradeJournal(s.root, j); err != nil {
				s.upgradeJournalMu.Unlock()
				return AdmitResult{}, err
			}
			s.upgradeJournalMu.Unlock()
			return AdmitResult{Admitted: true, Finalized: false, Phase: UpgradePhaseCommitting, RollbackSourceState: RollbackStateDeleting}, nil
		}
		j.Phase = UpgradePhaseActivated
		if err := WriteUpgradeJournal(s.root, j); err != nil {
			s.upgradeJournalMu.Unlock()
			return AdmitResult{}, err
		}
		s.upgradeJournalMu.Unlock()
		return AdmitResult{Admitted: true, Finalized: false, Phase: UpgradePhaseActivated, RollbackSourceState: j.RollbackSourceState}, nil
	}

	// Branch C (!KeepRollback): mark deleting under lock, collect copies, release lock, remove dirs, re-acquire & finalize!
	j.Phase = UpgradePhaseCommitting
	j.RollbackSourceState = RollbackStateDeleting
	var oldCopies []copyDeleteWork
	for i := range j.Copies {
		if j.Copies[i].ID == s.storeID || j.Copies[i].State == CopyStateDeleted {
			continue
		}
		j.Copies[i].State = CopyStateDeleting
		oldCopies = append(oldCopies, copyDeleteWork{
			CopyID:         j.Copies[i].ID,
			RetainedSource: j.Copies[i].Role == CopyRoleSourceRetained || (j.SourceID != "" && j.Copies[i].ID == j.SourceID),
		})
	}
	if err := WriteUpgradeJournal(s.root, j); err != nil {
		s.upgradeJournalMu.Unlock()
		return AdmitResult{}, err
	}
	s.upgradeJournalMu.Unlock()

	for _, item := range oldCopies {
		if err := s.deleteUpgradeJournalCopyDir(ctx, item.CopyID, item.RetainedSource, false); err != nil {
			return AdmitResult{Admitted: true, Finalized: false, Phase: UpgradePhaseCommitting, RollbackSourceState: RollbackStateDeleting}, err
		}
	}

	// Re-acquire upgradeJournalMu to record deletion & remove journal (handling concurrent cleaner gracefully!).
	s.upgradeJournalMu.Lock()
	defer s.upgradeJournalMu.Unlock()
	current, err := ReadUpgradeJournal(s.root)
	if errors.Is(err, os.ErrNotExist) {
		// Another legitimate cleaner (e.g. finishForget) already finalized & removed upgrade.json; do NOT recreate!
		return AdmitResult{Admitted: true, Finalized: true, Phase: "committed", RollbackSourceState: RollbackStateDeleted}, nil
	}
	if err != nil {
		return AdmitResult{}, err
	}
	if current.ID != opID {
		return AdmitResult{}, errors.New("升级日志身份已变化")
	}
	for _, item := range oldCopies {
		if mErr := current.MarkCopyVerifiedDeleted(s.root, s.storeID, item.CopyID); mErr != nil {
			return AdmitResult{Admitted: true, Finalized: false, Phase: current.Phase, RollbackSourceState: current.RollbackSourceState}, mErr
		}
	}
	if current.AllNonActiveCopiesDeleted(s.storeID) {
		current.RollbackSourceState = RollbackStateDeleted
	}
	if current.CanDeleteJournal(s.storeID) {
		if err := RemoveUpgradeJournal(s.root); err != nil {
			return AdmitResult{}, err
		}
		return AdmitResult{Admitted: true, Finalized: true, Phase: "committed", RollbackSourceState: RollbackStateDeleted}, nil
	}
	if err := WriteUpgradeJournal(s.root, current); err != nil {
		return AdmitResult{}, err
	}
	return AdmitResult{Admitted: true, Finalized: false, Phase: current.Phase, RollbackSourceState: current.RollbackSourceState}, nil
}

// CommitUpgradeJournal finalizes an active observation-window upgrade on a live
// service (serialized under upgradeJournalMu, with out-of-lock deletion).
func (s *Store) CommitUpgradeJournal(ctx context.Context) (AdmitResult, error) {
	return s.commitUpgradeJournal(ctx, false)
}

// ResumeAutoCommitUpgradeJournal resumes an interrupted post-admission commit
// during ordinary OpenDeployment, skipping re-probing of any retained source
// whose directory metadata signature has not changed since a prior ownership refusal.
func (s *Store) ResumeAutoCommitUpgradeJournal(ctx context.Context) (AdmitResult, error) {
	return s.commitUpgradeJournal(ctx, true)
}

func (s *Store) commitUpgradeJournal(ctx context.Context, autoSkipUnchangedBlocked bool) (AdmitResult, error) {
	if s.root == "" || !validStoreID(s.storeID) {
		return AdmitResult{}, errors.New("当前存储未绑定部署根目录")
	}
	s.upgradeJournalMu.Lock()
	j, err := ReadUpgradeJournal(s.root)
	if errors.Is(err, os.ErrNotExist) {
		s.upgradeJournalMu.Unlock()
		return AdmitResult{Admitted: true, Finalized: true, Phase: "committed", RollbackSourceState: RollbackStateDeleted}, nil
	}
	if err != nil {
		s.upgradeJournalMu.Unlock()
		return AdmitResult{}, err
	}
	if j.TargetID != s.storeID {
		s.upgradeJournalMu.Unlock()
		return AdmitResult{}, errors.New("当前活动存储不是待提交升级目标")
	}
	if !j.Activation.Admitted || (j.Phase != UpgradePhaseActivated && j.Phase != UpgradePhaseCommitting) {
		s.upgradeJournalMu.Unlock()
		return AdmitResult{}, fmt.Errorf("升级处于阶段 %s，尚未进入可提交确认状态", j.Phase)
	}
	if autoSkipUnchangedBlocked && j.Phase == UpgradePhaseCommitting && j.AllPendingCopiesBlockedUnchanged(s.root, s.storeID) {
		s.upgradeJournalMu.Unlock()
		return AdmitResult{Admitted: j.Activation.Admitted, Finalized: false, Phase: UpgradePhaseCommitting, RollbackSourceState: j.RollbackSourceState}, ErrRetainedSourceUnverified
	}
	opID := j.ID
	changed := false
	if j.Phase != UpgradePhaseCommitting {
		j.Phase = UpgradePhaseCommitting
		changed = true
	}
	if j.RollbackSourceState != RollbackStateDeleted && j.RollbackSourceState != RollbackStateDeleting {
		j.RollbackSourceState = RollbackStateDeleting
		changed = true
	}
	var toDelete []copyDeleteWork
	for i := range j.Copies {
		if j.Copies[i].ID == s.storeID || j.Copies[i].State == CopyStateDeleted {
			continue
		}
		if j.Copies[i].State != CopyStateDeleting {
			j.Copies[i].State = CopyStateDeleting
			changed = true
		}
		toDelete = append(toDelete, copyDeleteWork{
			CopyID:         j.Copies[i].ID,
			RetainedSource: j.Copies[i].Role == CopyRoleSourceRetained || (j.SourceID != "" && j.Copies[i].ID == j.SourceID),
		})
	}
	if changed {
		if err := WriteUpgradeJournal(s.root, j); err != nil {
			s.upgradeJournalMu.Unlock()
			return AdmitResult{}, err
		}
	}
	s.upgradeJournalMu.Unlock()

	for _, item := range toDelete {
		if err := s.deleteUpgradeJournalCopyDir(ctx, item.CopyID, item.RetainedSource, autoSkipUnchangedBlocked); err != nil {
			return AdmitResult{Admitted: j.Activation.Admitted, Finalized: false, Phase: UpgradePhaseCommitting, RollbackSourceState: RollbackStateDeleting}, err
		}
	}

	s.upgradeJournalMu.Lock()
	defer s.upgradeJournalMu.Unlock()
	current, err := ReadUpgradeJournal(s.root)
	if errors.Is(err, os.ErrNotExist) {
		return AdmitResult{Admitted: true, Finalized: true, Phase: "committed", RollbackSourceState: RollbackStateDeleted}, nil
	}
	if err != nil {
		return AdmitResult{}, err
	}
	if current.ID != opID {
		return AdmitResult{}, errors.New("升级日志身份已变化")
	}
	for _, item := range toDelete {
		if mErr := current.MarkCopyVerifiedDeleted(s.root, s.storeID, item.CopyID); mErr != nil {
			return AdmitResult{Admitted: current.Activation.Admitted, Finalized: false, Phase: current.Phase, RollbackSourceState: current.RollbackSourceState}, mErr
		}
	}
	if current.AllNonActiveCopiesDeleted(s.storeID) {
		current.RollbackSourceState = RollbackStateDeleted
	}
	if current.CanDeleteJournal(s.storeID) {
		if err := RemoveUpgradeJournal(s.root); err != nil {
			return AdmitResult{}, err
		}
		return AdmitResult{Admitted: true, Finalized: true, Phase: "committed", RollbackSourceState: RollbackStateDeleted}, nil
	}
	if err := WriteUpgradeJournal(s.root, current); err != nil {
		return AdmitResult{}, err
	}
	return AdmitResult{Admitted: current.Activation.Admitted, Finalized: false, Phase: current.Phase, RollbackSourceState: current.RollbackSourceState}, nil
}

// SyncUpgradeActivation durably records adopted desktop/managed activation
// snapshots and EntryState transitions inside upgradeJournalMu (serialized with
// AdmitUpgrade, CommitUpgradeJournal, and finishForget) so admitting-phase
// cross-entry adoption NEVER relies on caller-local memory (R16-2).
func (s *Store) SyncUpgradeActivation(ctx context.Context, opID string, act UpgradeActivation, entryState string) (AdmitResult, error) {
	if s.root == "" || !validStoreID(s.storeID) {
		return AdmitResult{}, errors.New("当前存储未绑定部署根目录")
	}
	if entryState != "" && entryState != EntryStatePending && entryState != EntryStateUpdated && entryState != EntryStateNotApplicable {
		return AdmitResult{}, fmt.Errorf("无效的入口状态 %q", entryState)
	}
	s.upgradeJournalMu.Lock()
	j, err := ReadUpgradeJournal(s.root)
	if errors.Is(err, os.ErrNotExist) {
		s.upgradeJournalMu.Unlock()
		if entryState == EntryStateUpdated {
			return AdmitResult{Admitted: true, Finalized: true, Phase: "committed", RollbackSourceState: RollbackStateDeleted}, nil
		}
		return AdmitResult{}, errors.New("未找到匹配的升级操作日志")
	}
	if err != nil {
		s.upgradeJournalMu.Unlock()
		return AdmitResult{}, err
	}
	if (opID != "" && j.ID != opID) || j.TargetID != s.storeID {
		s.upgradeJournalMu.Unlock()
		return AdmitResult{}, errors.New("升级操作身份或目标存储不匹配")
	}
	if act.Kind != "" {
		j.Activation.Kind = act.Kind
	}
	if act.NewExecutable != "" {
		j.Activation.NewExecutable = act.NewExecutable
	}
	if act.DesktopStatePath != "" {
		j.Activation.DesktopStatePath = act.DesktopStatePath
	}
	if len(act.OldDesktopState) > 0 {
		j.Activation.OldDesktopState = append(json.RawMessage(nil), act.OldDesktopState...)
	}
	if len(act.NewDesktopState) > 0 {
		j.Activation.NewDesktopState = append(json.RawMessage(nil), act.NewDesktopState...)
	}
	if len(act.PreexistingDesktopEntries) > 0 {
		j.Activation.PreexistingDesktopEntries = append([]string(nil), act.PreexistingDesktopEntries...)
	}
	if len(act.PreexistingDesktopBackups) > 0 {
		copied := make(map[string][]byte, len(act.PreexistingDesktopBackups))
		for k, v := range act.PreexistingDesktopBackups {
			copied[k] = append([]byte(nil), v...)
		}
		j.Activation.PreexistingDesktopBackups = copied
	}
	if act.ServiceRoot != "" {
		j.Activation.ServiceRoot = act.ServiceRoot
	}
	if len(act.OldServiceConfig) > 0 {
		j.Activation.OldServiceConfig = append(json.RawMessage(nil), act.OldServiceConfig...)
	}
	if entryState != "" {
		j.EntryState = entryState
	}
	if entryState == EntryStateUpdated && j.CanDeleteJournal(s.storeID) {
		if err := RemoveUpgradeJournal(s.root); err != nil {
			s.upgradeJournalMu.Unlock()
			return AdmitResult{}, err
		}
		s.upgradeJournalMu.Unlock()
		return AdmitResult{Admitted: j.Activation.Admitted, Finalized: true, Phase: "committed", RollbackSourceState: j.RollbackSourceState}, nil
	}
	needsCommit := entryState == EntryStateUpdated && !j.KeepRollback && j.Activation.Admitted
	if err := WriteUpgradeJournal(s.root, j); err != nil {
		s.upgradeJournalMu.Unlock()
		return AdmitResult{}, err
	}
	s.upgradeJournalMu.Unlock()
	if needsCommit {
		return s.CommitUpgradeJournal(ctx)
	}
	return AdmitResult{Admitted: j.Activation.Admitted, Finalized: false, Phase: j.Phase, RollbackSourceState: j.RollbackSourceState}, nil
}

// MarkUpgradeEntryUpdated records EntryState="updated" inside upgradeJournalMu
// (serialized with finishForget and CommitUpgradeJournal) and finalizes if
// terminal conditions are now satisfied.
func (s *Store) MarkUpgradeEntryUpdated(ctx context.Context, opID string) (AdmitResult, error) {
	if s.root == "" || !validStoreID(s.storeID) {
		return AdmitResult{}, errors.New("当前存储未绑定部署根目录")
	}
	s.upgradeJournalMu.Lock()
	j, err := ReadUpgradeJournal(s.root)
	if errors.Is(err, os.ErrNotExist) {
		s.upgradeJournalMu.Unlock()
		return AdmitResult{Admitted: true, Finalized: true, Phase: "committed", RollbackSourceState: RollbackStateDeleted}, nil
	}
	if err != nil {
		s.upgradeJournalMu.Unlock()
		return AdmitResult{}, err
	}
	if opID != "" && j.ID != opID {
		s.upgradeJournalMu.Unlock()
		return AdmitResult{}, errors.New("升级操作身份不匹配")
	}
	j.EntryState = EntryStateUpdated
	if j.CanDeleteJournal(s.storeID) {
		if err := RemoveUpgradeJournal(s.root); err != nil {
			s.upgradeJournalMu.Unlock()
			return AdmitResult{}, err
		}
		s.upgradeJournalMu.Unlock()
		return AdmitResult{Admitted: j.Activation.Admitted, Finalized: true, Phase: "committed", RollbackSourceState: j.RollbackSourceState}, nil
	}
	needsCommit := !j.KeepRollback && j.Activation.Admitted
	if err := WriteUpgradeJournal(s.root, j); err != nil {
		s.upgradeJournalMu.Unlock()
		return AdmitResult{}, err
	}
	s.upgradeJournalMu.Unlock()
	if needsCommit {
		return s.CommitUpgradeJournal(ctx)
	}
	return AdmitResult{Admitted: j.Activation.Admitted, Finalized: false, Phase: j.Phase, RollbackSourceState: j.RollbackSourceState}, nil
}

func copyFileSynced(ctx context.Context, src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := copyContext(ctx, out, in)
	syncErr := out.Sync()
	closeErr := out.Close()
	if err := errors.Join(copyErr, syncErr, closeErr); err != nil {
		_ = os.Remove(dst)
		return err
	}
	return nil
}
