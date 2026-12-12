package semantics

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/HJSunDev/ownward/internal/domain"
)

const (
	WorkSchema              = "ownward.semantic-work/v1"
	SubmissionSchema        = "ownward.semantic-submission/v1"
	WorkReferenceSchema     = "ownward.semantic-work-reference/v1"
	SubmissionReceiptSchema = "ownward.semantic-submission-receipt/v1"

	SubmissionComplete  = "complete"
	SubmissionUncertain = "uncertain"
)

// Work 是内核交给外部语义能力的有界工作单元。它只包含当前资产和候选上下文，
// 不包含用户正在执行的任务、检索问题或验收答案。
type Work struct {
	OmittedCandidateIDs []string  `json:"omitted_candidate_ids,omitempty"`
	SourceEpoch         uint64    `json:"source_epoch,omitempty"`
	Passages            []Passage `json:"passages"`
	TotalPassages       int       `json:"total_passages"`
	TotalRunes          int64     `json:"total_runes"`
	PageStartRune       int64     `json:"page_start_rune"`
	PageEndRune         int64     `json:"page_end_rune"`
	CoveredEndRune      int64     `json:"covered_end_rune"`
	TargetComplete      bool      `json:"target_complete"`
	NextPassageOffset   *int      `json:"next_passage_offset,omitempty"`
	Omitted             []string  `json:"omitted_fields,omitempty"`

	Schema                   string             `json:"schema"`
	ID                       string             `json:"id"`
	Generation               string             `json:"generation"`
	Asset                    domain.Information `json:"asset"`
	Candidates               []Candidate        `json:"candidates,omitempty"`
	Previous                 *Analysis          `json:"previous_analysis,omitempty"`
	CreatedAt                time.Time          `json:"created_at"`
	OrganizationSchema       string             `json:"organization_schema,omitempty"`
	OrganizationInstructions string             `json:"organization_instructions,omitempty"`
	TargetSnapshot           string             `json:"target_snapshot,omitempty"`
}

// CandidateReference is the durable identity of candidate context. Candidate
// content remains authoritative in the asset store and is resolved only when
// a pending work item is exposed again.
type CandidateReference struct {
	ID                   string  `json:"id" jsonschema:"输入资产身份"`
	Revision             uint64  `json:"revision" jsonschema:"输入资产版本号"`
	SourceEpoch          uint64  `json:"source_epoch,omitempty" jsonschema:"由语义工作领取结果绑定的来源纪元"`
	Basis                string  `json:"basis,omitempty" jsonschema:"工作候选之外另行读取补充材料时取得的 b1-... 依据令牌，用于核验读取后未发生同版本外部更正"`
	Similarity           float64 `json:"semantic_similarity,omitempty"`
	OrganizationSnapshot string  `json:"organization_snapshot,omitempty"`
}

// WorkReference is the compact, rebuildable durable form of Work. It keeps the
// exact work and candidate identities without duplicating authoritative asset
// content in derived state.
type WorkReference struct {
	TargetPassages *int                 `json:"target_passages,omitempty"`
	TargetRunes    *int64               `json:"target_runes,omitempty"`
	Schema         string               `json:"schema"`
	ID             string               `json:"id"`
	Generation     string               `json:"generation"`
	AssetID        string               `json:"asset_id"`
	Revision       uint64               `json:"asset_revision"`
	SourceEpoch    uint64               `json:"source_epoch,omitempty"`
	Candidates     []CandidateReference `json:"candidates,omitempty"`
	Previous       *Analysis            `json:"previous_analysis,omitempty"`
	CreatedAt      time.Time            `json:"created_at"`
	TargetSnapshot string               `json:"target_snapshot,omitempty"`
}

// Capability 标识产生候选判断的外部语义能力。字段描述能力来源，不规定它必须是
// 模型、智能体、服务还是未来其他形态。
type Capability struct {
	ID        string `json:"id" jsonschema:"产生判断的外部语义能力标识，例如 codex"`
	Version   string `json:"version" jsonschema:"产生判断的能力或模型版本"`
	Execution string `json:"execution,omitempty" jsonschema:"可选的执行路径或运行条件"`
}

