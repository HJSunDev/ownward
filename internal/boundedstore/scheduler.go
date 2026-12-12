package boundedstore

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/HJSunDev/ownward/internal/resourcebudget"
)

type workClass int

const (
	controlWork workClass = iota
	maintenanceWork
	ordinaryWork
)

type workClassKey struct{}
type foregroundKey struct{}
type snapshotWriteKey struct{}
type seqClassKey struct{}
type rebuildWriteKey struct{}

type seqClass int

const (
	seqBusiness seqClass = iota
	seqBookkeeping
	seqAudit
)

func withBookkeepingSeq(ctx context.Context) context.Context {
	return context.WithValue(ctx, seqClassKey{}, seqBookkeeping)
}

func withAuditSeq(ctx context.Context) context.Context {
	return context.WithValue(ctx, seqClassKey{}, seqAudit)
}

func seqClassOf(ctx context.Context) seqClass {
	if c, ok := ctx.Value(seqClassKey{}).(seqClass); ok {
		return c
	}
	return seqBusiness
}

// WithRebuildWrite tags transactions belonging to the active rebuild barrier
// owner so final catch-up writes do not block on their own pause fence while
// still yielding to controlWork.
func WithRebuildWrite(ctx context.Context, ownerID string) context.Context {
	return context.WithValue(ctx, rebuildWriteKey{}, ownerID)
}

func rebuildWriteOwnerOf(ctx context.Context) string {
	if owner, ok := ctx.Value(rebuildWriteKey{}).(string); ok {
		return owner
	}
	return ""
}

const maxParallelOrdinaryWork = 4

// BeginForeground orders whole workspaces before their memory reservations.
// Up to maxParallelOrdinaryWork foreground calls execute concurrently while
// yielding cleanly to control operations and exclusive maintenance barriers.
func (s *Store) BeginForeground(ctx context.Context) (context.Context, func(), error) {
	if ctx.Value(foregroundKey{}) == s {
		return ctx, func() {}, nil
	}
	if e := s.workAdmission.acquire(ctx, ordinaryWork); e != nil {
		return nil, nil, e
	}
	var once sync.Once
	return context.WithValue(ctx, foregroundKey{}, s), func() { once.Do(func() { s.workAdmission.release(ordinaryWork) }) }, nil
}

// BeginRebuildBarrier acquires the outermost workAdmission gate FIRST (letting
// any in-flight foreground operations finish cleanly), then pauses ordinary
// direct store writes while admitting controlWork unconditionally and allowing
// the barrier owner's tagged catch-up writes without self-deadlock.
func (s *Store) BeginRebuildBarrier(ctx context.Context, ownerID string) (context.Context, func(), error) {
	if ownerID == "" {
		return nil, nil, errors.New("重建栅栏缺少持有者身份")
	}
	if e := s.workAdmission.acquire(ctx, maintenanceWork); e != nil {
		return nil, nil, e
	}
	barrierCtx, cancel := context.WithCancel(ctx)
	barrierCtx = workContext(barrierCtx, maintenanceWork)
	barrierCtx = context.WithValue(barrierCtx, foregroundKey{}, s)
	barrierCtx = WithRebuildWrite(barrierCtx, ownerID)

	s.readerMu.Lock()
	s.rebuildPauseOwner = ownerID
	s.rebuildBarrierCancel = cancel
	s.signalReadersLocked()
	s.readerMu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			s.readerMu.Lock()
			if s.rebuildPauseOwner == ownerID {
				s.rebuildPauseOwner = ""
				s.rebuildBarrierCancel = nil
				s.signalReadersLocked()
			}
			s.readerMu.Unlock()
			cancel()
			s.workAdmission.release(maintenanceWork)
		})
	}
	return barrierCtx, release, nil
}

