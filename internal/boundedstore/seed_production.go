package boundedstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/retrieval"
	"github.com/HJSunDev/ownward/internal/semantics"
	"github.com/HJSunDev/ownward/internal/semanticstream"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

func deterministicPayloadID(assetID string, revision uint64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("payload:%s:%d", assetID, revision)))
	return hex.EncodeToString(sum[:24])
}

func resolveSelectorInString(body, prefix, exact, suffix string) (GraphSpan, error) {
	if exact == "" || len(prefix)+len(exact)+len(suffix) > len(body) {
		return GraphSpan{}, streamjson.ErrSelectorMismatch
	}
	pat := prefix + exact + suffix
	idx := strings.Index(body, pat)
	if idx < 0 {
		return GraphSpan{}, streamjson.ErrSelectorMismatch
	}
	if idx+1 < len(body) && strings.Index(body[idx+1:], pat) >= 0 {
		return GraphSpan{}, streamjson.ErrSelectorAmbiguous
	}
	found := idx + len(prefix)
	start := int64(utf8.RuneCountInString(body[:found]))
	length := int64(utf8.RuneCountInString(exact))
	return GraphSpan{Start: start, End: start + length}, nil
}

func collectNameTermDigests(text string, out map[string]struct{}) {
	var word strings.Builder
	var prev rune
	flushWord := func() {
		if word.Len() > 0 {
			sum := sha256.Sum256([]byte(word.String()))
			out[hex.EncodeToString(sum[:])] = struct{}{}
			word.Reset()
		}
		prev = 0
	}
	for _, r := range text {
		v := unicode.ToLower(r)
		if unicode.IsLetter(v) || unicode.IsNumber(v) {
			word.WriteRune(v)
			if unicode.Is(unicode.Han, v) && unicode.Is(unicode.Han, prev) {
				var bi [8]byte
				n1 := utf8.EncodeRune(bi[:], prev)
				n2 := utf8.EncodeRune(bi[n1:], v)
				sum := sha256.Sum256(bi[:n1+n2])
				out[hex.EncodeToString(sum[:])] = struct{}{}
			}
			prev = v
		} else {
			flushWord()
		}
	}
	flushWord()
}

