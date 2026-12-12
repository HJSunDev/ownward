package boundedstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/HJSunDev/ownward/internal/contract"
)

const authoritySchema = `CREATE TABLE IF NOT EXISTS authority_header(singleton INTEGER PRIMARY KEY CHECK(singleton=1),data BLOB NOT NULL);`

type ControlAuthority struct{ store *Store }

var _ contract.ControlAuthority = (*ControlAuthority)(nil)

type ControlOpenPolicy struct {
	AcceptCompatible bool
	DataContract     *DataContract
}

func newSystemID() (string, error) {
	sec, err := newSecretHex()
	if err != nil {
		return "", err
	}
	return "ow_" + sec, nil
}

type persistedControlHeader struct {
	Schema                 string                            `json:"schema"`
	Revision               uint64                            `json:"revision"`
	ActiveComposition      string                            `json:"active_composition"`
	ActiveKernelGeneration string                            `json:"active_kernel_generation"`
	ConfirmSecret          string                            `json:"confirm_secret,omitempty"`
	InformationControl     *contract.InformationControlState `json:"information_control,omitempty"`
}

func encodePersistedControlHeader(h contract.ControlState) ([]byte, error) {
	return json.Marshal(persistedControlHeader{
		Schema:                 h.Schema,
		Revision:               h.Revision,
		ActiveComposition:      h.ActiveComposition,
		ActiveKernelGeneration: h.ActiveKernelGeneration,
		ConfirmSecret:          h.ConfirmSecret,
		InformationControl:     h.InformationControl,
	})
}

func decodePersistedControlHeader(data []byte) (contract.ControlState, error) {
	var raw persistedControlHeader
	if err := json.Unmarshal(data, &raw); err != nil {
		return contract.ControlState{}, err
	}
	return contract.ControlState{
		Schema:                 raw.Schema,
		Revision:               raw.Revision,
		ActiveComposition:      raw.ActiveComposition,
		ActiveKernelGeneration: raw.ActiveKernelGeneration,
		ConfirmSecret:          raw.ConfirmSecret,
		InformationControl:     raw.InformationControl,
	}, nil
}

func readSystemAndConfirmSecret(ctx context.Context, q queryer) (string, string, uint64, error) {
	var data []byte
	if err := q.QueryRowContext(ctx, "SELECT data FROM authority_header WHERE singleton=1").Scan(&data); err != nil {
		return "", "", 0, err
	}
	cs, err := decodePersistedControlHeader(data)
	if err != nil {
		return "", "", 0, err
	}
	sysID := ""
	var delEpoch uint64
	if cs.InformationControl != nil {
		sysID = strings.TrimSpace(cs.InformationControl.SystemID)
		delEpoch = cs.InformationControl.DeletionRevision
	}
	var accSys string
	var accDel uint64
	if aErr := q.QueryRowContext(ctx, "SELECT system, deletion_epoch FROM access_header WHERE singleton=1").Scan(&accSys, &accDel); aErr == nil {
		if sysID == "" {
			sysID = strings.TrimSpace(accSys)
		}
		if accDel > delEpoch {
			delEpoch = accDel
		}
	}
	if sysID == "" || len(cs.ConfirmSecret) != 64 {
		return "", "", 0, sql.ErrNoRows
	}
	return sysID, cs.ConfirmSecret, delEpoch, nil
}