// Submission 是外部语义能力返回的候选判断。它不能直接成为关系图或长期资产；
// 只有通过内核校验后，才会进入当前派生组织状态。
type Submission struct {
	ExecutionLease string               `json:"execution_lease,omitempty" jsonschema:"宿主在延后组织协议下填入领取凭据；旧调用省略"`
	InputAssets    []CandidateReference `json:"input_assets,omitempty" jsonschema:"宿主实际送入同一次判断的完整资产版本与组织快照引用；同批工作与候选自动继承领取纪元，另行读取的补充材料必须携带读取取得的 basis 以便核验未发生同版本外部更正"`
	Schema         string               `json:"schema" jsonschema:"固定填写 ownward.semantic-submission/v1"`
	WorkID         string               `json:"work_id" jsonschema:"原样复制语义工作的 id"`
	AssetID        string               `json:"asset_id" jsonschema:"原样复制语义工作的 asset.id"`
	Revision       uint64               `json:"asset_revision" jsonschema:"原样复制语义工作的 asset.revision"`
	Capability     Capability           `json:"capability" jsonschema:"产生本次判断的外部语义能力来源"`
	Status         string               `json:"status" jsonschema:"只能填写 complete 或 uncertain。只要能够可靠概括资产本身就填写 complete；没有可靠的关系、场景或主题时在相应字段使用空数组，不能因此填写 uncertain。只有连资产基本含义都无法可靠理解时才填写 uncertain"`
	Uncertainty    string               `json:"uncertainty,omitempty" jsonschema:"仅在 status 为 uncertain 时说明为什么无法可靠理解资产基本含义"`
	Analysis       Analysis             `json:"analysis" jsonschema:"只依据当前语义工作中的资产和候选上下文形成的候选判断"`
	AcceptedAt     time.Time            `json:"accepted_at,omitempty"`
}

// SubmissionReceipt proves which normalized result was accepted without
// retaining a second copy of that result's analysis. The authoritative current
// analysis remains in the derived record.
type SubmissionReceipt struct {
	Schema      string     `json:"schema"`
	WorkID      string     `json:"work_id"`
	AssetID     string     `json:"asset_id"`
	Revision    uint64     `json:"asset_revision"`
	Capability  Capability `json:"capability"`
	Status      string     `json:"status"`
	Uncertainty string     `json:"uncertainty,omitempty"`
	AcceptedAt  time.Time  `json:"accepted_at"`
	SHA256      string     `json:"submission_sha256"`
}

func NewWork(generation string, asset domain.Information, candidates []Candidate, previous *Analysis, now time.Time) (Work, error) {
	work := Work{
		Schema:             WorkSchema,
		Generation:         strings.TrimSpace(generation),
		Asset:              asset,
		Candidates:         append([]Candidate(nil), candidates...),
		CreatedAt:          now.UTC(),
		OrganizationSchema: OrganizationSchema, OrganizationInstructions: OrganizationInstruction(),
	}
	if previous != nil {
		value := *previous
		if value.Organization != nil {
			work.TargetSnapshot = value.Organization.Snapshot
		}
		value.Organization = nil
		work.Previous = &value
	}
	binding := struct {
		Schema         string      `json:"schema"`
		Generation     string      `json:"generation"`
		AssetID        string      `json:"asset_id"`
		Revision       uint64      `json:"revision"`
		Candidates     []Candidate `json:"candidates"`
		TargetSnapshot string      `json:"target_snapshot,omitempty"`
	}{WorkSchema, work.Generation, asset.ID, asset.Revision, work.Candidates, work.TargetSnapshot}
	encoded, err := json.Marshal(binding)
	if err != nil {
		return Work{}, err
	}
	digest := sha256.Sum256(encoded)
	// Each newly issued work is an incarnation. The persisted reference keeps
	// its identity stable across reads/restarts, but superseded work cannot be
	// replayed merely because its raw sources happen to be unchanged.
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return Work{}, err
	}
	work.ID = "sw_" + hex.EncodeToString(digest[:8]) + hex.EncodeToString(nonce[:8])
	if err := work.Validate(); err != nil {
		return Work{}, err
	}
	return work, nil
}

