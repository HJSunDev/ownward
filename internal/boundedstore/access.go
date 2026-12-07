package boundedstore

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
)

const DefaultDeliveryLeaseTTL = 15 * time.Second

const currentDeletionEpochSQL = "max(coalesce((SELECT deletion_epoch FROM access_header WHERE singleton=1),0), coalesce((SELECT value FROM store_meta WHERE key='deletion_epoch'),0))"

type deliveryLeaseEntry struct {
	id              string
	targetAssetIDs  map[string]struct{}
	grantedDelEpoch uint64
	expiresAt       time.Time
}

// AccessHeader holds single-system local authority epochs and stop barriers.
type AccessHeader struct {
	System                  string
	Revision, DeletionEpoch uint64
	Stopping                bool
}

func permissionMask(values []contract.Permission) int {
	mask := 0
	for _, value := range values {
		switch value {
		case contract.ReadPermission:
			mask |= 1
		case contract.MaintainPermission:
			mask |= 2
		case contract.ManagePermission:
			mask |= 4
		}
	}
	return mask
}

func (s *Store) PublishAccess(ctx context.Context, h AccessHeader, expected uint64) error {
	ctx = workContext(ctx, controlWork)
	if h.System == "" || h.Revision != expected+1 {
		return errors.New("控制修订或变更批次无效")
	}
	return contract.Commit(ctx, func() error {
		return s.write(ctx, func(tx *sql.Tx) error {
			var revision, deletionEpoch uint64
			var system string
			err := tx.QueryRowContext(ctx, "SELECT system,revision,deletion_epoch FROM access_header WHERE singleton=1").Scan(&system, &revision, &deletionEpoch)
			if expected == 0 {
				if !errors.Is(err, sql.ErrNoRows) {
					return errors.New("信息体系已经初始化")
				}
			} else if err != nil || revision != expected || system != h.System || h.DeletionEpoch < deletionEpoch {
				return errors.New("控制状态已变化")
			}
			if _, err = tx.ExecContext(ctx, "INSERT INTO access_header(singleton,system,revision,deletion_epoch,stopping) VALUES(1,?,?,?,?) ON CONFLICT(singleton) DO UPDATE SET revision=excluded.revision,deletion_epoch=excluded.deletion_epoch,stopping=excluded.stopping", h.System, h.Revision, h.DeletionEpoch, h.Stopping); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, "INSERT INTO store_meta(key,value) VALUES('deletion_epoch',?) ON CONFLICT(key) DO UPDATE SET value=max(store_meta.value,excluded.value)", h.DeletionEpoch)
			return err
		})
	})
}

type accessLease struct {
	store             *Store
	system, principal string
	revision, epoch   uint64
	permission        int
}

type accessKey struct{}
type rebuildAccessKey struct{}

// WithRebuildAccess marks an already-authorized rebuild context so concurrent
// purge operations advancing deletion_epoch do not falsely abort rebuild
// storage work with ErrAccess while system stop remains strictly enforced.
func WithRebuildAccess(ctx context.Context) context.Context {
	return context.WithValue(ctx, rebuildAccessKey{}, true)
}

var ErrAccess = errors.New("该连接未获准执行此操作，或信息体系状态已经变化")

// BeginAccess binds a local single-system access lease at the start of an operation.
func (s *Store) BeginAccess(ctx context.Context, _ string, permission contract.Permission) (context.Context, error) {
	if s.isShuttingDown() {
		return nil, ErrAccess
	}
	if permission == contract.ManagePermission {
		ctx = workContext(ctx, controlWork)
	}
	mask := permissionMask([]contract.Permission{permission})
	if mask == 0 {
		return nil, ErrAccess
	}
	c, done, err := s.reader(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	lease := accessLease{
		store:      s,
		principal:  contract.LocalPrincipal,
		permission: mask,
	}
	var stopping bool
	err = c.QueryRowContext(ctx, "SELECT system,revision,deletion_epoch,stopping FROM access_header WHERE singleton=1").Scan(&lease.system, &lease.revision, &lease.epoch, &stopping)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrAccess
	}
	if lease.system == "" || stopping || s.isShuttingDown() {
		return nil, ErrAccess
	}
	if op, ok := contract.Operation(ctx); ok {
		op.System = lease.system
		op.Principal = contract.LocalPrincipal
		ctx = contract.WithOperation(ctx, op)
	}
	ctx = contract.WithInformationSystem(ctx, lease.system)
	return context.WithValue(ctx, accessKey{}, lease), nil
}

