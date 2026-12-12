package boundedstore

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/semantics"
)

const (
	maxCompactHeaderBytes = 16 * 1024 * 1024
	vectorHeaderVersion   = 2
	vectorHeaderBytes     = 4 + 3*vectorDimensions*8 + 2*8 // 12,308 bytes (< 16,349 maxLocal on 16 KiB ROWID page)
)

func parseIntID(s string) (int64, error) {
	if s == "" || s[0] < '1' || s[0] > '9' {
		return 0, errors.New("内部标识格式无效")
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v <= 0 || strconv.FormatInt(v, 10) != s {
		return 0, errors.New("内部标识格式无效")
	}
	return v, nil
}

func formatIntID(id int64) string {
	if id <= 0 {
		return ""
	}
	return strconv.FormatInt(id, 10)
}

// encodeVectorBytes losslessly encodes 512 little-endian float32 bytes (2048 B)
// via 4-byte-plane transpose + raw flate (level 3). If the compressed form with
// 1-byte header (0x01) is not strictly shorter than 2048 bytes, it stores raw
// 2048 bytes directly (length == 2048).
func encodeVectorBytes(raw []byte) []byte {
	if len(raw) != vectorDimensions*4 {
		out := make([]byte, len(raw))
		copy(out, raw)
		return out
	}
	var shuffled [vectorDimensions * 4]byte
	for i := 0; i < vectorDimensions; i++ {
		shuffled[i] = raw[i*4]
		shuffled[vectorDimensions+i] = raw[i*4+1]
		shuffled[2*vectorDimensions+i] = raw[i*4+2]
		shuffled[3*vectorDimensions+i] = raw[i*4+3]
	}
	var buf bytes.Buffer
	buf.Grow(vectorDimensions * 4)
	buf.WriteByte(0x01)
	fw, err := flate.NewWriter(&buf, 3)
	if err == nil {
		_, wErr := fw.Write(shuffled[:])
		cErr := fw.Close()
		if wErr == nil && cErr == nil && buf.Len() < len(raw) {
			out := make([]byte, buf.Len())
			copy(out, buf.Bytes())
			return out
		}
	}
	out := make([]byte, len(raw))
	copy(out, raw)
	return out
}

// decodeRawVectorBytes decodes raw or plane-transposed flate vector bytes and
// verifies exact byte length (2048 B) and SHA-256 against the pre-normalization
// raw little-endian digest.
func decodeRawVectorBytes(data, digest []byte) ([]byte, error) {
	const wantLen = vectorDimensions * 4
	if len(digest) != 32 {
		return nil, errors.New("原向量格式损坏")
	}
	var raw []byte
	switch {
	case len(data) == wantLen:
		raw = make([]byte, wantLen)
		copy(raw, data)
	case len(data) >= 2 && len(data) < wantLen && data[0] == 0x01:
		fr := flate.NewReader(bytes.NewReader(data[1:]))
		var shuffled [wantLen + 1]byte
		n := 0
		for n < len(shuffled) {
			k, err := fr.Read(shuffled[n:])
			n += k
			if err == io.EOF {
				break
			}
			if err != nil {
				_ = fr.Close()
				return nil, errors.New("原向量压缩流损坏")
			}
		}
		_ = fr.Close()
		if n != wantLen {
			return nil, errors.New("原向量解码长度不匹配")
		}
		raw = make([]byte, wantLen)
		for i := 0; i < vectorDimensions; i++ {
			raw[i*4] = shuffled[i]
			raw[i*4+1] = shuffled[vectorDimensions+i]
			raw[i*4+2] = shuffled[2*vectorDimensions+i]
			raw[i*4+3] = shuffled[3*vectorDimensions+i]
		}
	default:
		return nil, errors.New("原向量格式损坏")
	}
	actual := sha256.Sum256(raw)
	if actual != *(*[32]byte)(digest) {
		return nil, errors.New("原向量校验失败")
	}
	return raw, nil
}

func roundUpFloat32(r float64) float32 {
	if r <= 0 {
		return 0
	}
	r32 := float32(r)
	if float64(r32) < r {
		r32 = math.Nextafter32(r32, float32(math.Inf(1)))
	}
	return r32
}

func filterPageKey(blockID int64, level, page int) int64 {
	return (blockID << 16) | (int64(level&1) << 15) | int64(page&0x7fff)
}

func filterPageKeyBounds(blockID int64) (int64, int64) {
	return blockID << 16, (blockID + 1) << 16
}

func encodeVectorHeader(h vectorHeader) []byte {
	out := make([]byte, vectorHeaderBytes)
	binary.LittleEndian.PutUint32(out[0:4], vectorHeaderVersion)
	off := 4
	for _, arr := range []*[vectorDimensions]float64{&h.Lo, &h.Width, &h.Center} {
		for i := 0; i < vectorDimensions; i++ {
			binary.LittleEndian.PutUint64(out[off:off+8], math.Float64bits(arr[i]))
			off += 8
		}
	}
	binary.LittleEndian.PutUint64(out[off:off+8], math.Float64bits(h.Radius))
	binary.LittleEndian.PutUint64(out[off+8:off+16], math.Float64bits(h.MaxNorm))
	return out
}

func decodeVectorHeader(data, digest []byte) (vectorHeader, bool) {
	var h vectorHeader
	if len(data) != vectorHeaderBytes || !checkedBlob(data, digest) {
		return h, false
	}
	ver := binary.LittleEndian.Uint32(data[0:4])
	if ver != vectorHeaderVersion {
		return h, false
	}
	h.Version = int(ver)
	off := 4
	for _, arr := range []*[vectorDimensions]float64{&h.Lo, &h.Width, &h.Center} {
		for i := 0; i < vectorDimensions; i++ {
			v := math.Float64frombits(binary.LittleEndian.Uint64(data[off : off+8]))
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return vectorHeader{}, false
			}
			arr[i] = v
			off += 8
		}
	}
	h.Radius = math.Float64frombits(binary.LittleEndian.Uint64(data[off : off+8]))
	h.MaxNorm = math.Float64frombits(binary.LittleEndian.Uint64(data[off+8 : off+16]))
	if math.IsNaN(h.Radius) || math.IsInf(h.Radius, 0) || h.Radius < 0 ||
		math.IsNaN(h.MaxNorm) || math.IsInf(h.MaxNorm, 0) || h.MaxNorm < 0 {
		return vectorHeader{}, false
	}
	return h, true
}