func (w Work) Validate() error {
	if w.Schema != WorkSchema || strings.TrimSpace(w.ID) == "" || strings.TrimSpace(w.Generation) == "" || w.CreatedAt.IsZero() {
		return errors.New("语义工作元数据无效")
	}
	if w.Passages == nil {
		if e := w.Asset.Validate(); e != nil {
			return fmt.Errorf("语义工作资产无效: %w", e)
		}
	} else {
		if e := w.Asset.ValidateMetadata(); e != nil {
			return fmt.Errorf("语义工作资产无效: %w", e)
		}
		if w.TotalPassages < 0 || w.CoveredEndRune < 0 || w.CoveredEndRune > w.TotalRunes || w.PageStartRune < 0 || w.PageEndRune > w.TotalRunes || w.TargetComplete != (w.CoveredEndRune == w.TotalRunes) {
			return errors.New("语义工作覆盖状态无效")
		}
		end := w.PageStartRune
		for i, p := range w.Passages {
			n := int64(utf8.RuneCountInString(p.Text))
			if p.Index < 0 || p.Index >= w.TotalPassages || (i > 0 && p.Index != w.Passages[i-1].Index+1) || p.StartRune != end || n < 1 || n > 2048 || p.EndRune != end+n {
				return errors.New("工作包段落与正文位置不符")
			}
			end = p.EndRune
		}
		if end != w.PageEndRune || len(w.Passages) == 0 && w.TotalRunes != 0 {
			return errors.New("工作包未交付有效的目标区间")
		}
	}
	if len(w.Candidates) > 32 {
		return errors.New("语义工作候选超过限制")
	}
	seen := make(map[string]struct{}, len(w.Candidates))
	for _, candidate := range w.Candidates {
		if strings.TrimSpace(candidate.ID) == "" || candidate.Revision == 0 || candidate.ID == w.Asset.ID {
			return errors.New("语义工作候选无效")
		}
		if _, exists := seen[candidate.ID]; exists {
			return errors.New("语义工作包含重复候选")
		}
		seen[candidate.ID] = struct{}{}
	}
	return nil
}

func ReferenceWork(work Work) (WorkReference, error) {
	if err := work.Validate(); err != nil {
		return WorkReference{}, err
	}
	reference := WorkReference{
		Schema: WorkReferenceSchema, ID: work.ID, Generation: work.Generation,
		AssetID: work.Asset.ID, Revision: work.Asset.Revision, CreatedAt: work.CreatedAt,
		TargetSnapshot: work.TargetSnapshot, SourceEpoch: work.SourceEpoch,
		Candidates: make([]CandidateReference, 0, len(work.Candidates)),
	}
	if work.Previous != nil {
		previous := *work.Previous
		reference.Previous = &previous
	}
	for _, candidate := range work.Candidates {
		snapshot := candidate.OrganizationSnapshot
		if candidate.Organization != nil {
			snapshot = candidate.Organization.Snapshot
		}
		reference.Candidates = append(reference.Candidates, CandidateReference{
			ID: candidate.ID, Revision: candidate.Revision, Similarity: candidate.Similarity, SourceEpoch: candidate.SourceEpoch,
			OrganizationSnapshot: snapshot,
		})
	}
	return reference, reference.Validate()
}

func (w WorkReference) Validate() error {
	if w.Schema != WorkReferenceSchema || strings.TrimSpace(w.ID) == "" || strings.TrimSpace(w.Generation) == "" ||
		strings.TrimSpace(w.AssetID) == "" || w.Revision == 0 || w.CreatedAt.IsZero() {
		return errors.New("语义工作引用元数据无效")
	}
	if len(w.Candidates) > 32 {
		return errors.New("语义工作引用候选超过限制")
	}
	seen := make(map[string]struct{}, len(w.Candidates))
	for _, candidate := range w.Candidates {
		if strings.TrimSpace(candidate.ID) == "" || candidate.Revision == 0 || candidate.ID == w.AssetID ||
			math.IsNaN(candidate.Similarity) || math.IsInf(candidate.Similarity, 0) {
			return errors.New("语义工作引用候选无效")
		}
		if _, exists := seen[candidate.ID]; exists {
			return errors.New("语义工作引用包含重复候选")
		}
		seen[candidate.ID] = struct{}{}
	}
	return nil
}

