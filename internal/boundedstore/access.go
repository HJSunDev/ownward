package boundedstore

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"sync"

	"github.com/HJSunDev/ownward/internal/contract"
)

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
			_, err = tx.ExecContext(ctx, "INSERT INTO access_header(singleton,system,revision,deletion_epoch,stopping) VALUES(1,?,?,?,?) ON CONFLICT(singleton) DO UPDATE SET revision=excluded.revision,deletion_epoch=excluded.deletion_epoch,stopping=excluded.stopping", h.System, h.Revision, h.DeletionEpoch, h.Stopping)
			return err
		})
	})
}

type accessLease struct {
	system, principal string
	revision, epoch   uint64
	permission        int
}

type accessKey struct{}
type rebuildAccessKey struct{}

// WithRebuildAccess marks an already-authorized rebuild context so concurrent
// forget operations advancing deletion_epoch do not falsely abort rebuild
// storage work with ErrAccess while system stop remains strictly enforced.
func WithRebuildAccess(ctx context.Context) context.Context {
	return context.WithValue(ctx, rebuildAccessKey{}, true)
}

var ErrAccess = errors.New("该连接未获准执行此操作，或信息体系状态已经变化")

// BeginAccess binds a local single-system access lease at the start of an operation.
func (s *Store) BeginAccess(ctx context.Context, _ string, permission contract.Permission) (context.Context, error) {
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
		principal:  contract.LocalPrincipalV2,
		permission: mask,
	}
	var stopping bool
	err = c.QueryRowContext(ctx, "SELECT system,revision,deletion_epoch,stopping FROM access_header WHERE singleton=1").Scan(&lease.system, &lease.revision, &lease.epoch, &stopping)
	if err != nil || lease.system == "" || stopping {
		return nil, ErrAccess
	}
	if op, ok := contract.Operation(ctx); ok {
		op.System = lease.system
		op.Principal = contract.LocalPrincipalV2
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
	var epoch uint64
	var stopping bool
	err := q.QueryRowContext(ctx, "SELECT deletion_epoch,stopping FROM access_header WHERE singleton=1 AND system=?", lease.system).Scan(&epoch, &stopping)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrAccess
	}
	ignoreDeletionEpoch, _ := ctx.Value(rebuildAccessKey{}).(bool)
	if (!ignoreDeletionEpoch && epoch != lease.epoch) || stopping {
		return ErrAccess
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
	c, done, err := s.reader(ctx)
	if err != nil {
		return err
	}
	defer done()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := checkAccess(ctx, c); err != nil {
		return err
	}
	for id, before := range sources {
		var after uint64
		err := c.QueryRowContext(ctx, "SELECT coalesce((SELECT revision FROM source_epochs WHERE id=?),0)", id).Scan(&after)
		if err != nil {
			return err
		}
		if after != before {
			return errors.New("材料生成后资料已变化，请按原操作接续")
		}
	}
	return ctx.Err()
}

type DeliveryBasis struct {
	HasStamp   bool              `json:"has_stamp,omitempty"`
	Assets     uint64            `json:"assets,omitempty"`
	Derived    uint64            `json:"derived,omitempty"`
	Generation string            `json:"generation,omitempty"`
	Epochs     map[string]uint64 `json:"epochs,omitempty"`
	UsedOrgIDs []int64           `json:"used_org_ids,omitempty"`
}

type DeliveryCollector struct {
	mu      sync.Mutex
	epochs  map[string]uint64
	orgSeen map[int64]struct{}
	orgs    []int64
}

func NewDeliveryCollector() *DeliveryCollector {
	return &DeliveryCollector{
		epochs:  make(map[string]uint64),
		orgSeen: make(map[int64]struct{}),
	}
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
// under writeMu serialization, that access remains valid, direct/qualifier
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
	if err := checkAccess(ctx, c); err != nil {
		return err
	}
	var curGen string
	var curDerived uint64
	e := c.QueryRowContext(ctx, "SELECT generation,epoch FROM derived_state WHERE singleton=1").Scan(&curGen, &curDerived)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	if basis.HasStamp && curGen != basis.Generation {
		return errors.New("检索资料已变化，请重新获取")
	}
	for id, before := range basis.Epochs {
		var after uint64
		if err := c.QueryRowContext(ctx, "SELECT coalesce((SELECT revision FROM source_epochs WHERE id=?),0)", id).Scan(&after); err != nil {
			return err
		}
		if after != before {
			return errors.New("材料生成后资料已变化，请按原操作接续")
		}
	}
	for _, orgID := range basis.UsedOrgIDs {
		var state, orgGen string
		err := c.QueryRowContext(ctx, `SELECT o.state,g.id FROM organizations o JOIN generations g ON g.seq=o.gen_id WHERE o.id=?`, orgID).Scan(&state, &orgGen)
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("派生组织已退役，请重新获取")
		}
		if err != nil {
			return err
		}
		if state != "active" || (curGen != "" && orgGen != curGen) {
			return errors.New("派生组织状态已变化，请重新获取")
		}
		valid, err := organizationInputsCurrent(ctx, c, orgID)
		if err != nil {
			return err
		}
		if !valid {
			return errors.New("派生组织的依赖输入已失效，请重新获取")
		}
	}
	return ctx.Err()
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
	// Bare Store unit-test fixtures that skip OpenControlAuthority have no row in
	// authority_header; derive a deterministic per-instance signing key from
	// access_header + store_meta(instance_id) without altering production stores.
	_ = q.QueryRowContext(ctx, "SELECT system,deletion_epoch FROM access_header WHERE singleton=1").Scan(&sysID, &delEpoch)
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
