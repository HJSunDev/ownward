package contract

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/semantics"
)

const EvidenceSearchTimeout = 8 * time.Second

var ErrSearchSnapshotChanged = errors.New("检索快照或排序模式已变化，请从首包重新检索")

// OrganizationState is the stable product-level view of derived organization.
// It deliberately exposes neither the derived store nor a kernel implementation.
type OrganizationState struct {
	Revision          uint64 `json:"revision,omitempty"`
	ExecutionIdentity string `json:"execution_identity,omitempty"`
	Relations         string `json:"relations,omitempty"`
	Status            string `json:"status"`
	Provider          string `json:"provider,omitempty"`
	Error             string `json:"error,omitempty"`
	RequiredAction    string `json:"required_action,omitempty"`
}

type MutationResult struct {
	ID                       string            `json:"id"`
	Revision                 uint64            `json:"revision"`
	CreatedAt                time.Time         `json:"created_at,omitzero"`
	UpdatedAt                time.Time         `json:"updated_at,omitzero"`
	Contexts                 []domain.Context  `json:"contexts,omitempty"`
	Organization             OrganizationState `json:"organization"`
	Clarifications           []Clarification   `json:"clarifications,omitempty"`
	HasUnshownClarifications bool              `json:"has_unshown_clarifications,omitempty"`
	Basis                    string            `json:"basis,omitempty"`
}

