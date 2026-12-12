package core

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

const readPageUnits = 64000

type readCursor struct {
	ID, Target, OriginalRef, Notes, Header       string
	Access                                       boundedstore.CursorAccess
	Revision, Epoch                              uint64
	Archived                                     bool
	Window, Field                                int
	Rune, Byte, Item, FragmentByte, FragmentRune int64
}

func escapedRuneUnits(r rune) int {
	switch r {
	case '\b', '\f', '\n', '\r', '\t', '"', '\\':
		return 2
	case '<', '>', '&', '\u2028', '\u2029':
		return 6
	}
	if r < 32 {
		return 6
	}
	if r > 0xffff {
		return 2
	}
	return 1
}

func textWithin(ctx context.Context, r io.Reader, limit int64, budget int) (string, int64, int64, error) {
	reader := bufio.NewReaderSize(r, 8192)
	var out strings.Builder
	var count, size int64
	for count < limit && budget > 0 {
		if count%1024 == 0 {
			if e := ctx.Err(); e != nil {
				return "", 0, 0, e
			}
		}
		ch, n, e := reader.ReadRune()
		if e == io.EOF {
			break
		}
		if e != nil {
			return "", 0, 0, e
		}
		if ch == utf8.RuneError && n == 1 {
			return "", 0, 0, errors.New("无效 UTF-8")
		}
		cost := escapedRuneUnits(ch)
		if cost > budget {
			break
		}
		out.WriteRune(ch)
		count++
		size += int64(n)
		budget -= cost
	}
	return out.String(), count, size, nil
}