type compactOrgHeader struct {
	BodyVector    bool                           `json:"bv,omitempty"`
	Schema        string                         `json:"sc,omitempty"`
	GeneratedAt   time.Time                      `json:"ga"`
	Provider      string                         `json:"pr,omitempty"`
	Error         string                         `json:"er,omitempty"`
	InputsKnown   bool                           `json:"ik,omitempty"`
	InputAssets   []semantics.CandidateReference `json:"ia,omitempty"`
	Summary       string                         `json:"su,omitempty"`
	Cues          []semantics.Cue                `json:"cu,omitempty"`
	Topics        []string                       `json:"tp,omitempty"`
	Contexts      []semantics.InferredContext    `json:"cx,omitempty"`
	Relations     []semantics.Relation           `json:"rl,omitempty"`
	HasOrg        bool                           `json:"ho,omitempty"`
	OrgSchema     string                         `json:"os,omitempty"`
	WorkRef       *semantics.WorkReference       `json:"wr,omitempty"`
	Receipt       *semantics.SubmissionReceipt   `json:"rc,omitempty"`
	UseGenSpace   bool                           `json:"gs,omitempty"`
	ExplicitSpace string                         `json:"es,omitempty"`
}

func encodeCompactHeader(rec derived.Record, genSpace string, hasOrg bool, orgSchema string) ([]byte, error) {
	ch := compactOrgHeader{BodyVector: rec.BodyVector,
		GeneratedAt: rec.GeneratedAt,
		Provider:    rec.Provider,
		Error:       rec.Error,
		InputsKnown: rec.InputsKnown,
		InputAssets: rec.InputAssets,
		Summary:     rec.Analysis.Summary,
		Cues:        rec.Analysis.Cues,
		Topics:      rec.Analysis.Topics,
		Contexts:    rec.Analysis.Contexts,
		Relations:   rec.Analysis.Relations,
		HasOrg:      hasOrg,
		WorkRef:     rec.SemanticWorkReference,
		Receipt:     rec.SemanticReceipt,
	}
	if rec.Schema != "" && rec.Schema != CurrentDerivedSchema {
		ch.Schema = rec.Schema
	}
	if hasOrg && orgSchema != "" && orgSchema != semantics.OrganizationSchema {
		ch.OrgSchema = orgSchema
	}
	if rec.EmbeddingSpace != "" {
		if genSpace != "" && rec.EmbeddingSpace == genSpace {
			ch.UseGenSpace = true
		} else {
			ch.ExplicitSpace = rec.EmbeddingSpace
		}
	}
	return encodeHeaderBlob(ch)
}
func encodeHeaderBlob(ch compactOrgHeader) ([]byte, error) {
	rawJSON, err := json.Marshal(ch)
	if err != nil {
		return nil, err
	}
	var comp bytes.Buffer
	comp.Grow(len(rawJSON))
	comp.WriteByte(0x01)
	fw, err := flate.NewWriter(&comp, 3)
	if err == nil {
		_, wErr := fw.Write(rawJSON)
		cErr := fw.Close()
		if wErr == nil && cErr == nil && comp.Len() < 1+len(rawJSON) {
			out := make([]byte, comp.Len())
			copy(out, comp.Bytes())
			return out, nil
		}
	}
	out := make([]byte, 1+len(rawJSON))
	out[0] = 0x00
	copy(out[1:], rawJSON)
	return out, nil
}