func (s *Store) cancelRebuildBarrier() {
	s.readerMu.Lock()
	cancel := s.rebuildBarrierCancel
	s.readerMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func workContext(ctx context.Context, class workClass) context.Context {
	return context.WithValue(ctx, workClassKey{}, class)
}

// WithControlWork marks a context as short-lived control/forget status work so
// reader leases are not spuriously cancelled by TRUNCATE checkpoint barriers.
func WithControlWork(ctx context.Context) context.Context {
	return workContext(ctx, controlWork)
}
func classOf(ctx context.Context) workClass {
	if c, ok := ctx.Value(workClassKey{}).(workClass); ok {
		return c
	}
	return ordinaryWork
}

// workGate admits up to maxParallelOrdinaryWork concurrent ordinary workspaces
// while keeping controlWork and maintenanceWork exclusive and starvation-free.
type workGate struct {
	mu              sync.Mutex
	activeOrdinary  int
	activeExclusive bool
	waiting         [3]int
	last            workClass
	changed         chan struct{}
}

func (g *workGate) acquire(ctx context.Context, class workClass) error {
	g.mu.Lock()
	if g.changed == nil {
		g.changed = make(chan struct{})
	}
	g.waiting[class]++
	defer func() { g.waiting[class]--; g.mu.Unlock() }()
	for {
		if err := ctx.Err(); err != nil {
			g.signal()
			return err
		}
		var allowed bool
		switch class {
		case controlWork:
			allowed = !g.activeExclusive && g.activeOrdinary == 0
		case maintenanceWork:
			allowed = !g.activeExclusive && g.activeOrdinary == 0 && g.waiting[controlWork] == 0 && !(g.waiting[ordinaryWork] > 0 && g.last == maintenanceWork)
		default:
			allowed = !g.activeExclusive && g.activeOrdinary < maxParallelOrdinaryWork && g.waiting[controlWork] == 0
			if allowed && g.waiting[maintenanceWork] > 0 && g.last != maintenanceWork {
				// Yield once to waiting maintenance rather than letting an infinite stream of
				// overlapping ordinary calls starve maintenance or rebuild barriers.
				allowed = false
			}
		}
		if allowed {
			if class == ordinaryWork {
				g.activeOrdinary++
				g.last = ordinaryWork
			} else {
				g.activeExclusive = true
				if class == maintenanceWork {
					g.last = maintenanceWork
				}
			}
			return nil
		}
		changed := g.changed
		g.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		}
		g.mu.Lock()
	}
}

func (g *workGate) signal() {
	if g.changed != nil {
		close(g.changed)
		g.changed = make(chan struct{})
	}
}

func (g *workGate) release(class workClass) {
	g.mu.Lock()
	if class == ordinaryWork {
		if g.activeOrdinary > 0 {
			g.activeOrdinary--
		}
	} else {
		g.activeExclusive = false
	}
	g.signal()
	g.mu.Unlock()
}

func (g *workGate) Unlock() { g.release(controlWork) }

// Controls take the next transaction; maintenance and ordinary writers alternate
// when both are waiting. No waiter holds a database transaction.
type writeGate struct {
	mu      sync.Mutex
	busy    bool
	waiting [3]int
	last    workClass
	changed chan struct{}
}

func (g *writeGate) acquire(ctx context.Context, class workClass) error {
	g.mu.Lock()
	if g.changed == nil {
		g.changed = make(chan struct{})
	}
	g.waiting[class]++
	defer func() { g.waiting[class]--; g.mu.Unlock() }()
	for {
		if err := ctx.Err(); err != nil {
			g.signal()
			return err
		}
		allowed := !g.busy
		if class != controlWork && g.waiting[controlWork] > 0 {
			allowed = false
		}
		if class == ordinaryWork && g.waiting[maintenanceWork] > 0 && g.last != maintenanceWork {
			allowed = false
		}
		if class == maintenanceWork && g.waiting[ordinaryWork] > 0 && g.last == maintenanceWork {
			allowed = false
		}
		if allowed {
			g.busy = true
			// 控制插队不改变普通写入与维护的轮换历史。
			if class != controlWork {
				g.last = class
			}
			return nil
		}
		changed := g.changed
		g.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		}
		g.mu.Lock()
	}
}
func (g *writeGate) signal() { close(g.changed); g.changed = make(chan struct{}) }
func (g *writeGate) Lock()   { _ = g.acquire(context.Background(), ordinaryWork) }
func (g *writeGate) Unlock() { g.mu.Lock(); g.busy = false; g.signal(); g.mu.Unlock() }

const (
	walPassive  = 8 * resourcebudget.MiB
	walOrdinary = 24 * resourcebudget.MiB
	walControl  = 32 * resourcebudget.MiB
	// Reserve for a <=1 MiB batch plus measured B-tree/overflow-page writes.
	walTransactionReserve = 2 * resourcebudget.MiB
)

type readConnection struct {
	*sql.Conn
	ctx               context.Context
	settleTransaction func()
}