func (s *StreamingAssets) readTool(ctx context.Context, args streamjson.Node) (*contract.StreamResult, error) {
	var in contract.ReadInput
	if e := args.DecodeSmall(&in, 16384); e != nil {
		return nil, e
	}
	state := readCursor{ID: strings.TrimSpace(in.ID), Target: in.VersionTarget, Window: 32000, Archived: in.IncludeArchived}
	resume := in.Continuation != ""
	if resume {
		if e := s.openProductCursor(ctx, "read1:", in.Continuation, &state); e != nil {
			return nil, e
		}
		if in.ID != "" && in.ID != state.ID {
			return nil, errors.New("续页来源不一致")
		}
		for _, key := range []string{"offset_runes", "max_runes", "version_target", "include_archived"} {
			if _, ok, e := args.Field(key); e != nil {
				return nil, e
			} else if ok {
				return nil, errors.New("续页请沿用原读取范围")
			}
		}
	} else {
		if state.Target == "" {
			state.Target = "current"
		}
		if in.MaxRunes != nil {
			state.Window = *in.MaxRunes
		}
		if in.OffsetRunes != nil {
			state.Rune = *in.OffsetRunes
		}
	}
	if state.ID == "" || len(state.ID) > 256 || state.Window < 0 || state.Window > 64000 || state.Rune < 0 || (state.Target != "current" && state.Target != "original") {
		return nil, errors.New("读取身份、版本或字符窗口无效")
	}
	initial := state
	return s.buildRetrieval(ctx, func(ctx context.Context, w io.Writer) error {
		state := initial
		access, e := s.Store.CursorAccess(ctx)
		if e != nil {
			return e
		}
		m, e := s.Store.ReadAssetMetaScope(ctx, state.ID, 0, state.Archived)
		if e != nil {
			return e
		}
		epoch, e := s.Store.SourceEpoch(ctx, m.ID)
		if e != nil {
			return e
		}
		original := state.Target == "original"
		version, ref, e := s.Store.OriginalIdentity(ctx, m.ID, state.Archived)
		if e != nil {
			return e
		}
		coords, e := s.Store.TextCoordinates(ctx, m.ID, original, state.Archived)
		if e != nil {
			return e
		}
		org, e := s.organizationStatus(ctx, m.ID)
		if e != nil {
			return e
		}
		header, _ := json.Marshal([]any{m.Revision, m.LifecycleState, m.RetrievalTier, m.ArchiveOp, coords.Payload, ref, org})
		h := sha256.Sum256(header)
		headerID := hex.EncodeToString(h[:])
		var notes *streamjson.Document
		var noteDigest string
		if state.Field < 4 {
			notes, noteDigest, e = s.noteDocument(ctx, m, nil)
			if e == nil {
				defer notes.Close()
			}
		} else {
			noteDigest, e = s.productNotes(ctx, m.ID, nil, nil)
		}
		if e != nil {
			return e
		}
		if resume && (state.Access != access || state.Revision != coords.Revision || state.Epoch != epoch || state.Notes != noteDigest || state.OriginalRef != ref || state.Header != headerID) {
			return errors.New("读取来源、元数据或更正已变化，请重新获取")
		}
		state.Access, state.Revision, state.Epoch, state.Notes, state.OriginalRef, state.Header = access, coords.Revision, epoch, noteDigest, ref, headerID
		if !resume {
			state.Rune = min(state.Rune, coords.Runes)
			state.Byte = -1
		}
		page := contract.InformationRead{ID: m.ID, Revision: coords.Revision, CreatedAt: m.CreatedAt, UpdatedAt: m.UpdatedAt, LifecycleState: m.LifecycleState, RetrievalTier: m.RetrievalTier, ArchivedAt: m.ArchivedAt, ArchiveOp: m.ArchiveOp, Organization: org, Clarifications: []contract.Clarification{}, VersionTarget: state.Target, TotalRunes: coords.Runes, OffsetRunes: state.Rune}
		if version != 0 {
			page.Original = &contract.OriginalEvidence{Revision: version, OriginalRef: ref}
		}
		// Reserve the real cursor/basis envelope before offering the remaining
		// units to variable fields. Decimal positions can each grow to 19 digits.
		token, e := s.sealProductCursor(ctx, "read1:", state)
		if e != nil {
			return e
		}
		base, e := jsonUnits(page)
		if e != nil {
			return e
		}
		basisReserve := 0
		if !original && state.Window > 0 && coords.Runes > 0 && m.LifecycleState == contract.LifecycleActive {
			// Only the encoded length is needed here. Both digests have a fixed width.
			basis, e := encodeProductBasis(ctx, m, noteDigest, noteDigest, epoch, coords.Runes, coords.Runes)
			if e != nil {
				return e
			}
			basisReserve = len(basis) + 32
		}
		room := readPageUnits - base - len(token) - basisReserve - 512
		if room < 256 {
			return errors.New("读取头超出单包预算")
		}
		if state.Field < 4 {
			d, e := s.Store.OpenVersionPart(ctx, m.ID, coords, original, state.Archived, 1, 0, 0)
			if e != nil {
				return e
			}
			meta, e := streamjson.Parse(ctx, s.Scratch, d, s.currentBudget(ctx), s.DiskBytes)
			d.Close()
			if e != nil {
				return e
			}
			defer meta.Close()
			room, e = readMetadataPage(ctx, &page, &state, meta.Root(), notes.Root(), room)
			if e != nil {
				return e
			}
		}
		page.HasUnshownClarifications = state.Field < 4 && notes.Root().Count > 0
		if state.Field == 4 && state.Window > 0 && state.Rune < coords.Runes && room >= 6 {
			if state.Byte < 0 {
				state.Byte, e = s.Store.TextByteOffset(ctx, coords, state.Rune)
				if e != nil {
					return e
				}
			}
			r, e := s.Store.OpenVersionPart(ctx, m.ID, coords, original, state.Archived, 0, state.Byte, coords.Bytes)
			if e != nil {
				return e
			}
			var used int64
			page.Content, page.ReturnedRunes, used, e = textWithin(ctx, r, int64(state.Window), room)
			e = errors.Join(e, r.Close())
			if e != nil {
				return e
			}
			if page.ReturnedRunes == 0 {
				return errors.New("正文未能从有效位置继续")
			}
			state.Rune += page.ReturnedRunes
			state.Byte += used
			if !original && m.LifecycleState == contract.LifecycleActive {
				for i := range page.Clarifications {
					n := &page.Clarifications[i]
					if n.SourceID == m.ID && n.Evidence != nil {
						n.Covered = int64(n.Evidence.StartRune) >= page.OffsetRunes && int64(n.Evidence.EndRune) <= state.Rune
					}
				}
				page.Basis, e = s.issuedBasis(ctx, m, noteDigest, page.OffsetRunes, state.Rune)
				if e != nil {
					return e
				}
			}
		}
		page.HasMore = state.Field < 4 || (state.Window > 0 && state.Rune < coords.Runes)
		if page.HasMore {
			page.Continuation, e = s.sealProductCursor(ctx, "read1:", state)
			if e != nil {
				return e
			}
			if page.ReturnedRunes > 0 {
				offset := state.Rune
				page.NextOffsetRunes = &offset
			}
		}
		raw, e := json.Marshal(page)
		if e != nil {
			return e
		}
		if hostVisibleUnits(string(raw)) > readPageUnits {
			return errors.New("阅读结果超出字符预算")
		}
		_, e = w.Write(raw)
		return e
	})
}