// ResolveWork restores the public work payload from authoritative assets. The
// caller must provide candidates in reference order and at the exact revision.
func ResolveWork(reference WorkReference, asset domain.Information, candidates []domain.Information) (Work, error) {
	if err := reference.Validate(); err != nil {
		return Work{}, err
	}
	if asset.ID != reference.AssetID || asset.Revision != reference.Revision || len(candidates) != len(reference.Candidates) {
		return Work{}, errors.New("语义工作引用与权威资产不一致")
	}
	work := Work{
		Schema: WorkSchema, ID: reference.ID, Generation: reference.Generation,
		Asset: asset, CreatedAt: reference.CreatedAt,
		OrganizationSchema: OrganizationSchema, OrganizationInstructions: OrganizationInstruction(), TargetSnapshot: reference.TargetSnapshot,
		Candidates: make([]Candidate, 0, len(candidates)),
	}
	if reference.Previous != nil {
		previous := *reference.Previous
		work.Previous = &previous
	}
	for index, candidate := range candidates {
		expected := reference.Candidates[index]
		if candidate.ID != expected.ID || candidate.Revision != expected.Revision {
			return Work{}, errors.New("语义工作候选已被新版本取代")
		}
		work.Candidates = append(work.Candidates, Candidate{
			ID: candidate.ID, Revision: candidate.Revision, Content: candidate.Content,
			Contexts: append([]domain.Context(nil), candidate.Contexts...), Similarity: expected.Similarity,
		})
	}
	return work, work.Validate()
}

func NormalizeSubmission(work Work, value Submission, acceptedAt time.Time, supplemental ...Candidate) (Submission, error) {
	if err := work.Validate(); err != nil {
		return Submission{}, err
	}
	candidates := append(append([]Candidate(nil), work.Candidates...), supplemental...)
	references := make([]CandidateReference, 0, len(candidates))
	for _, candidate := range candidates {
		references = append(references, CandidateReference{ID: candidate.ID, Revision: candidate.Revision, Similarity: candidate.Similarity})
	}
	normalized, err := normalizeSubmission(work.ID, work.Asset, references, value, acceptedAt)
	if err != nil {
		return Submission{}, err
	}
	normalized.Analysis.Organization, err = NormalizeOrganization(work.Asset, normalized.Analysis.Organization, candidates)
	return normalized, err
}

func NormalizeSubmissionReference(reference WorkReference, asset domain.Information, value Submission, acceptedAt time.Time) (Submission, error) {
	if value.Analysis.Organization != nil {
		return Submission{}, errors.New("关系组织必须用完整语义工作核对原文与端点")
	}
	if err := reference.Validate(); err != nil {
		return Submission{}, err
	}
	if asset.ID != reference.AssetID || asset.Revision != reference.Revision {
		return Submission{}, errors.New("语义工作引用与权威资产不一致")
	}
	return normalizeSubmission(reference.ID, asset, reference.Candidates, value, acceptedAt)
}

// NormalizeSubmissionFields validates the finite submission envelope. The
// streaming caller separately validates all organization text and endpoints.
func NormalizeSubmissionFields(reference WorkReference, asset domain.Information, value Submission, acceptedAt time.Time, refs []CandidateReference) (Submission, error) {
	if err := reference.Validate(); err != nil {
		return Submission{}, err
	}
	if asset.ID != reference.AssetID || asset.Revision != reference.Revision {
		return Submission{}, errors.New("语义工作引用与权威资产不一致")
	}
	return normalizeSubmission(reference.ID, asset, refs, value, acceptedAt)
}