func decodeCompactHeaderBlob(blob []byte) (compactOrgHeader, error) {
	var ch compactOrgHeader
	if len(blob) < 2 {
		return ch, errors.New("组织头部记录损坏")
	}
	var jsonBytes []byte
	switch blob[0] {
	case 0x00:
		if len(blob)-1 > maxCompactHeaderBytes {
			return ch, errors.New("组织头部记录超出上限")
		}
		jsonBytes = blob[1:]
	case 0x01:
		fr := flate.NewReader(bytes.NewReader(blob[1:]))
		raw, err := io.ReadAll(io.LimitReader(fr, maxCompactHeaderBytes+1))
		_ = fr.Close()
		if err != nil || len(raw) > maxCompactHeaderBytes {
			return ch, errors.New("组织头部压缩数据无效")
		}
		jsonBytes = raw
	default:
		return ch, errors.New("不支持的组织头部编码")
	}
	if err := json.Unmarshal(jsonBytes, &ch); err != nil {
		return ch, err
	}
	return ch, nil
}

func reconstructHeaderRecord(ch compactOrgHeader, asset string, revision uint64, snapshot, status, genSpace string) derived.Record {
	sc := ch.Schema
	if sc == "" {
		sc = CurrentDerivedSchema
	}
	space := ch.ExplicitSpace
	if ch.UseGenSpace {
		space = genSpace
	}
	rec := derived.Record{
		InputsKnown:           ch.InputsKnown,
		InputAssets:           ch.InputAssets,
		Schema:                sc,
		AssetID:               asset,
		AssetRevision:         revision,
		GeneratedAt:           ch.GeneratedAt,
		BodyVector:            ch.BodyVector,
		Provider:              ch.Provider,
		Status:                status,
		Error:                 ch.Error,
		SemanticWorkReference: ch.WorkRef,
		SemanticReceipt:       ch.Receipt,
		EmbeddingSpace:        space,
		Analysis: semantics.Analysis{
			Summary:   ch.Summary,
			Cues:      ch.Cues,
			Topics:    ch.Topics,
			Contexts:  ch.Contexts,
			Relations: ch.Relations,
		},
	}
	if ch.HasOrg {
		orgSc := ch.OrgSchema
		if orgSc == "" {
			orgSc = semantics.OrganizationSchema
		}
		rec.Analysis.Organization = &semantics.Organization{
			Schema:   orgSc,
			Snapshot: snapshot,
		}
	}
	return rec
}