func readMetadataPage(ctx context.Context, page *contract.InformationRead, state *readCursor, root, notes streamjson.Node, room int) (int, error) {
	names := []string{"contexts", "explicit_relations", "source", "clarifications"}
	progress := false
	for state.Field < len(names) {
		name := names[state.Field]
		var group streamjson.Node
		var ok bool
		var e error
		if state.Field == 3 {
			group, ok = notes, true
		} else {
			group, ok, e = root.Field(name)
			if e != nil {
				return room, e
			}
		}
		single := state.Field == 2
		total := group.Count
		if single {
			total = 1
		}
		if !ok || group.Kind == 'n' || state.Item >= total {
			state.Field++
			state.Item = 0
			continue
		}
		it := group.Children()
		if !single {
			for i := int64(0); i < state.Item; i++ {
				if _, e := it.Next(); e != nil {
					return room, e
				}
			}
		}
		for state.Item < total {
			item := group
			if !single {
				item, e = it.Next()
				if e != nil {
					return room, e
				}
			}
			if state.FragmentByte == 0 && item.End-item.Start <= int64(4*max(0, room-32)) {
				raw, e := io.ReadAll(item.Raw())
				if e != nil {
					return room, e
				}
				wire, e := json.Marshal(json.RawMessage(raw))
				if e != nil {
					return room, e
				}
				size := max(hostVisibleUnits(string(raw)), hostVisibleUnits(string(wire))) + 32
				if size <= room {
					switch name {
					case "contexts":
						var v domain.Context
						e = json.Unmarshal(raw, &v)
						page.Contexts = append(page.Contexts, v)
					case "explicit_relations":
						var v domain.ExplicitRelation
						e = json.Unmarshal(raw, &v)
						page.Relations = append(page.Relations, v)
					case "source":
						var v domain.Source
						e = json.Unmarshal(raw, &v)
						page.Source = &v
					case "clarifications":
						var v contract.Clarification
						e = json.Unmarshal(raw, &v)
						page.Clarifications = append(page.Clarifications, v)
					}
					if e != nil {
						return room, e
					}
					state.Item++
					room -= size
					progress = true
					continue
				}
			}
			if progress || room < 180 {
				return room, nil
			}
			// The fragment is text from the serialized value. Offsets are in
			// characters of that value; only complete UTF-8 characters are split.
			raw := item.Raw()
			if seeker, ok := raw.(io.Seeker); ok {
				_, e = seeker.Seek(state.FragmentByte, io.SeekStart)
			} else {
				_, e = io.CopyN(io.Discard, raw, state.FragmentByte)
			}
			if e != nil {
				return room, e
			}
			text, count, used, e := textWithin(ctx, raw, 1<<62, room-128)
			if e != nil {
				return room, e
			}
			if count == 0 {
				return room, errors.New("元数据片段没有取得进展")
			}
			f := contract.ReadFragment{Field: name, Item: state.Item, Offset: state.FragmentRune, Text: text, Complete: state.FragmentByte+used >= item.End-item.Start}
			page.Fragments = []contract.ReadFragment{f}
			state.FragmentRune += count
			state.FragmentByte += used
			if f.Complete {
				state.Item++
				state.FragmentRune, state.FragmentByte = 0, 0
				if state.Item == total {
					state.Field++
					state.Item = 0
				}
			}
			n, e := jsonUnits(f)
			return room - n - 32, e
		}
		state.Field++
		state.Item = 0
	}
	return room, nil
}