// OpenControlAuthority opens or initializes the single-system local authority header.
func (s *Store) OpenControlAuthority(ctx context.Context, initial contract.ControlState, policies ...ControlOpenPolicy) (*ControlAuthority, error) {
	var policy ControlOpenPolicy
	if len(policies) > 0 {
		policy = policies[0]
	}
	if e := initial.Validate(); e != nil {
		return nil, e
	}
	e := s.writeVectorInputs(withAuditSeq(ctx), func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, authoritySchema); e != nil {
			return e
		}
		var exists, isActivated, hasExistingAccess, hasAnyAssets bool
		if e := tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM authority_header WHERE singleton=1),
 EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='storage_migration') AND EXISTS(SELECT 1 FROM storage_migration WHERE activated=1),
 EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='access_header') AND EXISTS(SELECT 1 FROM access_header WHERE singleton=1),
 EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='assets') AND EXISTS(SELECT 1 FROM assets)`).Scan(&exists, &isActivated, &hasExistingAccess, &hasAnyAssets); e != nil {
			return e
		}
		mustAlreadyHaveControl := hasExistingAccess || (isActivated && (policy.DataContract != nil || hasAnyAssets))
		var h contract.ControlState
		if !exists {
			if mustAlreadyHaveControl {
				return errors.New("现有或已激活资料库缺少唯一的权威控制头记录，禁止按首启初始化新体系身份")
			}
			sysID, e := newSystemID()
			if e != nil {
				return e
			}
			confirmSecret, e := newSecretHex()
			if e != nil {
				return e
			}
			h = initial
			h.Schema = contract.UserControlStateSchema
			if h.Revision == 0 {
				h.Revision = 1
			}
			h.ConfirmSecret = confirmSecret
			if h.InformationControl == nil || strings.TrimSpace(h.InformationControl.SystemID) == "" {
				h.InformationControl = &contract.InformationControlState{
					SystemID:         sysID,
					DeletionRevision: 0,
				}
			}
			b, e := encodePersistedControlHeader(h)
			if e != nil {
				return e
			}
			if _, e = tx.ExecContext(ctx, "INSERT INTO authority_header VALUES(1,?)", b); e != nil {
				return e
			}
			if _, e = tx.ExecContext(ctx, "INSERT INTO access_header(singleton,system,revision,deletion_epoch,stopping) VALUES(1,?,?,?,0) ON CONFLICT(singleton) DO UPDATE SET system=excluded.system,revision=max(access_header.revision,excluded.revision),deletion_epoch=max(access_header.deletion_epoch,excluded.deletion_epoch)", h.InformationControl.SystemID, h.Revision, h.InformationControl.DeletionRevision); e != nil {
				return e
			}
			if _, e = tx.ExecContext(ctx, "INSERT INTO store_meta(key,value) VALUES('deletion_epoch',?) ON CONFLICT(key) DO UPDATE SET value=max(store_meta.value,excluded.value)", h.InformationControl.DeletionRevision); e != nil {
				return e
			}
		} else {
			var b []byte
			if e := tx.QueryRowContext(ctx, "SELECT data FROM authority_header WHERE singleton=1").Scan(&b); e != nil {
				return e
			}
			var dErr error
			h, dErr = decodePersistedControlHeader(b)
			if dErr != nil {
				return dErr
			}
			if e := h.Validate(); e != nil {
				return e
			}
			if !policy.AcceptCompatible && (h.ActiveComposition != initial.ActiveComposition || h.ActiveKernelGeneration != initial.ActiveKernelGeneration) {
				return errors.New("存储的组合身份不兼容")
			}
			if h.InformationControl == nil || strings.TrimSpace(h.InformationControl.SystemID) == "" {
				if mustAlreadyHaveControl {
					return errors.New("现有资料库权威控制头缺少体系身份，禁止覆盖为新体系")
				}
				sysID, e := newSystemID()
				if e != nil {
					return e
				}
				h.InformationControl = &contract.InformationControlState{SystemID: sysID}
			}
			if hasExistingAccess {
				var accSys string
				if e := tx.QueryRowContext(ctx, "SELECT system FROM access_header WHERE singleton=1").Scan(&accSys); e != nil {
					return e
				}
				if strings.TrimSpace(accSys) != "" && strings.TrimSpace(accSys) != strings.TrimSpace(h.InformationControl.SystemID) {
					return errors.New("权威控制头与访问控制头体系身份不一致")
				}
			}
			h.Schema = contract.UserControlStateSchema
			if len(h.ConfirmSecret) != 64 {
				sec, e := newSecretHex()
				if e != nil {
					return e
				}
				h.ConfirmSecret = sec
			}
			h.ActiveComposition = initial.ActiveComposition
			h.ActiveKernelGeneration = initial.ActiveKernelGeneration
			encoded, mErr := encodePersistedControlHeader(h)
			if mErr != nil {
				return mErr
			}
			if _, uErr := tx.ExecContext(ctx, "UPDATE authority_header SET data=? WHERE singleton=1", encoded); uErr != nil {
				return uErr
			}
			if _, aErr := tx.ExecContext(ctx, "INSERT INTO access_header(singleton,system,revision,deletion_epoch,stopping) VALUES(1,?,?,?,0) ON CONFLICT(singleton) DO UPDATE SET system=excluded.system,revision=max(access_header.revision,excluded.revision),deletion_epoch=max(access_header.deletion_epoch,excluded.deletion_epoch)", h.InformationControl.SystemID, h.Revision, h.InformationControl.DeletionRevision); aErr != nil {
				return aErr
			}
			if _, aErr := tx.ExecContext(ctx, "INSERT INTO store_meta(key,value) VALUES('deletion_epoch',?) ON CONFLICT(key) DO UPDATE SET value=max(store_meta.value,excluded.value)", h.InformationControl.DeletionRevision); aErr != nil {
				return aErr
			}
		}
		var hasInst bool
		if e := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM store_meta WHERE key='instance_id')").Scan(&hasInst); e != nil {
			return e
		}
		if !hasInst {
			instID, e := newInstanceID()
			if e != nil {
				return e
			}
			if _, e = tx.ExecContext(ctx, "INSERT INTO store_meta(key,value) VALUES('instance_id',?)", instID); e != nil {
				return e
			}
		}
		if policy.DataContract != nil {
			var hasGen bool
			if e := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM derived_state WHERE singleton=1)").Scan(&hasGen); e != nil {
				return e
			}
			// Never overwrite an incompatible existing derived_schema/derived_layout when
			// opening under AllowDerivedRebuild (offline backup or pending from-scratch rebuild):
			// only FinishRebuildCatchUp may promote store_compat after rebuilding from scratch.
			canWriteCompat := true
			if exists && hasGen {
				derivedCompat, cErr := isCurrentDerivedContractQueryer(ctx, tx)
				if cErr != nil {
					return cErr
				}
				canWriteCompat = derivedCompat
			}
			if canWriteCompat {
				mode := DerivedStateEmpty
				if hasGen {
					mode = DerivedStatePopulated
				}
				if e := writeStoreCompatTx(ctx, tx, *policy.DataContract, mode); e != nil {
					return e
				}
			}
		}
		return nil
	})
	if e != nil {
		return nil, e
	}
	return &ControlAuthority{s}, nil
}

func (a *ControlAuthority) Store() *Store {
	if a == nil {
		return nil
	}
	return a.store
}

func (a *ControlAuthority) ReadControl() contract.ControlState {
	s, e := a.readControlState()
	s.ReadError = e
	return s
}

func (a *ControlAuthority) readControlState() (contract.ControlState, error) {
	ctx := workContext(context.Background(), controlWork)
	var out contract.ControlState
	done, e := a.store.budget.Acquire(ctx, 2*ChunkBytes, true)
	if e != nil {
		return out, e
	}
	defer done()
	e = a.store.view(ctx, func(q queryer) error {
		var data []byte
		if e := q.QueryRowContext(ctx, "SELECT data FROM authority_header WHERE singleton=1").Scan(&data); e != nil {
			return e
		}
		var dErr error
		out, dErr = decodePersistedControlHeader(data)
		if dErr != nil {
			return dErr
		}
		var stopping bool
		var delEpoch uint64
		if e := q.QueryRowContext(ctx, "SELECT deletion_epoch,stopping FROM access_header WHERE singleton=1").Scan(&delEpoch, &stopping); e == nil {
			out.Stopping = stopping
			if out.InformationControl != nil && delEpoch > out.InformationControl.DeletionRevision {
				out.InformationControl.DeletionRevision = delEpoch
			}
		} else if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		return nil
	})
	return out, e
}

func (a *ControlAuthority) CompareAndSwapControl(expected uint64, next contract.ControlState) (contract.ControlState, error) {
	if next.ReadError != nil {
		return contract.ControlState{}, next.ReadError
	}
	if next.Revision != expected+1 {
		return contract.ControlState{}, errors.New("控制修订不连续")
	}
	if e := next.Validate(); e != nil {
		return contract.ControlState{}, e
	}
	ctx := workContext(context.Background(), controlWork)
	e := a.store.writeVectorInputs(ctx, func(tx *sql.Tx) error {
		var data []byte
		if e := tx.QueryRowContext(ctx, "SELECT data FROM authority_header WHERE singleton=1").Scan(&data); e != nil {
			return e
		}
		old, e := decodePersistedControlHeader(data)
		if e != nil {
			return e
		}
		if old.Revision != expected {
			return errors.New("控制状态已变化")
		}
		h := next
		h.Stopping = false
		if h.ConfirmSecret == "" {
			h.ConfirmSecret = old.ConfirmSecret
		}
		if next.InformationControl != nil {
			if old.InformationControl != nil && (next.InformationControl.SystemID != old.InformationControl.SystemID || next.InformationControl.DeletionRevision < old.InformationControl.DeletionRevision) {
				return errors.New("体系所有权或删除版本不能改写")
			}
			if _, e := tx.ExecContext(ctx, "INSERT INTO access_header(singleton,system,revision,deletion_epoch,stopping) VALUES(1,?,?,?,0) ON CONFLICT(singleton) DO UPDATE SET revision=max(access_header.revision,excluded.revision),deletion_epoch=max(access_header.deletion_epoch,excluded.deletion_epoch)",
				next.InformationControl.SystemID, next.Revision, next.InformationControl.DeletionRevision); e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, "INSERT INTO store_meta(key,value) VALUES('deletion_epoch',?) ON CONFLICT(key) DO UPDATE SET value=max(store_meta.value,excluded.value)", next.InformationControl.DeletionRevision); e != nil {
				return e
			}
		}
		encoded, e := encodePersistedControlHeader(h)
		if e != nil {
			return e
		}
		if len(encoded) > 256*1024 {
			return errors.New("控制头超过工作区预算")
		}
		_, e = tx.ExecContext(ctx, "UPDATE authority_header SET data=? WHERE singleton=1", encoded)
		return e
	})
	if e != nil {
		return contract.ControlState{}, e
	}
	return next, nil
}

func (a *ControlAuthority) ExportControl(ctx context.Context, w io.Writer) error {
	return a.store.view(ctx, func(q queryer) error {
		var b []byte
		if e := q.QueryRowContext(ctx, "SELECT data FROM authority_header WHERE singleton=1").Scan(&b); e != nil {
			return e
		}
		decoded, e := decodePersistedControlHeader(b)
		if e != nil {
			return e
		}
		decoded.ConfirmSecret = ""
		publicBytes, e := json.Marshal(decoded)
		if e != nil {
			return e
		}
		_, e = w.Write(publicBytes)
		return e
	})
}