func buildOrganizationPrefixJSON(rec derived.Record) ([]byte, error) {
	var buf bytes.Buffer
	enc := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		_, err = buf.Write(b)
		return err
	}
	buf.WriteString(`{"schema":`)
	if err := enc(rec.Schema); err != nil {
		return nil, err
	}
	buf.WriteString(`,"asset_id":`)
	if err := enc(rec.AssetID); err != nil {
		return nil, err
	}
	buf.WriteString(`,"asset_revision":`)
	buf.WriteString(strconv.FormatUint(rec.AssetRevision, 10))
	if rec.SourceEpoch != 0 {
		buf.WriteString(`,"source_epoch":`)
		buf.WriteString(strconv.FormatUint(rec.SourceEpoch, 10))
	}
	buf.WriteString(`,"generated_at":`)
	if err := enc(rec.GeneratedAt); err != nil {
		return nil, err
	}
	buf.WriteString(`,"provider":`)
	if err := enc(rec.Provider); err != nil {
		return nil, err
	}
	buf.WriteString(`,"status":`)
	if err := enc(rec.Status); err != nil {
		return nil, err
	}
	if rec.Error != "" {
		buf.WriteString(`,"error":`)
		if err := enc(rec.Error); err != nil {
			return nil, err
		}
	}
	if rec.InputsKnown {
		buf.WriteString(`,"inputs_known":true`)
	}
	if len(rec.InputAssets) > 0 {
		buf.WriteString(`,"input_assets":`)
		if err := enc(rec.InputAssets); err != nil {
			return nil, err
		}
	}
	if rec.SemanticWorkReference != nil {
		buf.WriteString(`,"semantic_work_reference":`)
		if err := enc(rec.SemanticWorkReference); err != nil {
			return nil, err
		}
	}
	if rec.SemanticReceipt != nil {
		buf.WriteString(`,"semantic_receipt":`)
		if err := enc(rec.SemanticReceipt); err != nil {
			return nil, err
		}
	}
	if rec.BodyVector {
		buf.WriteString(`,"body_vector":true`)
	}
	if rec.EmbeddingSpace != "" {
		buf.WriteString(`,"embedding_space":`)
		if err := enc(rec.EmbeddingSpace); err != nil {
			return nil, err
		}
	}
	buf.WriteString(`,"analysis":{"summary":`)
	if err := enc(rec.Analysis.Summary); err != nil {
		return nil, err
	}
	buf.WriteString(`,"cues":`)
	if rec.Analysis.Cues == nil {
		buf.WriteString("[]")
	} else if err := enc(rec.Analysis.Cues); err != nil {
		return nil, err
	}
	buf.WriteString(`,"topics":`)
	if rec.Analysis.Topics == nil {
		buf.WriteString("[]")
	} else if err := enc(rec.Analysis.Topics); err != nil {
		return nil, err
	}
	if len(rec.Analysis.Contexts) > 0 {
		buf.WriteString(`,"inferred_contexts":`)
		if err := enc(rec.Analysis.Contexts); err != nil {
			return nil, err
		}
	}
	if len(rec.Analysis.Relations) > 0 {
		buf.WriteString(`,"relations":`)
		if err := enc(rec.Analysis.Relations); err != nil {
			return nil, err
		}
	}
	buf.WriteString(`,"organization":`)
	return buf.Bytes(), nil
}

type defaultNullReader struct {
	src     io.Reader
	readAny bool
	done    bool
}

func (d *defaultNullReader) Read(p []byte) (int, error) {
	if d.done {
		return 0, io.EOF
	}
	n, err := d.src.Read(p)
	if n > 0 {
		d.readAny = true
		return n, err
	}
	if err == io.EOF && !d.readAny {
		d.done = true
		k := copy(p, "null")
		if k < 4 {
			d.src = strings.NewReader("null"[k:])
			d.done = false
			d.readAny = true
			return k, nil
		}
		return 4, io.EOF
	}
	return n, err
}

type reassembledOrgReader struct {
	r     io.Reader
	close func() error
}

func (x *reassembledOrgReader) Read(p []byte) (int, error) { return x.r.Read(p) }
func (x *reassembledOrgReader) Close() error {
	if x.close != nil {
		fn := x.close
		x.close = nil
		return fn()
	}
	return nil
}