func (c *readConnection) BeginTx(_ context.Context, o *sql.TxOptions) (*sql.Tx, error) {
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	// Own the cancellation rollback. database/sql marks a transaction done
	// before the driver finishes ROLLBACK; another caller must not reuse this
	// pinned connection until that driver operation has actually returned.
	tx, err := c.Conn.BeginTx(context.WithoutCancel(c.ctx), o)
	if err != nil {
		return nil, err
	}
	finished := make(chan struct{})
	stop := context.AfterFunc(c.ctx, func() {
		defer close(finished)
		_ = tx.Rollback()
	})
	c.settleTransaction = func() {
		if !stop() {
			<-finished
		}
		_ = tx.Rollback()
	}
	return tx, nil
}
func (c *readConnection) QueryContext(_ context.Context, q string, a ...any) (*sql.Rows, error) {
	return c.Conn.QueryContext(c.ctx, q, a...)
}
func (c *readConnection) QueryRowContext(_ context.Context, q string, a ...any) *sql.Row {
	return c.Conn.QueryRowContext(c.ctx, q, a...)
}
func (c *readConnection) ExecContext(_ context.Context, q string, a ...any) (sql.Result, error) {
	return c.Conn.ExecContext(c.ctx, q, a...)
}

func (s *Store) walBytes() int64 {
	i, e := os.Stat(s.path + "-wal")
	if e != nil {
		return 0
	}
	return i.Size()
}
func (s *Store) signalReadersLocked() { close(s.readerChanged); s.readerChanged = make(chan struct{}) }
func (s *Store) setDraining(v bool) {
	s.readerMu.Lock()
	if s.draining != v {
		s.draining = v
		s.signalReadersLocked()
	}
	s.readerMu.Unlock()
}

type readerLease struct {
	cancel  context.CancelFunc
	control bool
}

func (s *Store) cancelReaders(all ...bool) {
	s.readerMu.Lock()
	defer s.readerMu.Unlock()
	for _, lease := range s.activeReaders {
		if !lease.control || (len(all) > 0 && all[0]) {
			lease.cancel()
		}
	}
}
func (s *Store) checkpointLocked(ctx context.Context, mode string) (bool, error) {
	var busy, log, done int
	// Do not wait inside SQLite while owning the control write slot.
	if _, e := s.writer.ExecContext(ctx, "PRAGMA busy_timeout=0"); e != nil {
		return false, e
	}
	e := s.writer.QueryRowContext(ctx, "PRAGMA wal_checkpoint("+mode+")").Scan(&busy, &log, &done)
	_, restore := s.writer.ExecContext(context.WithoutCancel(ctx), "PRAGMA busy_timeout=1000")
	return busy == 0 && (log < 0 || log == done), errors.Join(e, restore)
}

// admitWrite returns with writeMu held. Read leases are cancellable only when
// the control reserve is exhausted, never on periodic PASSIVE checkpoints.
func (s *Store) admitWrite(ctx context.Context) error {
	class := classOf(ctx)
	for {
		if e := s.writeMu.acquire(ctx, class); e != nil {
			return e
		}
		s.readerMu.Lock()
		frozen, pauseOwner, freezeChanged := s.copyFrozen, s.rebuildPauseOwner, s.readerChanged
		s.readerMu.Unlock()
		pausedForRebuild := pauseOwner != "" && class != controlWork && rebuildWriteOwnerOf(ctx) != pauseOwner
		if (frozen && class != controlWork) || pausedForRebuild {
			s.writeMu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-freezeChanged:
			}
			continue
		}
		wal := s.walBytes()
		limit := int64(walOrdinary)
		if class == controlWork {
			limit = walControl
		}
		if wal+walTransactionReserve < limit {
			return nil
		}
		s.setDraining(true)
		if class == controlWork {
			s.cancelReaders()
		}
		s.readerMu.Lock()
		changed := s.readerChanged
		s.readerMu.Unlock()
		ok, e := s.checkpointLocked(ctx, "TRUNCATE")
		if e != nil {
			s.writeMu.Unlock()
			return e
		}
		if ok {
			s.walNeedsPassive = false
			s.setDraining(false)
			s.readerMu.Lock()
			s.walRetryPending = false
			s.readerMu.Unlock()
			return nil
		}
		// An in-snapshot repair hint may not wait on its own snapshot.
		_, inside := ctx.Value(snapshotKey{}).(snapshot)
		if inside || ctx.Value(snapshotWriteKey{}) != nil {
			s.writeMu.Unlock()
			return errors.New("旧读快照阻止维护，请结束当前读取后接续")
		}
		s.writeMu.Unlock()
		if class == controlWork {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-changed:
			case <-time.After(10 * time.Millisecond):
			}
		} else {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-changed:
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
}

type suppressMaintainWakeKey struct{}

func withSuppressMaintainWake(ctx context.Context) context.Context {
	return context.WithValue(ctx, suppressMaintainWakeKey{}, true)
}

func (s *Store) afterWrite(ctx context.Context) {
	if classOf(ctx) != maintenanceWork && ctx.Value(suppressMaintainWakeKey{}) == nil {
		s.wakeMaintenance()
	}
}