func normalizeSubmission(workID string, asset domain.Information, candidatesList []CandidateReference, value Submission, acceptedAt time.Time) (Submission, error) {
	if org := value.Analysis.Organization; org != nil && org.InferredContexts != nil {
		if value.Analysis.Contexts != nil && !slices.Equal(value.Analysis.Contexts, org.InferredContexts) {
			return Submission{}, &ValidationError{Pointer: "/analysis/inferred_contexts", Message: "conflicting inferred contexts", Hint: "provide one set of inferred contexts"}
		}
		value.Analysis.Contexts = org.InferredContexts
		graph := *org
		graph.InferredContexts = nil
		value.Analysis.Organization = &graph
	}

	if value.Schema != SubmissionSchema || value.WorkID != workID || value.AssetID != asset.ID || value.Revision != asset.Revision {
		return Submission{}, errors.New("语义结果与当前工作不一致")
	}
	value.Capability.ID = strings.TrimSpace(value.Capability.ID)
	value.Capability.Version = strings.TrimSpace(value.Capability.Version)
	value.Capability.Execution = strings.TrimSpace(value.Capability.Execution)
	if value.Capability.ID == "" || value.Capability.Version == "" {
		return Submission{}, errors.New("语义结果缺少能力来源")
	}
	value.Status = strings.TrimSpace(value.Status)
	value.Uncertainty = truncate(strings.TrimSpace(value.Uncertainty), 512)
	if value.Status != SubmissionComplete && value.Status != SubmissionUncertain {
		return Submission{}, errors.New("语义结果状态无效：必须是 complete 或 uncertain")
	}
	if value.Status == SubmissionUncertain && value.Uncertainty == "" {
		return Submission{}, errors.New("不确定的语义结果必须说明原因")
	}
	value.Analysis = normalizeAnalysis(asset, value.Analysis)
	candidates := make(map[string]CandidateReference, len(candidatesList))
	for _, candidate := range candidatesList {
		candidates[candidate.ID] = candidate
	}
	for index := range value.Analysis.Relations {
		relation := &value.Analysis.Relations[index]
		candidate, exists := candidates[relation.TargetID]
		if !exists || !IsAllowedRelationType(relation.Type) || !IsAllowedRelationDirection(relation.Direction) ||
			relation.Confidence < 0.75 || relation.Confidence > 1 || math.IsNaN(relation.Confidence) || math.IsInf(relation.Confidence, 0) || strings.TrimSpace(relation.Evidence) == "" {
			return Submission{}, errors.New("语义关系未被当前工作和证据支持")
		}
		relation.TargetRevision = candidate.Revision
		relation.InferredBy = asset.ID
	}
	value.AcceptedAt = acceptedAt.UTC()
	return value, nil
}

func SameSubmission(left, right Submission) bool {
	leftDigest, leftErr := submissionDigest(left)
	rightDigest, rightErr := submissionDigest(right)
	return leftErr == nil && rightErr == nil && leftDigest == rightDigest
}

func NewSubmissionReceipt(value Submission) (SubmissionReceipt, error) {
	if value.Schema != SubmissionSchema || strings.TrimSpace(value.WorkID) == "" || strings.TrimSpace(value.AssetID) == "" ||
		value.Revision == 0 || value.AcceptedAt.IsZero() {
		return SubmissionReceipt{}, errors.New("语义结果不能形成有效回执")
	}
	digest, err := submissionDigest(value)
	if err != nil {
		return SubmissionReceipt{}, err
	}
	receipt := SubmissionReceipt{
		Schema: SubmissionReceiptSchema, WorkID: value.WorkID, AssetID: value.AssetID,
		Revision: value.Revision, Capability: value.Capability, Status: value.Status,
		Uncertainty: value.Uncertainty, AcceptedAt: value.AcceptedAt.UTC(), SHA256: digest,
	}
	return receipt, receipt.Validate()
}

func (r SubmissionReceipt) Validate() error {
	decoded, err := hex.DecodeString(strings.TrimSpace(r.SHA256))
	if r.Schema != SubmissionReceiptSchema || strings.TrimSpace(r.WorkID) == "" || strings.TrimSpace(r.AssetID) == "" ||
		r.Revision == 0 || r.AcceptedAt.IsZero() || strings.TrimSpace(r.Capability.ID) == "" || strings.TrimSpace(r.Capability.Version) == "" ||
		(r.Status != SubmissionComplete && r.Status != SubmissionUncertain) || err != nil || len(decoded) != sha256.Size {
		return errors.New("语义提交回执无效")
	}
	if r.Status == SubmissionUncertain && strings.TrimSpace(r.Uncertainty) == "" {
		return errors.New("不确定语义提交回执缺少原因")
	}
	return nil
}

func (r SubmissionReceipt) Matches(value Submission) bool {
	if err := r.Validate(); err != nil {
		return false
	}
	digest, err := submissionDigest(value)
	return err == nil && digest == r.SHA256
}

func submissionDigest(value Submission) (string, error) {
	value.AcceptedAt = time.Time{}
	value.Capability.Execution = ""
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

type ValidationError struct {
	Pointer string `json:"pointer"`
	Message string `json:"message"`
	Hint    string `json:"hint"`
}

func (e *ValidationError) Error() string { v, _ := json.Marshal(e); return string(v) }