func canonicalOrganizationStatus(status string) bool {
	return status == "indexing" || status == "local_vector_ready" || status == "organized"
}
func resolvedOrganizationStatus(status string, vector bool, receipt *semantics.SubmissionReceipt) string {
	if canonicalOrganizationStatus(status) {
		return status
	}
	if !vector {
		return "indexing"
	}
	if receipt != nil && receipt.Status == semantics.SubmissionComplete {
		return "organized"
	}
	return "local_vector_ready"
}
func readOrganizationHeader(ctx context.Context, q queryer, orgID int64, snapshotOverride string) (derived.Record, bool, error) {
	var blob []byte
	var asset, snapshot, status, genSpace string
	var revision, sourceEpoch uint64
	err := q.QueryRowContext(ctx, `SELECT h.data,o.asset,o.revision,o.source_epoch,o.snapshot,o.status,g.space
 FROM organization_headers h
 JOIN organizations o ON o.id=h.organization
 JOIN generations g ON g.seq=o.gen_id
 WHERE h.organization=?`, orgID).Scan(&blob, &asset, &revision, &sourceEpoch, &snapshot, &status, &genSpace)
	if err != nil {
		return derived.Record{}, false, err
	}
	ch, err := decodeCompactHeaderBlob(blob)
	if err != nil {
		return derived.Record{}, false, err
	}
	if snapshotOverride != "" {
		snapshot = snapshotOverride
	}
	rec := reconstructHeaderRecord(ch, asset, revision, snapshot, status, genSpace)
	rec.SourceEpoch = sourceEpoch
	if !canonicalOrganizationStatus(status) {
		var hasVector bool
		if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM vectors WHERE organization=?)", orgID).Scan(&hasVector); err != nil {
			return derived.Record{}, false, err
		}
		rec.Status = resolvedOrganizationStatus(status, hasVector, rec.SemanticReceipt)
	}
	if ref := rec.SemanticWorkReference; ref != nil {
		ref.SourceEpoch = sourceEpoch
	}
	// Candidate metadata describes the original selection. Its effective epochs come from
	// the dependency rows that authorize this organization, including history-only carry-forward.
	if len(rec.InputAssets) > 0 || (rec.SemanticWorkReference != nil && len(rec.SemanticWorkReference.Candidates) > 0) {
		type key struct {
			id       string
			revision uint64
			snapshot string
		}
		epochs := map[key]uint64{}
		rows, err := q.QueryContext(ctx, "SELECT asset,revision,snapshot,source_epoch FROM dependencies WHERE organization=?", orgID)
		if err != nil {
			return derived.Record{}, false, err
		}
		defer rows.Close()
		for rows.Next() {
			var k key
			var epoch uint64
			if err := rows.Scan(&k.id, &k.revision, &k.snapshot, &epoch); err != nil {
				return derived.Record{}, false, err
			}
			epochs[k] = epoch
		}
		if err := rows.Err(); err != nil {
			return derived.Record{}, false, err
		}
		hydrate := func(refs []semantics.CandidateReference) error {
			for i := range refs {
				r := &refs[i]
				if r.ID == asset {
					r.SourceEpoch = sourceEpoch
					continue
				}
				e, ok := epochs[key{r.ID, r.Revision, r.OrganizationSnapshot}]
				if !ok {
					return errors.New("组织引用缺少依赖记录")
				}
				r.SourceEpoch = e
			}
			return nil
		}
		if err := hydrate(rec.InputAssets); err != nil {
			return derived.Record{}, false, err
		}
		if ref := rec.SemanticWorkReference; ref != nil {
			if err := hydrate(ref.Candidates); err != nil {
				return derived.Record{}, false, err
			}
		}
	}
	return rec, ch.HasOrg, nil
}

func (s *Store) openReassembledOrganization(ctx context.Context, version OrganizationVersion) (io.ReadCloser, error) {
	orgID, err := parseIntID(version.ID)
	if err != nil {
		return nil, sql.ErrNoRows
	}
	c, done, err := s.snapshotReader(ctx)
	if err != nil {
		return nil, err
	}
	rec, hasOrg, err := readOrganizationHeader(ctx, c, orgID, version.Snapshot)
	if err != nil {
		done()
		return nil, err
	}
	prefix, err := buildOrganizationPrefixJSON(rec)
	if err != nil {
		done()
		return nil, err
	}
	if !hasOrg {
		done()
		full := append(prefix, "null}}"...)
		return io.NopCloser(bytes.NewReader(full)), nil
	}
	rows, err := c.QueryContext(ctx, "SELECT bytes FROM organization_chunks WHERE organization=? ORDER BY ordinal", orgID)
	if err != nil {
		done()
		return nil, err
	}
	cr := &chunkReader{ctx: ctx, rows: rows, release: done}
	return &reassembledOrgReader{
		r:     io.MultiReader(bytes.NewReader(prefix), &defaultNullReader{src: cr}, strings.NewReader("}}")),
		close: cr.Close,
	}, nil
}

type compactGraphRelation struct {
	TargetRevision uint64  `json:"r,omitempty"`
	Confidence     float64 `json:"c"`
	Evidence       string  `json:"e,omitempty"`
	Direction      string  `json:"d,omitempty"`
	InferredBy     string  `json:"i,omitempty"`
}

func encodeUngroundedRelation(r semantics.Relation) ([]byte, error) {
	return json.Marshal(compactGraphRelation{
		TargetRevision: r.TargetRevision,
		Confidence:     r.Confidence,
		Evidence:       r.Evidence,
		Direction:      r.Direction,
		InferredBy:     r.InferredBy,
	})
}

func decodeUngroundedRelation(data []byte, linkSource, linkTarget, linkType string) (semantics.Relation, error) {
	var c compactGraphRelation
	if err := json.Unmarshal(data, &c); err != nil {
		return semantics.Relation{}, err
	}
	targetID := linkTarget
	if c.Direction == "incoming" {
		targetID = linkSource
	}
	return semantics.Relation{
		Type:           linkType,
		TargetID:       targetID,
		TargetRevision: c.TargetRevision,
		Confidence:     c.Confidence,
		Evidence:       c.Evidence,
		Direction:      c.Direction,
		InferredBy:     c.InferredBy,
	}, nil
}