func checkAccess(ctx context.Context, q querier) error {
	lease, ok := ctx.Value(accessKey{}).(accessLease)
	if !ok {
		return nil
	}
	if lease.store != nil && lease.store.isShuttingDown() {
		return ErrAccess
	}
	var revision uint64
	var stopping bool
	err := q.QueryRowContext(ctx, "SELECT revision,stopping FROM access_header WHERE singleton=1 AND system=?", lease.system).Scan(&revision, &stopping)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrAccess
	}
	if revision != lease.revision || stopping {
		return ErrAccess
	}
	return nil
}

func management(ctx context.Context, q querier) error {
	if e := checkAccess(ctx, q); e != nil {
		return e
	}
	if lease, ok := ctx.Value(accessKey{}).(accessLease); ok && lease.permission&4 == 0 {
		return errors.New("需要管理权限")
	}
	return nil
}

func (s *Store) CheckAccess(ctx context.Context) error {
	c, done, err := s.reader(ctx)
	if err != nil {
		return err
	}
	defer done()
	return checkAccess(ctx, c)
}

// AuthorizeDelivery orders delivery start against control/asset publication.
func (s *Store) AuthorizeDelivery(ctx context.Context, sources map[string]uint64) error {
	return s.AuthorizeDeliveryBasis(ctx, DeliveryBasis{Epochs: sources})
}

type DeliveryBasis struct {
	HasStamp      bool              `json:"has_stamp,omitempty"`
	AllowArchived bool              `json:"allow_archived,omitempty"`
	Assets        uint64            `json:"assets,omitempty"`
	Derived       uint64            `json:"derived,omitempty"`
	Generation    string            `json:"generation,omitempty"`
	Epochs        map[string]uint64 `json:"epochs,omitempty"`
	UsedOrgIDs    []int64           `json:"used_org_ids,omitempty"`
}

type DeliveryCollector struct {
	mu            sync.Mutex
	allowArchived bool
	epochs        map[string]uint64
	orgSeen       map[int64]struct{}
	orgs          []int64
}

func NewDeliveryCollector() *DeliveryCollector {
	return &DeliveryCollector{
		epochs:  make(map[string]uint64),
		orgSeen: make(map[int64]struct{}),
	}
}

func (d *DeliveryCollector) SetAllowArchived(allow bool) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.allowArchived = d.allowArchived || allow
	d.mu.Unlock()
}

func (d *DeliveryCollector) RecordEpoch(id string, epoch uint64) {
	if d == nil || id == "" {
		return
	}
	d.mu.Lock()
	d.epochs[id] = epoch
	d.mu.Unlock()
}

func (d *DeliveryCollector) RecordOrg(orgID int64) {
	if d == nil || orgID <= 0 {
		return
	}
	d.mu.Lock()
	if _, exists := d.orgSeen[orgID]; !exists {
		d.orgSeen[orgID] = struct{}{}
		d.orgs = append(d.orgs, orgID)
	}
	d.mu.Unlock()
}

