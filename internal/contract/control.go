package contract

import (
	"errors"
	"strings"
)

const (
	ControlStateSchema     = "ownward.control-state/v1"
	UserControlStateSchema = "ownward.control-state/v2"
)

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
