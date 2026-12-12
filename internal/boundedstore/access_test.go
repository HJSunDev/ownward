package boundedstore

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/HJSunDev/ownward/internal/contract"
)

func TestStoppingAndEpochAdvanceBlockPreparedMutationAndDelivery(t *testing.T) {
	s := openTest(t, filepath.Join(t.TempDir(), "ownward.sqlite"))
	ctx := context.Background()
	if err := s.PublishAccess(ctx, AccessHeader{System: "system", Revision: 1, DeletionEpoch: 0}, 0); err != nil {
		t.Fatal(err)
	}
	writeCtx, err := s.BeginAccess(ctx, "", contract.MaintainPermission)
	if err != nil {
		t.Fatal(err)
	}
	op := operation("revoke")
	write := stageTest(t, s, op, "a", "正文", 1)
	if err = s.PublishAccess(ctx, AccessHeader{System: "system", Revision: 2, DeletionEpoch: 0, Stopping: true}, 1); err != nil {
		t.Fatal(err)
	}
	if err = s.Publish(writeCtx, receipt(op, write), []AssetWrite{write}); !errors.Is(err, ErrAccess) {
		t.Fatal("停止状态写入未拒绝", err)
	}
	if err = s.AuthorizeDelivery(writeCtx, nil); !errors.Is(err, ErrAccess) {
		t.Fatal("停止状态交付未拒绝", err)
	}
	if err = s.PublishAccess(ctx, AccessHeader{System: "system", Revision: 3, DeletionEpoch: 1, Stopping: false}, 2); err != nil {
		t.Fatal(err)
	}
	if err = s.AuthorizeDelivery(writeCtx, nil); !errors.Is(err, ErrAccess) {
		t.Fatal("删除纪元推进后旧调用未失效", err)
	}
	if _, err = s.ReadAssetMeta(ctx, "a", 0); !errors.Is(err, ErrNotFound) {
		t.Fatal("被拒绝暂存可见", err)
	}
	if err = s.Abandon(ctx, write.Payload); err != nil {
		t.Fatal(err)
	}
}

func TestControlAuthorityCASAndStorageLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ownward.sqlite")
	s := openTest(t, path)
	ctx := context.Background()
	if other, err := Open(ctx, path, Options{Budget: s.budget}); err == nil {
		other.Close()
		t.Fatal("重复实例取得资料库")
	}
	auth, err := s.OpenControlAuthority(ctx, contract.ControlState{
		Schema:                 contract.ControlStateSchema,
		Revision:               1,
		ActiveComposition:      "comp-1",
		ActiveKernelGeneration: "kern-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	cur := auth.ReadControl()
	if cur.ReadError != nil || cur.Revision != 1 || len(cur.ConfirmSecret) != 64 {
		t.Fatalf("unexpected initial control state: %#v", cur)
	}
	select {
	case <-s.BaseVectorWake():
	default:
		t.Fatal("missing initial control publication notification")
	}
	next := cur
	next.Revision = 2
	next.ActiveKernelGeneration = "kern-2"
	if _, err := auth.CompareAndSwapControl(1, next); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.BaseVectorWake():
	default:
		t.Fatal("missing control revision notification")
	}
	if _, err := auth.CompareAndSwapControl(1, next); err == nil {
		t.Fatal("过期控制修订被接受")
	}
	select {
	case <-s.BaseVectorWake():
		t.Fatal("rejected control revision woke the vector worker")
	default:
	}
	after := auth.ReadControl()
	if after.ReadError != nil || after.Revision != 2 || after.ActiveKernelGeneration != "kern-2" {
		t.Fatalf("unexpected control state after CAS: %#v", after)
	}
}