func (d *DeliveryCollector) Basis(stamp RetrievalStamp, includeStamp bool) DeliveryBasis {
	b := DeliveryBasis{
		HasStamp:   includeStamp,
		Assets:     stamp.Assets,
		Derived:    stamp.Derived,
		Generation: stamp.Generation,
	}
	if d == nil {
		return b
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	b.AllowArchived = d.allowArchived
	if len(d.epochs) > 0 {
		b.Epochs = make(map[string]uint64, len(d.epochs))
		for k, v := range d.epochs {
			b.Epochs[k] = v
		}
	}
	if len(d.orgs) > 0 {
		b.UsedOrgIDs = append([]int64(nil), d.orgs...)
	}
	return b
}

type deliveryCollectorKey struct{}
type skipDeliveryCollectorKey struct{}

func WithDeliveryCollector(ctx context.Context, c *DeliveryCollector) context.Context {
	return context.WithValue(ctx, deliveryCollectorKey{}, c)
}

func recordDeliveryOrg(ctx context.Context, orgID int64) {
	if ctx.Value(skipDeliveryCollectorKey{}) != nil {
		return
	}
	if c, ok := ctx.Value(deliveryCollectorKey{}).(*DeliveryCollector); ok && c != nil {
		c.RecordOrg(orgID)
	}
}

func recordDeliveryAllowArchived(ctx context.Context) {
	if ctx.Value(skipDeliveryCollectorKey{}) != nil {
		return
	}
	if c, ok := ctx.Value(deliveryCollectorKey{}).(*DeliveryCollector); ok && c != nil {
		c.SetAllowArchived(true)
	}
}

func recordDeliveryAssetQueryer(ctx context.Context, q queryer, id string) error {
	if ctx.Value(skipDeliveryCollectorKey{}) != nil || id == "" {
		return nil
	}
	c, ok := ctx.Value(deliveryCollectorKey{}).(*DeliveryCollector)
	if !ok || c == nil {
		return nil
	}
	var epoch uint64
	if err := q.QueryRowContext(ctx, "SELECT coalesce((SELECT revision FROM source_epochs WHERE id=?),0)", id).Scan(&epoch); err != nil {
		return err
	}
	c.RecordEpoch(id, epoch)
	return nil
}

// AuthorizeDeliveryWithOrganizations verifies outside any prior read snapshot,
// under a single writeMu critical section, that access remains valid, direct/qualifier
// source_epochs have not changed, and every derived organization consumed by
// the response remains active and recursively input-current.
func (s *Store) AuthorizeDeliveryWithOrganizations(ctx context.Context, epochs map[string]uint64, usedOrgIDs []int64) error {
	return s.AuthorizeDeliveryBasis(ctx, DeliveryBasis{Epochs: epochs, UsedOrgIDs: usedOrgIDs})
}

func (s *Store) AuthorizeDeliveryBasis(ctx context.Context, basis DeliveryBasis) error {
	ctx = context.WithValue(ctx, skipDeliveryCollectorKey{}, true)
	c, done, err := s.reader(ctx)
	if err != nil {
		return err
	}
	defer done()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, _, err = s.verifyDeliveryBasisLocked(ctx, c, basis)
	return err
}

func (s *Store) verifyDeliveryBasisLocked(ctx context.Context, c *readConnection, basis DeliveryBasis) (uint64, map[string]struct{}, error) {
	if err := checkAccess(ctx, c); err != nil {
		return 0, nil, err
	}
	var curDelEpoch uint64
	if err := c.QueryRowContext(ctx, "SELECT "+currentDeletionEpochSQL).Scan(&curDelEpoch); err != nil {
		return 0, nil, err
	}
	var curGen string
	var curDerived uint64
	e := c.QueryRowContext(ctx, "SELECT generation,epoch FROM derived_state WHERE singleton=1").Scan(&curGen, &curDerived)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return 0, nil, e
	}
	if basis.HasStamp && curGen != basis.Generation {
		return 0, nil, errors.New("检索资料已变化，请重新获取")
	}

	targets := make(map[string]struct{}, len(basis.Epochs))
	const sqlInBatchMax = 256
	if len(basis.Epochs) > 0 {
		epochKeys := make([]string, 0, len(basis.Epochs))
		for id := range basis.Epochs {
			epochKeys = append(epochKeys, id)
			if id != "" {
				targets[id] = struct{}{}
			}
		}
		actualEpochs := make(map[string]uint64, len(epochKeys))
		args := make([]any, 0, sqlInBatchMax)
		for start := 0; start < len(epochKeys); start += sqlInBatchMax {
			sub := epochKeys[start:min(len(epochKeys), start+sqlInBatchMax)]
			var qb strings.Builder
			qb.Grow(48 + len(sub)*2)
			qb.WriteString("SELECT id,revision FROM source_epochs WHERE id IN (")
			args = args[:0]
			for i, id := range sub {
				if i > 0 {
					qb.WriteByte(',')
				}
				qb.WriteByte('?')
				args = append(args, id)
			}
			qb.WriteByte(')')
			rows, err := c.QueryContext(ctx, qb.String(), args...)
			if err != nil {
				return 0, nil, err
			}
			for rows.Next() {
				var id string
				var rev uint64
				if err := rows.Scan(&id, &rev); err != nil {
					rows.Close()
					return 0, nil, err
				}
				actualEpochs[id] = rev
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return 0, nil, err
			}
			rows.Close()
		}
		for _, id := range epochKeys {
			if actualEpochs[id] != basis.Epochs[id] {
				return 0, nil, errors.New("材料生成后资料已变化，请按原操作接续")
			}
		}
	}
	if len(basis.UsedOrgIDs) > 0 {
		seenOrg := make(map[int64]struct{}, len(basis.UsedOrgIDs))
		uniqOrgs := make([]int64, 0, len(basis.UsedOrgIDs))
		for _, orgID := range basis.UsedOrgIDs {
			if _, ok := seenOrg[orgID]; !ok {
				seenOrg[orgID] = struct{}{}
				uniqOrgs = append(uniqOrgs, orgID)
			}
		}
		ownerView := "live_assets"
		if basis.AllowArchived {
			ownerView = "searchable_assets"
		}
		args := make([]any, 0, sqlInBatchMax)
		for start := 0; start < len(uniqOrgs); start += sqlInBatchMax {
			sub := uniqOrgs[start:min(len(uniqOrgs), start+sqlInBatchMax)]
			var inClause strings.Builder
			inClause.Grow(len(sub) * 2)
			args = args[:0]
			for i, orgID := range sub {
				if i > 0 {
					inClause.WriteByte(',')
				}
				inClause.WriteByte('?')
				args = append(args, orgID)
			}
			inStr := inClause.String()
			rows, err := c.QueryContext(ctx, "SELECT o.id,o.asset,o.state,g.id FROM organizations o JOIN generations g ON g.seq=o.gen_id WHERE o.id IN ("+inStr+")", args...)
			if err != nil {
				return 0, nil, err
			}
			orgStates := make(map[int64][2]string, len(sub))
			for rows.Next() {
				var oid int64
				var assetID, st, gid string
				if err := rows.Scan(&oid, &assetID, &st, &gid); err != nil {
					rows.Close()
					return 0, nil, err
				}
				if assetID != "" {
					targets[assetID] = struct{}{}
				}
				orgStates[oid] = [2]string{st, gid}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return 0, nil, err
			}
			rows.Close()
			for _, orgID := range sub {
				st, ok := orgStates[orgID]
				if !ok {
					return 0, nil, errors.New("派生组织已退役，请重新获取")
				}
				if st[0] != "active" || (curGen != "" && st[1] != curGen) {
					return 0, nil, errors.New("派生组织状态已变化，请重新获取")
				}
			}
			// Root UsedOrgIDs may reference searchable_assets ONLY when basis.AllowArchived is true;
			// recursive cross-asset dependencies MUST ALWAYS reside in live_assets!
			var invalid int
			cteSQL := `WITH RECURSIVE closure(id, is_root) AS (
 SELECT id, 1 FROM organizations WHERE id IN (` + inStr + `)
 UNION
 SELECT target.id, 0 FROM closure x
  JOIN dependencies d ON d.organization=x.id
  JOIN organizations o ON o.id=x.id
  JOIN organizations target ON target.gen_id=o.gen_id AND target.asset=d.asset AND target.state='active'
 WHERE d.snapshot<>''
)
SELECT EXISTS(
 SELECT 1 FROM closure x
  JOIN organizations o ON o.id=x.id
  LEFT JOIN ` + ownerView + ` root_owner ON x.is_root=1 AND root_owner.id=o.asset
  LEFT JOIN live_assets dep_owner ON x.is_root=0 AND dep_owner.id=o.asset
 WHERE (x.is_root=1 AND (root_owner.id IS NULL OR root_owner.revision<>o.revision))
    OR (x.is_root=0 AND (dep_owner.id IS NULL OR dep_owner.revision<>o.revision))
    OR coalesce((SELECT revision FROM source_epochs WHERE id=o.asset),0)<>o.source_epoch
 UNION ALL
 SELECT 1 FROM closure x
  JOIN dependencies d ON d.organization=x.id
  JOIN organizations owner ON owner.id=x.id
  LEFT JOIN live_assets a ON a.id=d.asset
  LEFT JOIN organizations target ON target.gen_id=owner.gen_id AND target.asset=d.asset AND target.state='active'
 WHERE a.id IS NULL
    OR (d.revision<>0 AND a.revision<>d.revision)
    OR coalesce((SELECT revision FROM source_epochs WHERE id=d.asset),0)<>d.source_epoch
    OR (d.snapshot<>'' AND (target.snapshot IS NULL OR target.snapshot<>d.snapshot OR target.revision<>a.revision))
)`
			if err := c.QueryRowContext(ctx, cteSQL, args...).Scan(&invalid); err != nil {
				return 0, nil, err
			}
			if invalid != 0 {
				return 0, nil, errors.New("派生组织的依赖输入已失效，请重新获取")
			}
			depRows, err := c.QueryContext(ctx, `WITH RECURSIVE closure(id) AS (
 SELECT id FROM organizations WHERE id IN (`+inStr+`)
 UNION
 SELECT target.id FROM closure x
  JOIN dependencies d ON d.organization=x.id
  JOIN organizations o ON o.id=x.id
  JOIN organizations target ON target.gen_id=o.gen_id AND target.asset=d.asset AND target.state='active'
 WHERE d.snapshot<>''
) SELECT DISTINCT d.asset FROM closure x JOIN dependencies d ON d.organization=x.id`, args...)
			if err != nil {
				return 0, nil, err
			}
			for depRows.Next() {
				var depAsset string
				if err := depRows.Scan(&depAsset); err != nil {
					depRows.Close()
					return 0, nil, err
				}
				if depAsset != "" {
					targets[depAsset] = struct{}{}
				}
			}
			if err := depRows.Err(); err != nil {
				depRows.Close()
				return 0, nil, err
			}
			depRows.Close()
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	return curDelEpoch, targets, nil
}

// HandleDeliveryLease implements the 4-action continuous delivery lease contract
// (acquire | renew | reverify | release) under a single writeMu critical section,
// while maintaining compatibility with empty-action one-shot verification.
func (s *Store) HandleDeliveryLease(ctx context.Context, req contract.DeliveryLeaseRequest, decodeToken func(string) (DeliveryBasis, error)) (contract.DeliveryLeaseResponse, error) {
	action := strings.TrimSpace(req.Action)
	switch action {
	case "":
		if decodeToken == nil || strings.TrimSpace(req.Token) == "" {
			return contract.DeliveryLeaseResponse{}, errors.New("缺少交付凭据")
		}
		basis, err := decodeToken(req.Token)
		if err != nil {
			return contract.DeliveryLeaseResponse{}, err
		}
		if err := s.AuthorizeDeliveryBasis(ctx, basis); err != nil {
			return contract.DeliveryLeaseResponse{}, err
		}
		return contract.DeliveryLeaseResponse{OK: true}, nil

	case contract.DeliveryLeaseAcquire:
		var basis DeliveryBasis
		if strings.TrimSpace(req.Token) != "" {
			if decodeToken == nil {
				return contract.DeliveryLeaseResponse{}, errors.New("不支持解析交付凭据")
			}
			var err error
			basis, err = decodeToken(req.Token)
			if err != nil {
				return contract.DeliveryLeaseResponse{}, err
			}
		}
		ctx = context.WithValue(ctx, skipDeliveryCollectorKey{}, true)
		c, done, err := s.reader(ctx)
		if err != nil {
			return contract.DeliveryLeaseResponse{}, err
		}
		defer done()
		leaseID, err := newID()
		if err != nil {
			return contract.DeliveryLeaseResponse{}, err
		}
		s.writeMu.Lock()
		delEpoch, targets, vErr := s.verifyDeliveryBasisLocked(ctx, c, basis)
		if vErr != nil {
			s.writeMu.Unlock()
			return contract.DeliveryLeaseResponse{}, vErr
		}
		for _, id := range req.TargetAssetIDs {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				targets[trimmed] = struct{}{}
			}
		}
		now := s.now()
		exp := now.Add(DefaultDeliveryLeaseTTL)
		sorted := make([]string, 0, len(targets))
		for id := range targets {
			sorted = append(sorted, id)
		}
		sort.Strings(sorted)
		s.deliveryLeasesMu.Lock()
		s.pruneExpiredDeliveryLeasesLocked(now)
		s.deliveryLeases[leaseID] = &deliveryLeaseEntry{
			id:              leaseID,
			targetAssetIDs:  targets,
			grantedDelEpoch: delEpoch,
			expiresAt:       exp,
		}
		s.deliveryLeasesMu.Unlock()
		s.writeMu.Unlock()
		return contract.DeliveryLeaseResponse{
			OK:              true,
			LeaseID:         leaseID,
			TargetAssetIDs:  sorted,
			GrantedDelEpoch: delEpoch,
			ExpiresAtUnixMs: exp.UnixMilli(),
		}, nil

	case contract.DeliveryLeaseRenew:
		leaseID := strings.TrimSpace(req.LeaseID)
		if leaseID == "" {
			return contract.DeliveryLeaseResponse{}, errors.New("缺少交付租约标识")
		}
		now := s.now()
		exp := now.Add(DefaultDeliveryLeaseTTL)
		s.deliveryLeasesMu.Lock()
		s.pruneExpiredDeliveryLeasesLocked(now)
		entry, ok := s.deliveryLeases[leaseID]
		if !ok {
			// Re-register surviving blocked-writer connector across daemon restart!
			targets := make(map[string]struct{}, len(req.TargetAssetIDs))
			for _, id := range req.TargetAssetIDs {
				if trimmed := strings.TrimSpace(id); trimmed != "" {
					targets[trimmed] = struct{}{}
				}
			}
			entry = &deliveryLeaseEntry{
				id:              leaseID,
				targetAssetIDs:  targets,
				grantedDelEpoch: req.GrantedDelEpoch,
				expiresAt:       exp,
			}
			s.deliveryLeases[leaseID] = entry
		} else {
			entry.expiresAt = exp
			for _, id := range req.TargetAssetIDs {
				if trimmed := strings.TrimSpace(id); trimmed != "" {
					entry.targetAssetIDs[trimmed] = struct{}{}
				}
			}
		}
		delEpoch := entry.grantedDelEpoch
		s.deliveryLeasesMu.Unlock()
		return contract.DeliveryLeaseResponse{
			OK:              true,
			LeaseID:         leaseID,
			GrantedDelEpoch: delEpoch,
			ExpiresAtUnixMs: exp.UnixMilli(),
		}, nil

	case contract.DeliveryLeaseReverify:
		leaseID := strings.TrimSpace(req.LeaseID)
		var basis DeliveryBasis
		if strings.TrimSpace(req.Token) != "" {
			if decodeToken == nil {
				return contract.DeliveryLeaseResponse{}, errors.New("不支持解析交付凭据")
			}
			var err error
			basis, err = decodeToken(req.Token)
			if err != nil {
				if leaseID != "" {
					s.releaseDeliveryLease(leaseID)
				}
				return contract.DeliveryLeaseResponse{}, err
			}
		}
		ctx = context.WithValue(ctx, skipDeliveryCollectorKey{}, true)
		c, done, err := s.reader(ctx)
		if err != nil {
			return contract.DeliveryLeaseResponse{}, err
		}
		defer done()
		s.writeMu.Lock()
		delEpoch, targets, vErr := s.verifyDeliveryBasisLocked(ctx, c, basis)
		if vErr != nil {
			if leaseID != "" {
				s.deliveryLeasesMu.Lock()
				delete(s.deliveryLeases, leaseID)
				s.deliveryLeasesMu.Unlock()
			}
			s.writeMu.Unlock()
			s.wakeMaintenance()
			return contract.DeliveryLeaseResponse{}, vErr
		}
		now := s.now()
		exp := now.Add(DefaultDeliveryLeaseTTL)
		if leaseID != "" {
			s.deliveryLeasesMu.Lock()
			s.pruneExpiredDeliveryLeasesLocked(now)
			entry, ok := s.deliveryLeases[leaseID]
			if !ok {
				entry = &deliveryLeaseEntry{
					id:             leaseID,
					targetAssetIDs: targets,
				}
				s.deliveryLeases[leaseID] = entry
			} else {
				for id := range targets {
					entry.targetAssetIDs[id] = struct{}{}
				}
			}
			for _, id := range req.TargetAssetIDs {
				if trimmed := strings.TrimSpace(id); trimmed != "" {
					entry.targetAssetIDs[trimmed] = struct{}{}
				}
			}
			entry.grantedDelEpoch = delEpoch
			entry.expiresAt = exp
			s.deliveryLeasesMu.Unlock()
		}
		s.writeMu.Unlock()
		return contract.DeliveryLeaseResponse{
			OK:              true,
			LeaseID:         leaseID,
			GrantedDelEpoch: delEpoch,
			ExpiresAtUnixMs: exp.UnixMilli(),
		}, nil

	case contract.DeliveryLeaseRelease:
		leaseID := strings.TrimSpace(req.LeaseID)
		if leaseID != "" {
			s.releaseDeliveryLease(leaseID)
		}
		return contract.DeliveryLeaseResponse{OK: true}, nil

	default:
		return contract.DeliveryLeaseResponse{}, errors.New("不支持的交付租约动作")
	}
}

func (s *Store) releaseDeliveryLease(leaseID string) {
	s.deliveryLeasesMu.Lock()
	_, existed := s.deliveryLeases[leaseID]
	delete(s.deliveryLeases, leaseID)
	s.deliveryLeasesMu.Unlock()
	if existed {
		s.wakeMaintenance()
	}
}

func (s *Store) pruneExpiredDeliveryLeasesLocked(now time.Time) {
	for id, entry := range s.deliveryLeases {
		if !now.Before(entry.expiresAt) {
			delete(s.deliveryLeases, id)
		}
	}
}

func (s *Store) hasBlockingDeliveryLease(now time.Time, barrierDelEpoch uint64, targetAssets []string) bool {
	if !s.leaseObservationReadyAt.IsZero() && now.Before(s.leaseObservationReadyAt) {
		return true
	}
	s.deliveryLeasesMu.Lock()
	defer s.deliveryLeasesMu.Unlock()
	s.pruneExpiredDeliveryLeasesLocked(now)
	if len(s.deliveryLeases) == 0 || len(targetAssets) == 0 {
		return false
	}
	for _, entry := range s.deliveryLeases {
		if entry.grantedDelEpoch >= barrierDelEpoch {
			continue
		}
		for _, t := range targetAssets {
			if _, hit := entry.targetAssetIDs[t]; hit {
				return true
			}
		}
	}
	return false
}

type SearchCursorStamp struct {
	SystemID      string
	Generation    string
	AssetEpoch    uint64
	DerivedEpoch  uint64
	DeletionEpoch uint64
}

func readCursorSigningIdentity(ctx context.Context, q queryer) (string, string, uint64, error) {
	sysID, secret, delEpoch, err := readSystemAndConfirmSecret(ctx, q)
	if err == nil {
		return sysID, secret, delEpoch, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", "", 0, err
	}
	_ = q.QueryRowContext(ctx, "SELECT system,deletion_epoch FROM access_header WHERE singleton=1").Scan(&sysID, &delEpoch)
	var metaDel uint64
	if q.QueryRowContext(ctx, "SELECT "+currentDeletionEpochSQL).Scan(&metaDel) == nil && metaDel > delEpoch {
		delEpoch = metaDel
	}
	if sysID == "" {
		sysID = "bare-store"
	}
	instID, _ := readInstanceIDQueryer(ctx, q)
	sum := sha256.Sum256([]byte("bare-cursor-secret\x00" + sysID + "\x00" + instID))
	return sysID, hex.EncodeToString(sum[:]), delEpoch, nil
}

func (s *Store) SearchCursorStamp(ctx context.Context) (SearchCursorStamp, error) {
	var out SearchCursorStamp
	err := s.view(ctx, func(q queryer) error {
		sysID, _, delEpoch, e := readCursorSigningIdentity(ctx, q)
		if e != nil {
			return e
		}
		out.SystemID = sysID
		out.DeletionEpoch = delEpoch
		if e := q.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='asset_epoch'").Scan(&out.AssetEpoch); e != nil {
			return e
		}
		e = q.QueryRowContext(ctx, "SELECT generation,epoch FROM derived_state WHERE singleton=1").Scan(&out.Generation, &out.DerivedEpoch)
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		return nil
	})
	return out, err
}