type MutationBatchResult struct {
	Result *MutationResult `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

type CreateInput struct {
	ClientOperationID string

	Content   string
	Contexts  []domain.Context
	Relations []domain.ExplicitRelation
	Source    domain.Source
}

type TextPatch struct {
	Selector    *domain.TextSelector `json:"selector,omitempty"`
	StartRune   *int64               `json:"start_rune,omitempty"`
	EndRune     *int64               `json:"end_rune,omitempty"`
	Replacement string               `json:"replacement"`
}

type UpdateInput struct {
	Patches           []TextPatch
	ClientOperationID string

	ID               string
	ExpectedRevision uint64
	KeepOriginal     bool

	Content   *string
	Contexts  *[]domain.Context
	Relations *[]domain.ExplicitRelation
	Source    *domain.Source
}

type SearchInput struct {
	Query                    string
	Contexts                 []domain.Context
	Limit                    int
	Cursor                   string
	OrganizationOffset       int
	DisableRelationExpansion bool
}

type SearchResult struct {
	LifecycleState           string                     `json:"lifecycle_state"`
	RetrievalTier            string                     `json:"retrieval_tier"`
	ArchivedAt               string                     `json:"archived_at,omitempty"`
	ArchiveOp                string                     `json:"archive_op,omitempty"`
	Relations                []RelationEvidence         `json:"relations,omitempty"`
	ID                       string                     `json:"id"`
	Kind                     domain.InformationKind     `json:"kind,omitempty"`
	Revision                 uint64                     `json:"revision,omitempty"`
	UsableDirectly           bool                       `json:"usable_directly"`
	Content                  string                     `json:"content,omitempty"`
	Basis                    string                     `json:"basis,omitempty"`
	Clarifications           []Clarification            `json:"clarifications,omitempty"`
	HasUnshownClarifications bool                       `json:"has_unshown_clarifications,omitempty"`
	Summary                  string                     `json:"summary,omitempty"`
	Evidence                 []domain.EvidenceReference `json:"evidence,omitempty"`
	Contexts                 []domain.Context           `json:"contexts,omitempty"`
	Score                    float64                    `json:"score"`
	Signals                  []string                   `json:"signals"`
}

type SearchPage struct {
	Results             []SearchResult       `json:"results"`
	VectorDegraded      bool                 `json:"vector_degraded"`
	Incomplete          bool                 `json:"incomplete,omitempty"`
	ReturnedCount       int                  `json:"returned_count,omitempty"`
	NextCursor          string               `json:"next_cursor,omitempty"`
	PendingOrganization *PendingOrganization `json:"pending_organization,omitempty"`
}

type SearchPageCapability interface {
	SearchPage(context.Context, SearchInput) (SearchPage, error)
}

type EvidenceSearchInput struct {
	SourceID string `json:"source_id"`
	Query    string `json:"query"`
	Limit    int    `json:"limit,omitempty"`
	Cursor   string `json:"cursor,omitempty"`
}
type EvidenceSearchPage struct {
	Evidence       []domain.EvidenceReference `json:"evidence"`
	VectorDegraded bool                       `json:"vector_degraded"`
	Incomplete     bool                       `json:"incomplete,omitempty"`
	NextCursor     string                     `json:"next_cursor,omitempty"`
}

type NavigationNode struct {
	ID        string                 `json:"id"`
	Kind      domain.InformationKind `json:"kind"`
	Summary   string                 `json:"summary"`
	Contexts  []domain.Context       `json:"contexts,omitempty"`
	Cues      []semantics.Cue        `json:"cues,omitempty"`
	UpdatedAt time.Time              `json:"updated_at"`
}

// NavigationEdge is a product result, not a derived-index record.
type NavigationPart struct {
	ID       string `json:"id"`
	Index    int    `json:"index"`
	Complete bool   `json:"complete"`
}
type NavigationField struct {
	Field    string          `json:"field"`
	Item     int64           `json:"item"`
	Value    json.RawMessage `json:"value,omitempty"`
	Fragment *ReadFragment   `json:"fragment,omitempty"`
}
type NavigationEdge struct {
	Part       *NavigationPart   `json:"part,omitempty"`
	Fields     []NavigationField `json:"fields,omitempty"`
	Grounded   *RelationEvidence `json:"grounded,omitempty"`
	SourceID   string            `json:"source_id"`
	TargetID   string            `json:"target_id"`
	Type       string            `json:"type"`
	Confidence float64           `json:"confidence,omitempty"`
	Evidence   string            `json:"evidence,omitempty"`
	Depth      int               `json:"depth"`
}

// MarshalJSON preserves the two public edge shapes for in-process callers.
func (edge NavigationEdge) MarshalJSON() ([]byte, error) {
	if edge.Part != nil {
		return json.Marshal(struct {
			Part   *NavigationPart   `json:"part"`
			Fields []NavigationField `json:"fields"`
		}{edge.Part, edge.Fields})
	}
	type wholeEdge NavigationEdge
	return json.Marshal(wholeEdge(edge))
}

type NavigationResult struct {
	Edges          []NavigationEdge `json:"edges"`
	Nodes          []NavigationNode `json:"nodes"`
	Incomplete     bool             `json:"incomplete,omitempty"`
	ResumeRequires []string         `json:"resume_requires,omitempty"`
	Continuation   string           `json:"continuation,omitempty"`
}

// RelationEvidence keeps the same source-read contract as ordinary evidence.
// A path locates material; it does not assert a transitive conclusion.
type RelationEvidence struct {
	ID         string                     `json:"id"`
	Origin     string                     `json:"origin"`
	Type       string                     `json:"type"`
	Meaning    string                     `json:"meaning"`
	Source     domain.EvidenceReference   `json:"source"`
	Target     domain.EvidenceReference   `json:"target"`
	Context    []domain.EvidenceReference `json:"context,omitempty"`
	Conditions []domain.EvidenceReference `json:"conditions,omitempty"`
}

type SemanticSubmissionResult struct {
	WorkID       string            `json:"work_id"`
	Organization OrganizationState `json:"organization,omitempty,omitzero"`
	Error        string            `json:"error,omitempty"`
}

// ProductCapability is the versioned, in-process product waist used by access
// adapters. Its values describe product semantics and contain no storage,
// model, protocol, or deployment types.
type ProductCapability interface {
	Rules(context.Context) string
	Create(context.Context, CreateInput) (MutationResult, error)
	CreateBatch(context.Context, []CreateInput) ([]MutationBatchResult, error)
	Update(context.Context, UpdateInput) (MutationResult, error)
	Read(context.Context, string) (domain.Information, error)
	ReadEvidence(context.Context, string) (domain.Evidence, error)
	ReadInformation(context.Context, string, ...ReadOptions) (InformationRead, error)
	ReadEvidenceWithBasis(context.Context, string) (EvidenceRead, error)
	CheckInformation(context.Context, []string) ([]InformationCheck, error)
	SearchEvidence(context.Context, EvidenceSearchInput) ([]domain.EvidenceReference, error)
	Search(context.Context, SearchInput) ([]SearchResult, error)
	Navigate(context.Context, []string, []string, int, int) (NavigationResult, error)
	SemanticWork(context.Context, int) ([]semantics.Work, error)
	SemanticWorkFor(context.Context, []string) ([]semantics.Work, error)
	SubmitSemantic(context.Context, semantics.Submission) (OrganizationState, error)
	SubmitSemanticBatch(context.Context, []semantics.Submission) ([]SemanticSubmissionResult, error)
	SemanticStatus() map[string]int
	Organization(string) (OrganizationState, error)
	LifecycleControl
}

// OrganizationJobCapability is an opt-in extension of the product contract.
type OrganizationJobCapability interface {
	OrganizationJobs(context.Context, OrganizationJobRequest) (OrganizationJobResult, error)
}

type OrganizationJobRequest struct {
	AfterAssetID string `json:"after_asset_id,omitempty" jsonschema:"宿主遍历待办的资产游标；仅claim有效"`
	Background   bool   `json:"background,omitempty" jsonschema:"后台领取使用同一内核共享的单执行名额"`
	RequestID    string `json:"request_id,omitempty" jsonschema:"claim必填：每次领取使用唯一请求ID；不确定结果的重试沿用原ID"`
	Action       string `json:"action" jsonschema:"claim、renew、release 或 wait"`
	AssetID      string `json:"asset_id,omitempty"`
	Lease        string `json:"lease,omitempty"`
	LeaseSeconds int    `json:"lease_seconds,omitempty" jsonschema:"执行凭据有效期，1 到 600 秒，默认 300 秒"`
	WaitSeconds  int    `json:"wait_seconds,omitempty" jsonschema:"wait 最长等待，0 到 30 秒"`
}

type OrganizationLease struct {
	AssetID    string    `json:"asset_id"`
	Revision   uint64    `json:"revision"`
	Generation string    `json:"generation"`
	Lease      string    `json:"lease"`
	ExpiresAt  time.Time `json:"expires_at"`
}

type OrganizationJobResult struct {
	Available bool               `json:"available"`
	Claim     *OrganizationLease `json:"claim,omitempty"`
}

// DeferredOrganizationV1 opts a capable host into leased organization work.
// Omission preserves the existing synchronous preparation contract.
const DeferredOrganizationV1 = "deferred-v1"

type PendingOrganizationAsset struct {
	ID             string `json:"id"`
	Kind           string `json:"kind,omitempty"`
	Revision       uint64 `json:"revision"`
	Excerpt        string `json:"excerpt,omitempty"`
	Status         string `json:"status"`
	RequiredAction string `json:"required_action"`
}
type PendingOrganization struct {
	Total  int                        `json:"total"`
	Assets []PendingOrganizationAsset `json:"assets"`
}
