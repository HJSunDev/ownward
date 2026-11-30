package contract

import (
	"errors"
	"strings"
)

const (
	ControlStateSchema             = "ownward.control-state/v1"
	UserControlStateSchema         = "ownward.control-state/v2"
	LegacyAccessControlStateSchema = "ownward.control-state/v3"
)

// LegacyHandoffState and LegacyAccessState exist strictly for read-only
// recognition of historical frozen/retired v1 deployments during preflight/restore.
// Active v2 stores never persist or enter cross-location handoff states.
type LegacyHandoffState struct {
	ID    string `json:"id,omitempty"`
	Phase string `json:"phase,omitempty"`
}

type LegacyAccessState struct {
	Handoff *LegacyHandoffState `json:"handoff,omitempty"`
}

func (a LegacyAccessState) IsFrozenOrRetired() bool {
	return a.Handoff != nil && (a.Handoff.Phase == "frozen" || a.Handoff.Phase == "retired")
}

// PublicControlSummary exposes an explicit allowlist of non-sensitive control
// metadata on public status and inspection surfaces. Internal secrets (such as
// ConfirmSecret) are excluded by construction.
type PublicControlSummary struct {
	Schema                 string `json:"schema"`
	Revision               uint64 `json:"revision"`
	ActiveComposition      string `json:"active_composition"`
	ActiveKernelGeneration string `json:"active_kernel_generation"`
	SystemID               string `json:"system_id,omitempty"`
	DeletionRevision       uint64 `json:"deletion_revision"`
	HandoffPhase           string `json:"handoff_phase,omitempty"`
}

// ControlState holds the single-system authoritative control header.
// ConfirmSecret is strictly internal (`json:"-"`) and never marshaled to public JSON.
type ControlState struct {
	ReadError              error                    `json:"-"`
	Stopping               bool                     `json:"-"`
	Schema                 string                   `json:"schema"`
	Revision               uint64                   `json:"revision"`
	ActiveComposition      string                   `json:"active_composition"`
	ActiveKernelGeneration string                   `json:"active_kernel_generation"`
	ConfirmSecret          string                   `json:"-"`
	InformationControl     *InformationControlState `json:"information_control,omitempty"`
	Access                 *LegacyAccessState       `json:"access,omitempty"`
}

func (s ControlState) PublicSummary() PublicControlSummary {
	out := PublicControlSummary{
		Schema:                 s.Schema,
		Revision:               s.Revision,
		ActiveComposition:      s.ActiveComposition,
		ActiveKernelGeneration: s.ActiveKernelGeneration,
	}
	if s.InformationControl != nil {
		out.SystemID = strings.TrimSpace(s.InformationControl.SystemID)
		out.DeletionRevision = s.InformationControl.DeletionRevision
	}
	if s.Access != nil && s.Access.Handoff != nil {
		out.HandoffPhase = s.Access.Handoff.Phase
	}
	return out
}

// ControlAuthority owns the durable control decision for one local store.
type ControlAuthority interface {
	ReadControl() ControlState
	CompareAndSwapControl(expectedRevision uint64, next ControlState) (ControlState, error)
}

func (s ControlState) Validate() error {
	if (s.Schema != ControlStateSchema && s.Schema != UserControlStateSchema) || s.Revision == 0 || strings.TrimSpace(s.ActiveComposition) == "" || strings.TrimSpace(s.ActiveKernelGeneration) == "" {
		return errors.New("权威控制状态无效")
	}
	if s.Access != nil {
		return errors.New("当前版本不支持跨地点控制状态")
	}
	if s.InformationControl != nil {
		if s.Schema != UserControlStateSchema {
			return errors.New("信息控制状态必须采用 v2 契约")
		}
		return s.InformationControl.Validate()
	}
	if s.Schema == UserControlStateSchema {
		return errors.New("信息控制状态缺失")
	}
	return nil
}

// ValidateInspectHeader validates a control header read during read-only
// inspection (including legacy v1 stores carrying v3 handoff metadata).
func (s ControlState) ValidateInspectHeader() error {
	if s.Schema == LegacyAccessControlStateSchema {
		if s.Revision == 0 || strings.TrimSpace(s.ActiveComposition) == "" || strings.TrimSpace(s.ActiveKernelGeneration) == "" || s.InformationControl == nil || strings.TrimSpace(s.InformationControl.SystemID) == "" {
			return errors.New("历史跨地点控制头无效")
		}
		return nil
	}
	if (s.Schema != ControlStateSchema && s.Schema != UserControlStateSchema) || s.Revision == 0 || strings.TrimSpace(s.ActiveComposition) == "" || strings.TrimSpace(s.ActiveKernelGeneration) == "" {
		return errors.New("权威控制头无效")
	}
	if s.InformationControl != nil {
		if s.Schema != UserControlStateSchema {
			return errors.New("用户控制状态必须采用 v2 契约")
		}
		if strings.TrimSpace(s.InformationControl.SystemID) == "" {
			return errors.New("权威控制头缺少体系身份")
		}
		return nil
	}
	if s.Schema == UserControlStateSchema {
		return errors.New("用户控制状态缺失")
	}
	return nil
}