// SeedProductionItems directly populates an initialized SQLite deployment with
// authentic production-format authoritative assets, lexical postings, compact
// organizations, raw/compressed vectors, and graph projections in bounded batches,
// eliminating retired flat-file serialization and repeated JSON re-parsing.
func SeedProductionItems(ctx context.Context, dataDir, spaceID string, count int, generate func(index int) (domain.Information, derived.Record)) error {
	if count <= 0 {
		return nil
	}
	cleanRoot := filepath.Clean(dataDir)
	lock, err := LockDirectory(filepath.Join(cleanRoot, "assets", ".ownward.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()

	var ptr storagePointer
	if err := readSmallJSON(filepath.Join(cleanRoot, "storage.json"), &ptr); err != nil || !validStoreID(ptr.ID) {
		return fmt.Errorf("读取活动存储指针失败: %w", err)
	}
	dbPath := filepath.Join(cleanRoot, "stores", ptr.ID, "ownward.sqlite")
	storeDir := filepath.Dir(dbPath)

	budget, err := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
	if err != nil {
		return err
	}

	db, err := sql.Open("sqlite", dbPath)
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

	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout=5000; PRAGMA foreign_keys=ON; PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL; PRAGMA temp_store=FILE; PRAGMA cache_size=-16384;"); err != nil {
		return err
	}
	defer func() {
		_, _ = conn.ExecContext(context.Background(), "PRAGMA cache_size=-2048; PRAGMA temp_store=FILE; PRAGMA synchronous=FULL; PRAGMA wal_checkpoint(TRUNCATE);")
	}()

	var genSeq int64
	var genID, genSpace string
	err = conn.QueryRowContext(ctx, "SELECT g.seq, g.id, g.space FROM derived_state d JOIN generations g ON g.id=d.generation WHERE d.singleton=1").Scan(&genSeq, &genID, &genSpace)
	if errors.Is(err, sql.ErrNoRows) {
		genID, err = newID()
		if err != nil {
			return err
		}
		genSpace = spaceID
		if _, err := conn.ExecContext(ctx, "INSERT INTO generations(id,space,state) VALUES(?,?,'active')", genID, spaceID); err != nil {
			return err
		}
		if err := conn.QueryRowContext(ctx, "SELECT seq FROM generations WHERE id=?", genID).Scan(&genSeq); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "INSERT INTO derived_state VALUES(1,?,1)", genID); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if genSpace != spaceID {
		return fmt.Errorf("活动世代向量空间 (%q) 与目标空间 (%q) 不一致", genSpace, spaceID)
	}

	if _, err := conn.ExecContext(ctx, `DROP INDEX IF EXISTS postings_document;
 CREATE TABLE IF NOT EXISTS seed_postings_stage(term BLOB NOT NULL, payload INTEGER NOT NULL, frequency INTEGER NOT NULL);`); err != nil {
		return err
	}

	type assetDetails struct {
		Contexts  []domain.Context          `json:"contexts,omitempty"`
		Relations []domain.ExplicitRelation `json:"explicit_relations,omitempty"`
		Source    domain.Source             `json:"source"`
	}

	const contentWindow = 64
	contentCache := make(map[string]string, contentWindow)
	var recentIDs [contentWindow]string
	var totalTerms int64
	var seededOrgs int64
	termMap := make(map[[32]byte]int64, 2048)
	args64 := make([]any, 0, 64*3)
	var termBuf [64 * 32]byte
	var rawVec [vectorDimensions * 4]byte
	nameTerms := make(map[string]struct{}, 16)

	const batchSize = 500
	for batchStart := 0; batchStart < count; batchStart += batchSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		batchEnd := min(batchStart+batchSize, count)

		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		prep := func(q string) (*sql.Stmt, error) { return tx.PrepareContext(ctx, q) }

		stmtPayload, err := prep("INSERT INTO payloads(id,operation,state,content_bytes,details_bytes,digest,asset_id,source_epoch) VALUES(?,'seed','published',?,?,?,?,?)")
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		stmtChunk, err := prep("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES(?,?,?,?)")
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		stmtAsset, err := prep("INSERT INTO assets(id,revision,created,updated,kind,payload) VALUES(?,?,?,?,?,?)")
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		stmtEpoch, err := prep("INSERT INTO source_epochs(id,revision) VALUES(?,?)")
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		stmtExplicitLink, err := prep("INSERT INTO explicit_links(payload,ordinal,target,rel_type,qualifies,start_rune,end_rune) VALUES(?,?,?,?,?,?,?)")
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		stmtLexDoc, err := prep("INSERT INTO lexical_documents(payload,asset,length) VALUES(?,?,?)")
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		stmtLexID, err := prep("INSERT INTO lexical_payload_ids(payload) VALUES(?)")
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		stmtLexCtx, err := prep("INSERT INTO lexical_contexts(payload,ordinal,key,value,lower_key,lower_value) VALUES(?,?,?,?,?,?)")
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		stmtPost64, err := prep(postingsStageInsert64SQL)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		stmtOrg, err := prep("INSERT INTO organizations(gen_id,asset,revision,source_epoch,snapshot,state,status,work_id,expected,pub_seq) VALUES(?,?,?,?,?,'active',?,?,0,?)")
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		stmtOrgHdr, err := prep("INSERT INTO organization_headers(organization,data) VALUES(?,?)")
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		stmtOrgChunk, err := prep("INSERT INTO organization_chunks(organization,ordinal,bytes) VALUES(?,?,?)")
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		stmtOrgCtx, err := prep("INSERT INTO organization_contexts(organization,ordinal,key,value,lower_key) VALUES(?,?,?,?,?)")
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		stmtDep, err := prep("INSERT OR IGNORE INTO dependencies(organization,asset,revision,source_epoch,snapshot) VALUES(?,?,?,?,?)")
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		stmtVec, err := prep("INSERT INTO vectors(organization,data,digest) VALUES(?,?,?)")
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		stmtVecDelta, err := prep("INSERT INTO vector_delta(organization,space) VALUES(?,?)")
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		stmtGraphExplicit, err := prep("INSERT OR IGNORE INTO graph_explicit(organization,target) VALUES(?,?)")
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		stmtGraphLink, err := prep("INSERT INTO graph_links(organization,ordinal,source,target,type,grounded,data) VALUES(?,?,?,?,?,?,?)")
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		stmtGraphUnit, err := prep("INSERT INTO graph_units(organization,id,fingerprint,ordinal,data) VALUES(?,?,?,?,?)")
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		stmtGraphName, err := prep("INSERT OR IGNORE INTO graph_names(term,organization) VALUES(?,?)")
		if err != nil {
			_ = tx.Rollback()
			return err
		}

		closeStmts := func() {
			for _, st := range []*sql.Stmt{
				stmtPayload, stmtChunk, stmtAsset, stmtEpoch, stmtExplicitLink, stmtLexDoc, stmtLexID, stmtLexCtx, stmtPost64,
				stmtOrg, stmtOrgHdr, stmtOrgChunk, stmtOrgCtx, stmtDep, stmtVec, stmtVecDelta,
				stmtGraphExplicit, stmtGraphLink, stmtGraphUnit, stmtGraphName,
			} {
				if st != nil {
					_ = st.Close()
				}
			}
		}

		batchErr := func() error {
			for idx := batchStart; idx < batchEnd; idx++ {
				if idx%32 == 0 {
					if e := ctx.Err(); e != nil {
						return e
					}
				}
				asset, rec := generate(idx)
				// Sliding window of 64 recent contents by actual asset.ID (with SQLite chunk fallback beyond 64).
				slot := idx % contentWindow
				if idx >= contentWindow {
					if evicted := recentIDs[slot]; evicted != "" && evicted != asset.ID {
						delete(contentCache, evicted)
					}
				}
				recentIDs[slot] = asset.ID
				contentCache[asset.ID] = asset.Content

				payloadID := deterministicPayloadID(asset.ID, asset.Revision)
				contentBytes := []byte(asset.Content)
				contentSum := sha256.Sum256(contentBytes)
				contentHex := hex.EncodeToString(contentSum[:])

				detBytes, err := json.Marshal(assetDetails{
					Contexts:  asset.Contexts,
					Relations: asset.Relations,
					Source:    asset.Source,
				})
				if err != nil {
					return err
				}

				if _, err := stmtPayload.ExecContext(ctx, payloadID, int64(len(contentBytes)), int64(len(detBytes)), contentHex, asset.ID, asset.Revision); err != nil {
					return err
				}
				for off, ord := 0, 0; off < len(contentBytes); off, ord = off+ChunkBytes, ord+1 {
					end := min(off+ChunkBytes, len(contentBytes))
					if _, err := stmtChunk.ExecContext(ctx, payloadID, 0, ord, contentBytes[off:end]); err != nil {
						return err
					}
				}
				for off, ord := 0, 0; off < len(detBytes); off, ord = off+ChunkBytes, ord+1 {
					end := min(off+ChunkBytes, len(detBytes))
					if _, err := stmtChunk.ExecContext(ctx, payloadID, 1, ord, detBytes[off:end]); err != nil {
						return err
					}
				}
				if _, err := stmtAsset.ExecContext(ctx, asset.ID, asset.Revision, stamp(asset.CreatedAt), stamp(asset.UpdatedAt), asset.Kind, payloadID); err != nil {
					return err
				}
				if _, err := stmtEpoch.ExecContext(ctx, asset.ID, asset.Revision); err != nil {
					return err
				}
				for rOrd, rel := range asset.Relations {
					var startRune, endRune int64
					qualifies := rel.Type == "qualifies"
					if rel.Selector != nil && rel.Selector.Exact != "" {
						targetBody, ok := contentCache[rel.TargetID]
						if !ok {
							var chunkBytes []byte
							var b strings.Builder
							rows, qErr := tx.QueryContext(ctx, "SELECT c.bytes FROM assets a JOIN content_chunks c ON c.payload=a.payload AND c.part=0 WHERE a.id=? ORDER BY c.ordinal", rel.TargetID)
							if qErr != nil {
								return qErr
							}
							for rows.Next() {
								if sErr := rows.Scan(&chunkBytes); sErr != nil {
									rows.Close()
									return sErr
								}
								b.Write(chunkBytes)
							}
							rows.Close()
							targetBody = b.String()
						}
						span, sErr := resolveSelectorInString(targetBody, rel.Selector.Prefix, rel.Selector.Exact, rel.Selector.Suffix)
						if sErr != nil {
							return sErr
						}
						startRune, endRune = span.Start, span.End
					}
					if _, err := stmtExplicitLink.ExecContext(ctx, payloadID, rOrd, rel.TargetID, rel.Type, qualifies, startRune, endRune); err != nil {
						return err
					}
					if qualifies && rel.TargetID != "" && rel.TargetID != asset.ID {
						if _, err := tx.ExecContext(ctx, "INSERT INTO source_epochs(id,revision) VALUES(?,1) ON CONFLICT(id) DO UPDATE SET revision=revision+1", rel.TargetID); err != nil {
							return err
						}
					}
				}

				clear(termMap)
				var docTerms int64
				visitTerm := func(d [32]byte) error {
					docTerms++
					termMap[d]++
					return nil
				}
				if err := retrieval.VisitTermDigests(strings.NewReader(asset.ID), visitTerm); err != nil {
					return err
				}
				if err := retrieval.VisitTermDigests(strings.NewReader(asset.Content), visitTerm); err != nil {
					return err
				}
				for cOrd, c := range asset.Contexts {
					if err := retrieval.VisitTermDigests(strings.NewReader(c.Key), visitTerm); err != nil {
						return err
					}
					if err := retrieval.VisitTermDigests(strings.NewReader(c.Value), visitTerm); err != nil {
						return err
					}
					kd, _ := foldDigest(strings.NewReader(c.Key))
					vd, _ := foldDigest(strings.NewReader(c.Value))
					lk, _ := lowerDigest(strings.NewReader(c.Key))
					lv, _ := lowerDigest(strings.NewReader(c.Value))
					if _, err := stmtLexCtx.ExecContext(ctx, payloadID, cOrd, kd[:], vd[:], lk[:], lv[:]); err != nil {
						return err
					}
				}
				for _, rel := range asset.Relations {
					if err := retrieval.VisitTermDigests(strings.NewReader(rel.Type), visitTerm); err != nil {
						return err
					}
					if err := retrieval.VisitTermDigests(strings.NewReader(rel.TargetID), visitTerm); err != nil {
						return err
					}
				}
				if _, err := stmtLexDoc.ExecContext(ctx, payloadID, asset.ID, docTerms); err != nil {
					return err
				}
				totalTerms += docTerms

				resLexID, err := stmtLexID.ExecContext(ctx, payloadID)
				if err != nil {
					return err
				}
				lexIntID, err := resLexID.LastInsertId()
				if err != nil {
					return err
				}

				// Flush termMap in 64-row batches via stmtPost64 + 1 tail exec (zero per-term heap allocation).
				args64 = args64[:0]
				inChunk := 0
				for term, freq := range termMap {
					tSlice := termBuf[inChunk*32 : (inChunk+1)*32 : (inChunk+1)*32]
					copy(tSlice, term[:])
					args64 = append(args64, tSlice, lexIntID, freq)
					inChunk++
					if inChunk == 64 {
						if _, err := stmtPost64.ExecContext(ctx, args64...); err != nil {
							return err
						}
						args64 = args64[:0]
						inChunk = 0
					}
				}
				if inChunk > 0 {
					if _, err := tx.ExecContext(ctx, buildPostingsInsertSQL("seed_postings_stage", inChunk, false), args64...); err != nil {
						return err
					}
				}

				// Stage & activate organization when a derived record is provided.
				if rec.AssetID == "" {
					continue
				}
				seededOrgs++
				hasOrg := rec.Analysis.Organization != nil
				snap := ""
				orgSchema := ""
				if hasOrg {
					snap = rec.Analysis.Organization.Snapshot
					orgSchema = rec.Analysis.Organization.Schema
				}
				workID := ""
				if rec.SemanticWorkReference != nil {
					workID = rec.SemanticWorkReference.ID
				}
				pubSeq := seededOrgs
				orgSourceEpoch := rec.SourceEpoch
				if orgSourceEpoch == 0 {
					orgSourceEpoch = rec.AssetRevision
				}
				resOrg, err := stmtOrg.ExecContext(ctx, genSeq, asset.ID, rec.AssetRevision, orgSourceEpoch, snap, rec.Status, workID, pubSeq)
				if err != nil {
					return err
				}
				orgID, err := resOrg.LastInsertId()
				if err != nil {
					return err
				}
				orgIDStr := formatIntID(orgID)

				var orgDoc *streamjson.Document
				if hasOrg {
					orgBytes, err := json.Marshal(rec.Analysis.Organization)
					if err != nil {
						return err
					}
					for off, ord := 0, 0; off < len(orgBytes); off, ord = off+ChunkBytes, ord+1 {
						end := min(off+ChunkBytes, len(orgBytes))
						if _, err := stmtOrgChunk.ExecContext(ctx, orgID, ord, orgBytes[off:end]); err != nil {
							return err
						}
					}
					orgDoc, err = streamjson.Parse(ctx, storeDir, bytes.NewReader(orgBytes), budget, 256*resourcebudget.MiB)
					if err != nil {
						return err
					}
				}

				if len(rec.Embedding) > 0 {
					if len(rec.Embedding) != vectorDimensions {
						if orgDoc != nil {
							orgDoc.Close()
						}
						return errors.New("向量维度与固定空间不一致")
					}
					for i, v := range rec.Embedding {
						binary.LittleEndian.PutUint32(rawVec[i*4:], math.Float32bits(v))
					}
					vDigest := sha256.Sum256(rawVec[:])
					vEncoded := encodeVectorBytes(rawVec[:])
					if _, err := stmtVec.ExecContext(ctx, orgID, vEncoded, vDigest[:]); err != nil {
						if orgDoc != nil {
							orgDoc.Close()
						}
						return err
					}
					if _, err := stmtVecDelta.ExecContext(ctx, orgID, spaceID); err != nil {
						if orgDoc != nil {
							orgDoc.Close()
						}
						return err
					}
				}

				for _, ref := range rec.InputAssets {
					if ref.ID != "" && ref.ID != asset.ID {
						depEpoch := ref.SourceEpoch
						if depEpoch == 0 {
							depEpoch = ref.Revision
						}
						if _, err := stmtDep.ExecContext(ctx, orgID, ref.ID, ref.Revision, depEpoch, ref.OrganizationSnapshot); err != nil {
							if orgDoc != nil {
								orgDoc.Close()
							}
							return err
						}
					}
				}
				if rec.SemanticWorkReference != nil {
					for _, ref := range rec.SemanticWorkReference.Candidates {
						if ref.ID != "" && ref.ID != asset.ID {
							depEpoch := ref.SourceEpoch
							if depEpoch == 0 {
								depEpoch = ref.Revision
							}
							if _, err := stmtDep.ExecContext(ctx, orgID, ref.ID, ref.Revision, depEpoch, ref.OrganizationSnapshot); err != nil {
								if orgDoc != nil {
									orgDoc.Close()
								}
								return err
							}
						}
					}
				}

				for icOrd, ic := range rec.Analysis.Contexts {
					kd, _ := foldDigest(strings.NewReader(ic.Key))
					vd, _ := foldDigest(strings.NewReader(ic.Value))
					lk, _ := lowerDigest(strings.NewReader(ic.Key))
					if _, err := stmtOrgCtx.ExecContext(ctx, orgID, icOrd, kd[:], vd[:], lk[:]); err != nil {
						if orgDoc != nil {
							orgDoc.Close()
						}
						return err
					}
				}

				hdrRec := rec
				hdrRec.Schema = CurrentDerivedSchema
				hdrRec.Embedding = nil
				hdrRec.Analysis.Organization = nil
				hdrBlob, err := encodeCompactHeader(hdrRec, spaceID, hasOrg, orgSchema)
				if err != nil {
					if orgDoc != nil {
						orgDoc.Close()
					}
					return err
				}
				if _, err := stmtOrgHdr.ExecContext(ctx, orgID, hdrBlob); err != nil {
					if orgDoc != nil {
						orgDoc.Close()
					}
					return err
				}

				linkOrdinal := 0
				explicitTargets := map[string]bool{}
				for _, rel := range asset.Relations {
					explicitTargets[rel.TargetID] = true
					if _, err := stmtGraphExplicit.ExecContext(ctx, orgID, rel.TargetID); err != nil {
						if orgDoc != nil {
							orgDoc.Close()
						}
						return err
					}
					data, err := encodeUngroundedRelation(semantics.Relation{Type: rel.Type, TargetID: rel.TargetID, Confidence: 1})
					if err != nil {
						if orgDoc != nil {
							orgDoc.Close()
						}
						return err
					}
					if _, err := stmtGraphLink.ExecContext(ctx, orgID, linkOrdinal, asset.ID, rel.TargetID, rel.Type, 0, data); err != nil {
						if orgDoc != nil {
							orgDoc.Close()
						}
						return err
					}
					linkOrdinal++
				}

				for _, rel := range rec.Analysis.Relations {
					for _, depID := range []string{rel.TargetID, rel.InferredBy} {
						if depID != "" && depID != asset.ID && rel.TargetRevision != 0 {
							if _, err := stmtDep.ExecContext(ctx, orgID, depID, rel.TargetRevision, rel.TargetRevision, ""); err != nil {
								if orgDoc != nil {
									orgDoc.Close()
								}
								return err
							}
						}
					}
					if explicitTargets[rel.TargetID] {
						continue
					}
					data, err := encodeUngroundedRelation(rel)
					if err != nil {
						if orgDoc != nil {
							orgDoc.Close()
						}
						return err
					}
					src, dst := asset.ID, rel.TargetID
					if rel.Direction == "incoming" {
						src, dst = dst, src
					}
					if _, err := stmtGraphLink.ExecContext(ctx, orgID, linkOrdinal, src, dst, rel.Type, 0, data); err != nil {
						if orgDoc != nil {
							orgDoc.Close()
						}
						return err
					}
					linkOrdinal++
				}

				if hasOrg && orgDoc != nil {
					clear(nameTerms)
					orgRoot := orgDoc.Root()
					rawOrg := rec.Analysis.Organization

					uOrd := 0
					if uErr := visitArray(orgRoot, "units", func(un streamjson.Node) error {
						su, e := semanticstream.ReadUnit(un)
						if e != nil {
							return e
						}
						rawU := rawOrg.Units[uOrd]
						up := UnitProjection{
							Ordinal: uOrd,
							Text:    GraphText{Organization: orgIDStr, Start: un.Start, End: un.End},
						}
						uOrd++
						up.ID, e = su.ID.Digest(ctx)
						if e != nil {
							return e
						}
						up.Fingerprint, e = su.Fingerprint(ctx)
						if e != nil {
							return e
						}
						up.Span, e = resolveSelectorInString(asset.Content, rawU.Selector.Prefix, rawU.Selector.Exact, rawU.Selector.Suffix)
						if e != nil {
							return e
						}
						for _, cs := range rawU.Context {
							sp, e := resolveSelectorInString(asset.Content, cs.Prefix, cs.Exact, cs.Suffix)
							if e != nil {
								return e
							}
							up.Context = append(up.Context, sp)
						}
						for mi, sm := range su.Mentions {
							rawM := rawU.Mentions[mi]
							var um UnitMention
							um.ID, e = sm.ID.Digest(ctx)
							if e != nil {
								return e
							}
							um.Fingerprint, e = sm.Fingerprint(ctx)
							if e != nil {
								return e
							}
							um.Span, e = resolveSelectorInString(asset.Content, rawM.Selector.Prefix, rawM.Selector.Exact, rawM.Selector.Suffix)
							if e != nil {
								return e
							}
							up.Mentions = append(up.Mentions, um)
							collectNameTermDigests(rawM.Name, nameTerms)
						}
						uData, e := json.Marshal(up)
						if e != nil {
							return e
						}
						_, e = stmtGraphUnit.ExecContext(ctx, orgID, up.ID, up.Fingerprint, up.Ordinal, uData)
						return e
					}); uErr != nil {
						orgDoc.Close()
						return uErr
					}

					lIdx := 0
					if lErr := visitArray(orgRoot, "links", func(ln streamjson.Node) error {
						sl, e := semanticstream.ReadLink(ln)
						if e != nil {
							return e
						}
						rawL := rawOrg.Links[lIdx]
						lIdx++
						meaningNode, _, e := ln.Field("meaning")
						if e != nil {
							return e
						}
						lp := LinkProjection{
							Meaning: GraphText{Organization: orgIDStr, Start: meaningNode.Start, End: meaningNode.End},
						}
						lp.Link.ID = sl.ID
						lp.Link.Type = sl.Type

						rawEPs := append([]semantics.GraphEndpoint{rawL.Source, rawL.Target}, rawL.Conditions...)
						streamEPs := append([]semanticstream.Endpoint{sl.Source, sl.Target}, sl.Conditions...)
						for ei, sep := range streamEPs {
							rep := rawEPs[ei]
							if rep.AssetID == asset.ID && rep.ObjectName != "" {
								collectNameTermDigests(rep.ObjectName, nameTerms)
							}
							outEP := semantics.GraphEndpoint{
								AssetID:            sep.AssetID,
								Revision:           sep.Revision,
								Snapshot:           sep.Snapshot,
								Fingerprint:        sep.Fingerprint,
								MentionFingerprint: sep.MentionFingerprint,
							}
							if rep.UnitID != "" {
								outEP.UnitID, e = sep.UnitID.Digest(ctx)
								if e != nil {
									return e
								}
							}
							if rep.MentionID != "" {
								outEP.MentionID, e = sep.MentionID.Digest(ctx)
								if e != nil {
									return e
								}
							}
							var loc EndpointProjection
							if outEP.UnitID == "" {
								targetBody, ok := contentCache[rep.AssetID]
								if !ok {
									var chunkBytes []byte
									var b strings.Builder
									rows, qErr := tx.QueryContext(ctx, "SELECT c.bytes FROM assets a JOIN content_chunks c ON c.payload=a.payload AND c.part=0 WHERE a.id=? ORDER BY c.ordinal", rep.AssetID)
									if qErr != nil {
										return qErr
									}
									for rows.Next() {
										if sErr := rows.Scan(&chunkBytes); sErr != nil {
											rows.Close()
											return sErr
										}
										b.Write(chunkBytes)
									}
									rows.Close()
									targetBody = b.String()
								}
								if rep.Selector.Exact == "" {
									loc.Span = GraphSpan{Start: 0, End: int64(utf8.RuneCountInString(targetBody))}
								} else {
									loc.Span, e = resolveSelectorInString(targetBody, rep.Selector.Prefix, rep.Selector.Exact, rep.Selector.Suffix)
									if e != nil {
										return e
									}
								}
							}
							lp.Endpoints = append(lp.Endpoints, loc)
							if ei == 0 {
								lp.Link.Source = outEP
							} else if ei == 1 {
								lp.Link.Target = outEP
							} else {
								lp.Link.Conditions = append(lp.Link.Conditions, outEP)
							}
						}
						lData, e := json.Marshal(lp)
						if e != nil {
							return e
						}
						_, e = stmtGraphLink.ExecContext(ctx, orgID, linkOrdinal, sl.Source.AssetID, sl.Target.AssetID, sl.Type, 1, lData)
						linkOrdinal++
						return e
					}); lErr != nil {
						orgDoc.Close()
						return lErr
					}

					for nt := range nameTerms {
						if _, e := stmtGraphName.ExecContext(ctx, nt, orgID); e != nil {
							orgDoc.Close()
							return e
						}
					}
					orgDoc.Close()
				}
			}
			return nil
		}()

		closeStmts()
		if batchErr != nil {
			_ = tx.Rollback()
			return batchErr
		}
		if err := tx.Commit(); err != nil {
			_ = tx.Rollback()
			return err
		}
	}

	// External merge-sort bulk build of postings and postings_document + metadata update.
	finalTx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := finalTx.ExecContext(ctx, `INSERT INTO postings(term,payload,frequency)
 SELECT term,payload,frequency FROM seed_postings_stage ORDER BY term,payload`); err != nil {
		_ = finalTx.Rollback()
		return err
	}
	if _, err := finalTx.ExecContext(ctx, `DROP TABLE IF EXISTS seed_postings_stage;
 DELETE FROM staging_owners WHERE kind='payload' AND EXISTS(SELECT 1 FROM payloads p WHERE p.id=staging_owners.id AND p.state='published');
 UPDATE organizations SET source_epoch=coalesce((SELECT revision FROM source_epochs WHERE id=organizations.asset), organizations.revision);
 UPDATE dependencies SET source_epoch=coalesce((SELECT revision FROM source_epochs WHERE id=dependencies.asset), dependencies.revision);
 CREATE INDEX IF NOT EXISTS postings_document ON postings(payload,term);`); err != nil {
		_ = finalTx.Rollback()
		return err
	}
	if _, err := finalTx.ExecContext(ctx, "UPDATE lexical_stats SET documents=?, terms=? WHERE singleton=1", count, totalTerms); err != nil {
		_ = finalTx.Rollback()
		return err
	}
	if _, err := finalTx.ExecContext(ctx, "INSERT INTO store_meta(key,value) VALUES('pub_seq',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", seededOrgs); err != nil {
		_ = finalTx.Rollback()
		return err
	}
	if _, err := finalTx.ExecContext(ctx, "INSERT INTO store_meta(key,value) VALUES('asset_epoch',?) ON CONFLICT(key) DO UPDATE SET value=value+?", count+1, count); err != nil {
		_ = finalTx.Rollback()
		return err
	}
	if _, err := finalTx.ExecContext(ctx, "UPDATE derived_state SET epoch=epoch+? WHERE singleton=1", seededOrgs); err != nil {
		_ = finalTx.Rollback()
		return err
	}
	if _, err := finalTx.ExecContext(ctx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) VALUES('vector_pack',?,'seed')", spaceID); err != nil {
		_ = finalTx.Rollback()
		return err
	}
	if _, err := finalTx.ExecContext(ctx, "INSERT INTO store_compat(key,value) VALUES('derived_state_mode',?),('derived_schema',?),('derived_layout',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value",
		DerivedStatePopulated, CurrentDerivedSchema, strconv.Itoa(CurrentDerivedLayout)); err != nil {
		_ = finalTx.Rollback()
		return err
	}
	return finalTx.Commit()
}