func computeCursorHMAC(secretHex, domain, systemID string, payload []byte) ([32]byte, error) {
	var out [32]byte
	key, err := hex.DecodeString(secretHex)
	if err != nil || len(key) != 32 {
		return out, errors.New("游标签名密钥无效")
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(domain))
	mac.Write([]byte{0})
	mac.Write([]byte(systemID))
	mac.Write([]byte{0})
	mac.Write(payload)
	copy(out[:], mac.Sum(nil))
	return out, nil
}

func (s *Store) SignCursorPayload(ctx context.Context, domain string, payload []byte) ([32]byte, error) {
	var sig [32]byte
	err := s.view(ctx, func(q queryer) error {
		sysID, secret, _, e := readCursorSigningIdentity(ctx, q)
		if e != nil {
			return e
		}
		var hErr error
		sig, hErr = computeCursorHMAC(secret, domain, sysID, payload)
		return hErr
	})
	return sig, err
}

func (s *Store) VerifyCursorPayload(ctx context.Context, domain string, payload, expectedSig []byte) (bool, error) {
	if len(expectedSig) != 32 {
		return false, nil
	}
	var ok bool
	err := s.view(ctx, func(q queryer) error {
		sysID, secret, _, e := readCursorSigningIdentity(ctx, q)
		if e != nil {
			return e
		}
		actual, hErr := computeCursorHMAC(secret, domain, sysID, payload)
		if hErr != nil {
			return hErr
		}
		ok = subtle.ConstantTimeCompare(actual[:], expectedSig) == 1
		return nil
	})
	return ok, err
}
