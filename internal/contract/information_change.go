package contract

import (
	"context"
	"github.com/HJSunDev/ownward/internal/domain"
	"time"
)

const BasisSchema = "ownward.information-basis/v1"
const MaxCheckItems = 64

// SourceSnapshot 的正文、指纹和直接说明来自同一次权威读取。
type SourceSnapshot struct {
	Information    domain.Information
	Fingerprint    string
	Clarifications []ClarificationSource
}
type ClarificationSource struct {
	Information domain.Information
	Fingerprint string
	Selector    *domain.TextSelector
}
type SourceAuthority interface {
	ReadSource(string) (SourceSnapshot, bool, error)
}

type Clarification struct {
	SourceID       string                    `json:"source_id"`
	SourceRevision uint64                    `json:"source_revision"`
	Evidence       *domain.EvidenceReference `json:"evidence,omitempty"`
	Covered        bool                      `json:"covered"`
}
type ReadFragment struct {
	Field    string `json:"field"`
	Item     int64  `json:"item"`
	Offset   int64  `json:"offset"`
	Text     string `json:"text"`
	Complete bool   `json:"complete"`
}

type InformationRead struct {
	ID                       string                    `json:"id"`
	Revision                 uint64                    `json:"revision"`
	CreatedAt                time.Time                 `json:"created_at"`
	UpdatedAt                time.Time                 `json:"updated_at"`
	LifecycleState           string                    `json:"lifecycle_state"`
	RetrievalTier            string                    `json:"retrieval_tier"`
	ArchivedAt               string                    `json:"archived_at,omitempty"`
	ArchiveOp                string                    `json:"archive_op,omitempty"`
	Original                 *OriginalEvidence         `json:"original,omitempty"`
	Contexts                 []domain.Context          `json:"contexts,omitempty"`
	Relations                []domain.ExplicitRelation `json:"explicit_relations,omitempty"`
	Source                   *domain.Source            `json:"source,omitempty"`
	Organization             OrganizationState         `json:"organization"`
	Clarifications           []Clarification           `json:"clarifications"`
	Fragments                []ReadFragment            `json:"fragments,omitempty"`
	HasUnshownClarifications bool                      `json:"has_unshown_clarifications,omitempty"`
	Basis                    string                    `json:"basis,omitempty"`
	VersionTarget            string                    `json:"version_target"`
	TotalRunes               int64                     `json:"total_runes"`
	OffsetRunes              int64                     `json:"offset_runes"`
	ReturnedRunes            int64                     `json:"returned_runes"`
	HasMore                  bool                      `json:"has_more"`
	NextOffsetRunes          *int64                    `json:"next_offset_runes,omitempty"`
	Continuation             string                    `json:"continuation,omitempty"`
	Content                  string                    `json:"content"`
}

type ReadOptions struct {
	Continuation    string `json:"continuation,omitempty"`
	OffsetRunes     *int64 `json:"offset_runes,omitempty"`
	MaxRunes        *int   `json:"max_runes,omitempty"`
	VersionTarget   string `json:"version_target,omitempty"`
	IncludeArchived bool   `json:"include_archived,omitempty"`
}
type ReadInput struct {
	ID string `json:"id,omitempty"`
	ReadOptions
}

type OriginalEvidence struct {
	OriginalRef string `json:"original_ref"`
	Revision    uint64 `json:"revision"`
}
type EvidenceRead struct {
	ID                       string          `json:"id"`
	SourceID                 string          `json:"source_id,omitempty"`
	SourceRevision           uint64          `json:"source_revision,omitempty"`
	StartRune                int             `json:"start_rune,omitempty"`
	EndRune                  int             `json:"end_rune,omitempty"`
	SourcePrelude            string          `json:"source_prelude,omitempty"`
	Truncated                bool            `json:"truncated,omitempty"`
	Clarifications           []Clarification `json:"clarifications,omitempty"`
	HasUnshownClarifications bool            `json:"has_unshown_clarifications,omitempty"`
	Basis                    string          `json:"basis,omitempty"`
	Text                     string          `json:"text,omitempty"`
	Error                    string          `json:"error,omitempty"`
}
type EvidenceReadInput struct {
	ID           string   `json:"id,omitempty"`
	IDs          []string `json:"ids,omitempty"`
	ContextRunes int      `json:"context_runes,omitempty"`
}
type EvidenceReadPage struct {
	Items      []EvidenceRead `json:"items"`
	Incomplete bool           `json:"incomplete,omitempty"`
	OmittedIDs []string       `json:"omitted_ids,omitempty"`
}
type InformationCheck struct {
	Basis                    string          `json:"-"`
	Clarifications           []Clarification `json:"-"`
	HasUnshownClarifications bool            `json:"-"`
	Index                    int             `json:"index"`
	Status                   string          `json:"status"`
	SourceID                 string          `json:"source_id,omitempty"`
}
type CheckDetail struct {
	Index                    int             `json:"index"`
	Clarifications           []Clarification `json:"clarifications,omitempty"`
	HasUnshownClarifications bool            `json:"has_unshown_clarifications,omitempty"`
}
type CheckResult struct {
	Results []InformationCheck `json:"results"`
	Details []CheckDetail      `json:"details,omitempty"`
}
type systemKey struct{}

func WithInformationSystem(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, systemKey{}, id)
}
func InformationSystem(ctx context.Context) string {
	id, _ := ctx.Value(systemKey{}).(string)
	return id
}
