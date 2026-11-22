//go:build windows

package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/adapter/remote"
	"github.com/HJSunDev/ownward/internal/assembly"
	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/informationcontrol"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

func TestR17_UnreadableTransfersDirBlocksForgetCompletion(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	r, tok := openTestRuntimeForCmd(t, dataDir)
	defer r.Close()
	owner := informationcontrol.Authenticate(ctx, tok)

	a, err := r.Product().Create(owner, contract.CreateInput{Content: "R17_SYNTHETIC_DIR_ENUM_FAIL_CLOSED"})
	if err != nil {
		t.Fatal(err)
	}

	transferRoot := filepath.Join(root, "transfers")
	orphan := filepath.Join(transferRoot, "orphan-transfer", "received.zip")
	if err := os.MkdirAll(filepath.Dir(orphan), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphan, []byte("R17_SYNTHETIC_DIR_ENUM_FAIL_CLOSED"), 0o600); err != nil {
		t.Fatal(err)
	}

	host := &serviceHost{
		settings: installation{Root: root, DataDir: dataDir},
		life:     ctx,
		runtime:  r,
		receiver: receiverState{ID: "orphan-transfer", Status: "active"},
	}

	ptr, err := windows.UTF16PtrFromString(transferRoot)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(ptr, windows.FILE_LIST_DIRECTORY, 0, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	locked := true
	defer func() {
		if locked {
			_ = windows.CloseHandle(handle)
		}
	}()
	if _, listErr := os.ReadDir(transferRoot); listErr == nil {
		t.Fatal("expected Windows directory handle to block os.ReadDir")
	}

	r.Management().SetRelatedCleanup(func() error {
		return host.cleanCancelled(ctx, r)
	})
	if _, err := r.Management().Manage(owner, contract.ManagementRequest{
		ID:        "r17-forget-dir-enum-fail",
		Operation: "forget",
		Targets:   []contract.AssetVersion{{ID: a.Information.ID, Revision: 1}},
	}); err != nil {
		t.Fatal(err)
	}

	// While transfers directory cannot be enumerated, forget MUST NOT complete!
	time.Sleep(400 * time.Millisecond)
	rec, err := r.Management().Receipt(owner, "r17-forget-dir-enum-fail")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Status == "completed" {
		t.Fatal("R16-5 violated: unreadable transfers directory treated as empty and forget falsely completed")
	}

	// Release directory handle -> next retry MUST clean orphan and complete forget!
	if err := windows.CloseHandle(handle); err != nil {
		t.Fatal(err)
	}
	locked = false

	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		rec, err = r.Management().Receipt(owner, "r17-forget-dir-enum-fail")
		if err != nil {
			t.Fatal(err)
		}
		if rec.Status == "completed" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if rec.Status != "completed" {
		t.Fatalf("expected forget to complete after transfers dir became readable, got %s", rec.Status)
	}
	if _, statErr := os.Stat(orphan); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("orphan transfer archive survived forget completion: %v", statErr)
	}
}

type r18CountingLockClient struct {
	assembly.LiveServiceClient
	acquisitions int
}

func (c *r18CountingLockClient) AcquireServiceLock(ctx context.Context) (io.Closer, error) {
	c.acquisitions++
	return c.LiveServiceClient.AcquireServiceLock(ctx)
}

func TestR18_RealEntryLifecycleProbeAndServiceLockBoundaries(t *testing.T) {
	t.Run("R17_1_RealProbeAllowsSyncActivationViaHTTP", func(t *testing.T) {
		exe := os.Getenv("OWNWARD_CURRENT_RELEASE_EXE")
		if exe == "" {
			t.Skip("OWNWARD_CURRENT_RELEASE_EXE not set")
		}
		root := t.TempDir()
		data := filepath.Join(root, "data")
		t.Setenv("APPDATA", filepath.Join(root, "config"))
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))

		r, _ := openTestRuntimeForCmd(t, data)
		source := r.Streaming().Store.StoreID()
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", filepath.ToSlash(filepath.Join(data, "stores", source, "ownward.sqlite")))
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Exec("UPDATE store_meta SET value=5 WHERE key='format'; PRAGMA wal_checkpoint(TRUNCATE)")
		_ = db.Close()
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := filepath.Abs(filepath.Join("..", "..", "bin", "embedding"))
		if err != nil {
			t.Fatal(err)
		}
		verified, err := assembly.PreflightSharedConnector(assembly.Collaborative, bundle)
		if err != nil {
			t.Fatal(err)
		}
		live := newLocalLiveServiceClient(data, verified.Composition, io.Discard, nil)
		t.Cleanup(func() {
			c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = live.StopProbingService(c)
			_ = live.StopUnmanaged(c)
		})
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		_, err = assembly.ExecuteUpgrade(ctx, assembly.UpgradeRequest{
			DataDir: data, ProductSemantics: assembly.Collaborative, VectorBundleDir: bundle,
			KeepRollback: true, Live: live,
			Activation: boundedstore.UpgradeActivation{Kind: "desktop_install", NewExecutable: exe},
			FaultHook: func(p string) error {
				if p == boundedstore.UpgradePhaseAdmitting {
					return errors.New("stop before public admission")
				}
				return nil
			},
		})
		if err == nil {
			t.Fatal("expected stop at admitting_handoff")
		}
		j, err := boundedstore.ReadUpgradeJournal(data)
		if err != nil || j.Phase != boundedstore.UpgradePhaseAdmitting {
			t.Fatalf("unexpected fixture journal: err=%v phase=%s", err, j.Phase)
		}
		st, err := live.ProbeStatus(ctx)
		if err != nil || !st.Alive || !st.Probing || st.Admitting {
			t.Fatalf("expected unadmitted live probe: st=%+v err=%v", st, err)
		}
		if _, err := live.SyncActivationLive(ctx, j.ID, j.Activation, boundedstore.EntryStateUpdated); err != nil {
			t.Fatalf("R17-1 violated: real probe HTTP blocked sync-activation: %v", err)
		}
	})

	t.Run("R17_2_And_R17_5_RealManagedProbeLockReuseAndProbeFlagFailureRecovery", func(t *testing.T) {
		exe := os.Getenv("OWNWARD_CURRENT_RELEASE_EXE")
		if exe == "" {
			t.Skip("OWNWARD_CURRENT_RELEASE_EXE not set")
		}
		runCase := func(t *testing.T, phase string, lockFlag bool) {
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			root := t.TempDir()
			data := filepath.Join(root, "data")
			t.Setenv("APPDATA", filepath.Join(root, "config"))
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))

			r, _ := openTestRuntimeForCmd(t, data)
			sysID := r.UserControl().SystemID()
			if err := r.Close(); err != nil {
				t.Fatal(err)
			}
			ins, err := boundedstore.InspectDeployment(ctx, data)
			if err != nil {
				t.Fatal(err)
			}
			bundle := filepath.Join(filepath.Dir(exe), "embedding")
			verified, err := assembly.PreflightSharedConnector(assembly.Collaborative, bundle)
			if err != nil {
				t.Fatal(err)
			}
			dc, err := assembly.CurrentDataContract(assembly.Collaborative)
			if err != nil {
				t.Fatal(err)
			}
			addr := freeLoopbackAddr(t)
			id, err := remote.NewIdentity("https://"+addr, verified.Composition)
			if err != nil {
				t.Fatal(err)
			}
			id.Location.SystemID = sysID
			id.Location.Compatibility = dc.CompatibilityDigest()
			inst := installation{Root: root, DataDir: data, Name: "r18-probe-boundary", Listen: addr, Location: id.Location}
			if err := saveManagedInstallationConfig(inst, id); err != nil {
				t.Fatal(err)
			}
			if err := inst.vault().Save(ownerRecoveryScope(data), "owner-recovery", "r18-recovery-proof"); err != nil {
				t.Fatal(err)
			}
			flagPath := filepath.Join(data, "runtime", serviceProbingFlagFile)
			if err := os.MkdirAll(filepath.Dir(flagPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(flagPath, []byte("probing\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			live := newLocalLiveServiceClient(data, verified.Composition, io.Discard, nil)
			var child *exec.Cmd
			var childDone chan error
			var childOut bytes.Buffer
			stopChild := func() {
				if child != nil {
					_ = child.Process.Kill()
					if childDone != nil {
						<-childDone
						childDone = nil
					} else {
						_ = child.Wait()
					}
					child = nil
				}
			}
			t.Cleanup(stopChild)
			launch := func() assembly.LiveServiceStatus {
				childOut.Reset()
				child = exec.Command(exe, "service-run", "--data-dir", root)
				child.Stdout = &childOut
				child.Stderr = &childOut
				if err := child.Start(); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				cmd := child
				go func() { done <- cmd.Wait() }()
				childDone = done
				var lastSt assembly.LiveServiceStatus
				var lastErr error
				deadline := time.Now().Add(40 * time.Second)
				for time.Now().Before(deadline) {
					select {
					case exitErr := <-done:
						child = nil
						childDone = nil
						t.Fatalf("managed service-run exited prematurely: err=%v output=%q lastSt=%+v lastErr=%v", exitErr, childOut.String(), lastSt, lastErr)
					default:
					}
					st, pErr := live.ProbeStatus(ctx)
					lastSt, lastErr = st, pErr
					if pErr == nil && st.Alive && st.PID == child.Process.Pid {
						return st
					}
					time.Sleep(100 * time.Millisecond)
				}
				stopChild()
				t.Fatalf("managed service-run did not come up: output=%q lastSt=%+v lastErr=%v", childOut.String(), lastSt, lastErr)
				return assembly.LiveServiceStatus{}
			}
			st := launch()
			if !st.Probing || st.Admitting {
				t.Fatalf("expected closed probe gate on startup: %+v", st)
			}
			oldCfg, _ := json.Marshal(inst)
			hj := boundedstore.HandoverJournal{
				Schema:                   boundedstore.HandoverJournalSchema,
				SourceComposition:        ins.ControlState.ActiveComposition,
				SourceKernelGeneration:   ins.ControlState.ActiveKernelGeneration,
				SourceHasStoreCompat:     ins.HasStoreCompat,
				SourceStoreCompat:        ins.StoreCompat,
				HasBaselineBusinessSeq:   true,
				BaselineBusinessWriteSeq: ins.Stamp.BusinessWriteSeq,
				TargetComposition:        verified.Composition,
				StoreID:                  ins.StoreID,
				Phase:                    phase,
				StoreTouched:             true,
				EntryUpdated:             true,
				Activation: boundedstore.UpgradeActivation{
					Kind:             "managed_service",
					NewExecutable:    exe,
					OldExecutable:    exe,
					ServiceRoot:      root,
					ServiceIdentity:  st.ServiceIdentity,
					OldServiceConfig: oldCfg,
				},
			}
			if err := boundedstore.WriteHandoverJournal(data, hj); err != nil {
				t.Fatal(err)
			}
			var handle windows.Handle
			locked := false
			defer func() {
				if locked {
					_ = windows.CloseHandle(handle)
				}
			}()
			if lockFlag {
				ptr, err := windows.UTF16PtrFromString(flagPath)
				if err != nil {
					t.Fatal(err)
				}
				handle, err = windows.CreateFile(ptr, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
				if err != nil {
					t.Fatal(err)
				}
				locked = true
			}
			counted := &r18CountingLockClient{LiveServiceClient: live}
			opCtx, opCancel := context.WithTimeout(ctx, 15*time.Second)
			defer opCancel()
			res, upErr := assembly.ExecuteUpgrade(opCtx, assembly.UpgradeRequest{
				DataDir: data, ProductSemantics: assembly.Collaborative, VectorBundleDir: bundle,
				Live:       counted,
				Activation: boundedstore.UpgradeActivation{Kind: "managed_service", ServiceRoot: root, NewExecutable: exe},
			})
			if !lockFlag {
				if upErr != nil || !res.Finalized || counted.acquisitions != 1 {
					t.Fatalf("R17-2 violated: admitting_handoff resume failed or reacquired L2: acquisitions=%d finalized=%v err=%v", counted.acquisitions, res.Finalized, upErr)
				}
				return
			}
			// R17-5: With flag locked, admission MUST fail closed and keep handover.json & probing flag!
			if upErr == nil || res.Finalized {
				t.Fatalf("R17-5 violated: admission finalized despite locked service-probing.flag: res=%+v err=%v", res, upErr)
			}
			if !hasExistingHandoverJournal(data) || !managedInstallationNeedsUpgrade(inst, verified, dc) {
				t.Fatal("R17-5 violated: failed flag deletion dropped recovery state")
			}
			// Unlock flag -> retry completes cleanly and restart admits normally!
			_ = windows.CloseHandle(handle)
			locked = false
			res2, err2 := assembly.ExecuteUpgrade(ctx, assembly.UpgradeRequest{
				DataDir: data, ProductSemantics: assembly.Collaborative, VectorBundleDir: bundle,
				Live:       live,
				Activation: boundedstore.UpgradeActivation{Kind: "managed_service", ServiceRoot: root, NewExecutable: exe},
			})
			if err2 != nil || !res2.Finalized {
				t.Fatalf("R17-5 retry after unlock failed: res=%+v err=%v", res2, err2)
			}
			stopChild()
			restarted := launch()
			if restarted.Probing || !restarted.Admitting {
				t.Fatalf("R17-5 violated: restarted service re-entered probing after clean admission: %+v", restarted)
			}
		}
		t.Run("R17_2_AdmittingResumeSingleL2", func(t *testing.T) {
			runCase(t, boundedstore.UpgradePhaseAdmitting, false)
		})
		t.Run("R17_5_LockedProbeFlagRetainsRecoveryThenRecovers", func(t *testing.T) {
			runCase(t, "entry_updated", true)
		})
	})

	t.Run("R17_6_ConcurrentReceiverUpgradeReReadsLockedBaseline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		inst, id, _, verified, dc, bundle := seedR16ReceiverFixture(t, t.TempDir())
		var mu sync.Mutex
		running := true
		actualExe := "old.exe"
		aStopped := make(chan struct{})
		releaseA := make(chan struct{})
		inspect := func(installation) (managedServiceSnapshot, error) {
			mu.Lock()
			defer mu.Unlock()
			return managedServiceSnapshot{Exists: true, WasRunning: running, Executable: actualExe}, nil
		}
		apply := func(cfg installation, exe string) error {
			mu.Lock()
			actualExe = exe
			running = true
			mu.Unlock()
			if exe == "new.exe" {
				h := &serviceHost{settings: cfg, receiver: receiverState{ID: "r18-accepted-by-new", Snapshot: strings.Repeat("a", 64), Status: "ready"}}
				return h.saveReceiver()
			}
			return nil
		}
		aHooks := managedOSHooks{
			inspect: inspect,
			stop: func(installation) error {
				close(aStopped)
				<-releaseA
				mu.Lock()
				running = false
				mu.Unlock()
				return nil
			},
			upgrade: apply,
		}
		bStops := 0
		bHooks := managedOSHooks{
			inspect: inspect,
			stop: func(installation) error {
				mu.Lock()
				bStops++
				running = false
				mu.Unlock()
				return nil
			},
			upgrade: apply,
		}
		aDone := make(chan error, 1)
		bDone := make(chan error, 1)
		go func() {
			_, _, err := upgradeManagedInstallation(ctx, inst, id, verified, dc, bundle, "new.exe", false, aHooks, io.Discard)
			aDone <- err
		}()
		<-aStopped
		go func() {
			_, _, err := upgradeManagedInstallation(ctx, inst, id, verified, dc, bundle, "new.exe", false, bHooks, io.Discard)
			bDone <- err
		}()
		time.Sleep(150 * time.Millisecond)
		close(releaseA)
		aErr := <-aDone
		bErr := <-bDone
		persisted, _, err := loadInstallation(inst.Root)
		if err != nil {
			t.Fatal(err)
		}
		rec, _, err := loadReceiverTransferState(inst)
		if err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		exeNow := actualExe
		stops := bStops
		mu.Unlock()
		if aErr != nil || bErr != nil || stops != 0 || persisted.Location.Composition != verified.Composition || exeNow != "new.exe" || rec.Status != "ready" {
			t.Fatalf("R17-6 violated: aErr=%v bErr=%v bStops=%d comp=%s exe=%s rec=%s", aErr, bErr, stops, persisted.Location.Composition, exeNow, rec.Status)
		}
	})

	t.Run("R17_7_MissingOSServiceInstallsInsteadOfZeroActionReady", func(t *testing.T) {
		inst, id, _, verified, dc, bundle := seedR16ReceiverFixture(t, t.TempDir())
		installCalls := 0
		hooks := managedOSHooks{
			inspect:   func(installation) (managedServiceSnapshot, error) { return managedServiceSnapshot{Exists: false}, nil },
			stop:      func(installation) error { return nil },
			upgrade:   func(installation, string) error { installCalls++; return nil },
			configure: func(installation, string) error { installCalls++; return nil },
			install:   func(installation) error { installCalls++; return nil },
		}
		_, res, err := upgradeManagedInstallation(context.Background(), inst, id, verified, dc, bundle, "new.exe", false, hooks, io.Discard)
		if err != nil || !res.Finalized || installCalls == 0 {
			t.Fatalf("R17-7 violated: missing OS service did not invoke install/upgrade: calls=%d res=%+v err=%v", installCalls, res, err)
		}
	})
}

func TestR20_SCMReadinessAndCompensationInvariants(t *testing.T) {
	t.Run("R19_1_CompensationStopsTargetAndRestoresActualOldProcess", func(t *testing.T) {
		ctx := context.Background()
		inst, id, _, verified, dc, bundle := seedR16ReceiverFixture(t, t.TempDir())
		configuredExe, liveExe, liveComp := "old.exe", "old.exe", inst.Location.Composition
		scmState := svc.Running
		stops := 0
		hooks := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				var pid uint32
				if scmState != svc.Stopped {
					pid = 1001
				}
				return snapshotFromWinServiceState(true, scmState, configuredExe, pid, liveExe), nil
			},
			stop: func(installation) error {
				stops++
				scmState = svc.Stopped
				liveExe = ""
				return nil
			},
			upgrade: func(cfg installation, exe string) error {
				configuredExe = exe
				if scmState == svc.Stopped {
					liveExe = exe
					liveComp = cfg.Location.Composition
					scmState = svc.Running
				}
				if exe == "new.exe" {
					return errors.New("SCM startup confirmation failed after target process started")
				}
				return nil
			},
		}
		_, _, upErr := upgradeManagedInstallation(ctx, inst, id, verified, dc, bundle, "new.exe", false, hooks, io.Discard)
		if upErr == nil {
			t.Fatal("expected injected startup confirmation error")
		}
		persisted, _, err := loadInstallation(inst.Root)
		if err != nil {
			t.Fatal(err)
		}
		if stops != 2 || configuredExe != "old.exe" || liveExe != "old.exe" || liveComp != inst.Location.Composition || persisted.Location.Composition != inst.Location.Composition || hasExistingManagedServiceUpgradeJournal(inst.Root) {
			t.Fatalf("R19-1 violated: stops=%d configured=%s live=%s liveComp=%s persistedComp=%s journal=%v err=%v",
				stops, configuredExe, liveExe, liveComp, persisted.Location.Composition, hasExistingManagedServiceUpgradeJournal(inst.Root), upErr)
		}
	})

	t.Run("R19_1_CompensationRetainsJournalWhenTargetCannotStopOrOldNotConfirmed", func(t *testing.T) {
		ctx := context.Background()
		// Subcase A: target stop fails during compensation -> retain journal & do not claim restored.
		instA, idA, _, verified, dc, bundle := seedR16ReceiverFixture(t, t.TempDir())
		configuredA, liveA := "old.exe", "old.exe"
		stateA := svc.Running
		stopCallsA := 0
		hooksA := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				return snapshotFromWinServiceState(true, stateA, configuredA, 1002, liveA), nil
			},
			stop: func(installation) error {
				stopCallsA++
				if stopCallsA == 1 {
					stateA = svc.Stopped
					liveA = ""
					return nil
				}
				return errors.New("target process refused stop")
			},
			upgrade: func(_ installation, exe string) error {
				configuredA = exe
				if stateA == svc.Stopped {
					liveA = exe
					stateA = svc.Running
				}
				if exe == "new.exe" {
					return errors.New("startup confirmation timeout")
				}
				return nil
			},
		}
		if _, _, err := upgradeManagedInstallation(ctx, instA, idA, verified, dc, bundle, "new.exe", false, hooksA, io.Discard); err == nil {
			t.Fatal("expected failure")
		}
		if !hasExistingManagedServiceUpgradeJournal(instA.Root) || liveA != "new.exe" {
			t.Fatalf("R19-1 subcase A violated: journal=%v live=%s", hasExistingManagedServiceUpgradeJournal(instA.Root), liveA)
		}

		// Subcase B: stop returns nil without stopping target, or oldExe stays StartPending/wrong LiveExecutable -> retain journal!
		instB, idB, _, verifiedB, dcB, bundleB := seedR16ReceiverFixture(t, t.TempDir())
		configuredB, liveB := "old.exe", "old.exe"
		stateB := svc.Running
		stopCallsB := 0
		hooksB := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				return snapshotFromWinServiceState(true, stateB, configuredB, 1003, liveB), nil
			},
			stop: func(installation) error {
				stopCallsB++
				if stopCallsB == 1 {
					stateB = svc.Stopped
					liveB = ""
				}
				// Second stop returns nil without actually stopping new.exe!
				return nil
			},
			upgrade: func(_ installation, exe string) error {
				configuredB = exe
				if stateB == svc.Stopped {
					liveB = exe
					stateB = svc.Running
				}
				if exe == "new.exe" {
					return errors.New("startup confirmation failed")
				}
				return nil
			},
		}
		if _, _, err := upgradeManagedInstallation(ctx, instB, idB, verifiedB, dcB, bundleB, "new.exe", false, hooksB, io.Discard); err == nil {
			t.Fatal("expected failure")
		}
		if !hasExistingManagedServiceUpgradeJournal(instB.Root) {
			t.Fatal("R19-1 subcase B violated: deleted journal even though live target never confirmed stopped")
		}
	})

	t.Run("R19_2_StartPendingIsNeverFinalizedAndReconcilesToRunning", func(t *testing.T) {
		ctx := context.Background()
		// Direct state mapping invariants on snapshotFromWinServiceState.
		sp := snapshotFromWinServiceState(true, svc.StartPending, "new.exe", 2001, "new.exe")
		if !sp.WasRunning || !sp.preservesRunningIntent() || !sp.isPending() || sp.isConfirmedRunning() || !sp.needsStop() {
			t.Fatalf("unexpected StartPending snapshot semantics: %+v", sp)
		}
		mismatch := snapshotFromWinServiceState(true, svc.Running, "new.exe", 2002, "old.exe")
		if mismatch.isConfirmedRunningWithExecutable("new.exe") {
			t.Fatalf("live executable mismatch should never confirm target readiness: %+v", mismatch)
		}

		// Subcase A: StartPending in service-upgrade.json resume MUST NOT finalize with 0 OS actions;
		// when hooks.upgrade remains StartPending, journal MUST stay retained!
		inst, id, _, verified, dc, bundle := seedR16ReceiverFixture(t, t.TempDir())
		oldJSON, _ := json.Marshal(inst)
		updated := inst
		updated.Location.Composition = verified.Composition
		updated.Location.Compatibility = dc.CompatibilityDigest()
		if err := saveManagedInstallationConfig(updated, id); err != nil {
			t.Fatal(err)
		}
		j := managedServiceUpgradeJournal{
			Schema: managedServiceUpgradeJournalSchema, Phase: "config_saved",
			TargetComposition: verified.Composition, OldExecutable: "old.exe", NewExecutable: "new.exe",
			ServiceExists: true, WasRunning: true, OldServiceConfig: oldJSON,
		}
		if err := writeManagedServiceUpgradeJournal(inst.Root, j); err != nil {
			t.Fatal(err)
		}
		curState := svc.StartPending
		curExe, curLive := "new.exe", "new.exe"
		actions := 0
		stayPending := true
		hooks := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				return snapshotFromWinServiceState(true, curState, curExe, 2003, curLive), nil
			},
			stop: func(installation) error {
				actions++
				curState = svc.Stopped
				curLive = ""
				return nil
			},
			upgrade: func(_ installation, exe string) error {
				actions++
				curExe = exe
				curLive = exe
				if stayPending {
					curState = svc.StartPending
					return nil
				}
				curState = svc.Running
				return nil
			},
		}
		_, res1, err1 := upgradeManagedInstallation(ctx, updated, id, verified, dc, bundle, "new.exe", false, hooks, io.Discard)
		if err1 == nil || res1.Finalized || !hasExistingManagedServiceUpgradeJournal(inst.Root) {
			t.Fatalf("R19-2 violated: StartPending finalized or dropped journal: res=%+v err=%v journal=%v actions=%d",
				res1, err1, hasExistingManagedServiceUpgradeJournal(inst.Root), actions)
		}
		// Once target actually reaches Running, retry succeeds and removes journal!
		stayPending = false
		curState = svc.StartPending
		actions = 0
		_, res2, err2 := upgradeManagedInstallation(ctx, updated, id, verified, dc, bundle, "new.exe", false, hooks, io.Discard)
		if err2 != nil || !res2.Finalized || curState != svc.Running || actions == 0 || hasExistingManagedServiceUpgradeJournal(inst.Root) {
			t.Fatalf("R19-2 recovery to Running failed: res=%+v err=%v state=%v actions=%d journal=%v",
				res2, err2, curState, actions, hasExistingManagedServiceUpgradeJournal(inst.Root))
		}
	})

	t.Run("R19_SameClass_ActiveStoreProbeStartFailureStopsTargetAndKeepsFlagIfStopFails", func(t *testing.T) {
		ctx := context.Background()
		root := t.TempDir()
		data := filepath.Join(root, "data")
		inst := installation{Root: root, DataDir: data, Name: "r20-probe-stop"}
		stopCalls := 0
		failStop := true
		hooks := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				return snapshotFromWinServiceState(true, svc.StartPending, "new.exe", 3001, "new.exe"), nil
			},
			stop: func(installation) error {
				stopCalls++
				if failStop {
					return errors.New("stop failed during probe start cleanup")
				}
				return nil
			},
			upgrade: func(installation, string) error {
				return errors.New("probe startup confirmation timed out")
			},
		}
		live := newManagedUpgradeLiveClient(inst, inst, remote.Identity{}, "target-comp", "old.exe", true, false, hooks, io.Discard)
		if _, _, err := live.StartProbingService(ctx, "new.exe"); err == nil {
			t.Fatal("expected probe startup failure")
		}
		if stopCalls != 1 || !hasExistingServiceProbingFlag(data) {
			t.Fatalf("R19 same-class violated: stopCalls=%d flagRetained=%v (flag must stay when stop fails)", stopCalls, hasExistingServiceProbingFlag(data))
		}
		// When stop succeeds, probe flag is cleanly removed.
		failStop = false
		if _, _, err := live.StartProbingService(ctx, "new.exe"); err == nil {
			t.Fatal("expected probe startup failure")
		}
		if stopCalls != 2 || hasExistingServiceProbingFlag(data) {
			t.Fatalf("R19 same-class cleanup failed: stopCalls=%d flagExists=%v (expected flag removed after stop)", stopCalls, hasExistingServiceProbingFlag(data))
		}
	})
}

func TestR21_RestoredSourceClosureAfterTakeoverAndDeleteFailure(t *testing.T) {
	t.Run("AutoCompensationLockedJournalDeleteThenTakeoverClosesViaAllRecoveryEntries", func(t *testing.T) {
		ctx := context.Background()
		inst, id, _, verified, dc, bundle := seedR16ReceiverFixture(t, t.TempDir())
		configuredExe, liveExe := "old.exe", "old.exe"
		scmState := svc.Running
		journalPath := managedServiceUpgradeJournalPath(inst.Root)
		var lockedHandle windows.Handle
		journalLocked := false
		unlockJournal := func() {
			if journalLocked {
				_ = windows.CloseHandle(lockedHandle)
				journalLocked = false
			}
		}
		defer unlockJournal()

		hooks := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				var pid uint32
				if scmState != svc.Stopped {
					pid = 4101
				}
				return snapshotFromWinServiceState(true, scmState, configuredExe, pid, liveExe), nil
			},
			stop: func(installation) error {
				scmState = svc.Stopped
				liveExe = ""
				return nil
			},
			upgrade: func(_ installation, exe string) error {
				configuredExe = exe
				if scmState == svc.Stopped {
					liveExe = exe
					scmState = svc.Running
				}
				if exe == "new.exe" {
					return errors.New("injected target confirmation failure")
				}
				// Lock service-upgrade.json right as old.exe finishes restoring so
				// journal deletion fails while durable rolling_back is on disk!
				ptr, err := windows.UTF16PtrFromString(journalPath)
				if err != nil {
					return err
				}
				h, err := windows.CreateFile(ptr, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
				if err != nil {
					return err
				}
				lockedHandle = h
				journalLocked = true
				return nil
			},
		}
		_, _, upErr := upgradeManagedInstallation(ctx, inst, id, verified, dc, bundle, "new.exe", false, hooks, io.Discard)
		if upErr == nil {
			t.Fatal("expected failure")
		}
		if liveExe != "old.exe" || scmState != svc.Running || !hasExistingManagedServiceUpgradeJournal(inst.Root) {
			t.Fatalf("expected restored old.exe with retained journal after locked delete: live=%s state=%v journal=%v",
				liveExe, scmState, hasExistingManagedServiceUpgradeJournal(inst.Root))
		}
		retainedJ, err := readManagedServiceUpgradeJournal(inst.Root)
		if err != nil {
			t.Fatal(err)
		}
		if retainedJ.Phase != managedServiceUpgradePhaseRollingBack && retainedJ.Phase != managedServiceUpgradePhaseRolledBack {
			t.Fatalf("R20-1 violated: retained journal did not record reverse phase, got %q", retainedJ.Phase)
		}
		unlockJournal()

		// Restored healthy old service now legitimately accepts a transfer & activates a live readable store!
		r, tok := openTestRuntimeForCmd(t, inst.DataDir)
		owner := informationcontrol.Authenticate(ctx, tok)
		created, err := r.Product().Create(owner, contract.CreateInput{Content: "R21 restored source takeover note"})
		if err != nil {
			_ = r.Close()
			t.Fatal(err)
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		host := &serviceHost{settings: inst, identity: id, receiver: receiverState{ID: "r21-takeover", Snapshot: strings.Repeat("a", 64), Status: "active"}}
		if err := host.saveReceiver(); err != nil {
			t.Fatal(err)
		}

		// 1. Explicit --rollback closes stale restored journal with 0 OS actions and preserves live data!
		actions := 0
		verifyHooks := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				return snapshotFromWinServiceState(true, svc.Running, "old.exe", 4101, "old.exe"), nil
			},
			stop:      func(installation) error { actions++; return nil },
			upgrade:   func(installation, string) error { actions++; return nil },
			configure: func(installation, string) error { actions++; return nil },
		}
		_, rbRes, rbErr := rollbackManagedInstallation(ctx, inst, id, verified, dc, bundle, verifyHooks, io.Discard)
		if rbErr != nil || !rbRes.Finalized || rbRes.Status != "rolled_back" || actions != 0 || hasExistingManagedServiceUpgradeJournal(inst.Root) {
			t.Fatalf("R20-1 rollback closure after takeover failed: res=%+v err=%v actions=%d journal=%v",
				rbRes, rbErr, actions, hasExistingManagedServiceUpgradeJournal(inst.Root))
		}

		// 2. Explicit --cancel also closes confirmed rolled_back cut with 0 OS actions!
		retainedJ.Phase = managedServiceUpgradePhaseRolledBack
		if err := writeManagedServiceUpgradeJournal(inst.Root, retainedJ); err != nil {
			t.Fatal(err)
		}
		_, caRes, caErr := cancelManagedInstallation(ctx, inst, id, verified, bundle, verifyHooks, io.Discard)
		if caErr != nil || !caRes.Finalized || caRes.Status != "cancelled" || actions != 0 || hasExistingManagedServiceUpgradeJournal(inst.Root) {
			t.Fatalf("R20-1 cancel closure after takeover failed: res=%+v err=%v actions=%d journal=%v",
				caRes, caErr, actions, hasExistingManagedServiceUpgradeJournal(inst.Root))
		}

		// 3. Explicit --upgrade closes confirmed rolled_back cut and routes cleanly out of data-less deadlock into active-store upgrade!
		if err := writeManagedServiceUpgradeJournal(inst.Root, retainedJ); err != nil {
			t.Fatal(err)
		}
		upStopSeen := false
		upHooks := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				return snapshotFromWinServiceState(true, svc.Running, "old.exe", 4101, "old.exe"), nil
			},
			stop: func(installation) error {
				upStopSeen = true
				return errors.New("stop reached active-store upgrade path")
			},
			upgrade: func(installation, string) error { return nil },
		}
		_, _, upErr2 := upgradeManagedInstallation(ctx, inst, id, verified, dc, bundle, "new.exe", false, upHooks, io.Discard)
		if hasExistingManagedServiceUpgradeJournal(inst.Root) {
			t.Fatalf("R20-1 upgrade did not close stale rolled_back journal before proceeding: err=%v", upErr2)
		}
		if !upStopSeen && upErr2 != nil && strings.Contains(upErr2.Error(), "存在未完成的无库切换日志") {
			t.Fatalf("R20-1 upgrade remained deadlocked on stale data-less journal: %v", upErr2)
		}

		// Verify live store note remained 100% readable throughout!
		r2, err := assembly.Open(assembly.Request{DataDir: inst.DataDir, ProductSemantics: assembly.Collaborative, VectorBundleDir: bundle})
		if err != nil {
			t.Fatal(err)
		}
		defer r2.Close()
		owner2 := informationcontrol.Authenticate(ctx, tok)
		if got, err := r2.Product().ReadInformation(owner2, created.Information.ID); err != nil || got.Information.Content != "R21 restored source takeover note" {
			t.Fatalf("live store note damaged during R20-1 journal closure: got=%+v err=%v", got, err)
		}
	})

	t.Run("ExplicitRollbackLockedDeleteThenTakeoverClosesCleanly", func(t *testing.T) {
		ctx := context.Background()
		inst, id, _, verified, dc, bundle := seedR16ReceiverFixture(t, t.TempDir())
		oldJSON, _ := json.Marshal(inst)
		updated := inst
		updated.Location.Composition = verified.Composition
		updated.Location.Compatibility = dc.CompatibilityDigest()
		if err := saveManagedInstallationConfig(updated, id); err != nil {
			t.Fatal(err)
		}
		j := managedServiceUpgradeJournal{
			Schema: managedServiceUpgradeJournalSchema, Phase: managedServiceUpgradePhaseConfigSaved,
			TargetComposition: verified.Composition, OldExecutable: "old.exe", NewExecutable: "new.exe",
			ServiceExists: true, WasRunning: true, OldServiceConfig: oldJSON,
		}
		if err := writeManagedServiceUpgradeJournal(inst.Root, j); err != nil {
			t.Fatal(err)
		}
		journalPath := managedServiceUpgradeJournalPath(inst.Root)
		var lockedHandle windows.Handle
		locked := false
		unlock := func() {
			if locked {
				_ = windows.CloseHandle(lockedHandle)
				locked = false
			}
		}
		defer unlock()
		curState := svc.Stopped
		curExe, curLive := "new.exe", ""
		hooks := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				var pid uint32
				if curState != svc.Stopped {
					pid = 4301
				}
				return snapshotFromWinServiceState(true, curState, curExe, pid, curLive), nil
			},
			stop: func(installation) error { curState = svc.Stopped; curLive = ""; return nil },
			upgrade: func(_ installation, exe string) error {
				curExe, curLive, curState = exe, exe, svc.Running
				// Lock journal right as old.exe completes restart so delete fails!
				ptr, err := windows.UTF16PtrFromString(journalPath)
				if err != nil {
					return err
				}
				h, err := windows.CreateFile(ptr, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
				if err != nil {
					return err
				}
				lockedHandle, locked = h, true
				return nil
			},
		}
		if _, _, err := rollbackManagedInstallation(ctx, updated, id, verified, dc, bundle, hooks, io.Discard); err == nil {
			t.Fatal("expected rollback journal delete failure while locked")
		}
		unlock()
		jAfter, err := readManagedServiceUpgradeJournal(inst.Root)
		if err != nil || (jAfter.Phase != managedServiceUpgradePhaseRollingBack && jAfter.Phase != managedServiceUpgradePhaseRolledBack) {
			t.Fatalf("expected reverse durable phase after explicit rollback delete failure: j=%+v err=%v", jAfter, err)
		}
		// Simulate live takeover & verify zero-action closure.
		r, _ := openTestRuntimeForCmd(t, inst.DataDir)
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		actions := 0
		closeHooks := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				return snapshotFromWinServiceState(true, svc.Running, "old.exe", 4301, "old.exe"), nil
			},
			stop:    func(installation) error { actions++; return nil },
			upgrade: func(installation, string) error { actions++; return nil },
		}
		_, res, err := rollbackManagedInstallation(ctx, inst, id, verified, dc, bundle, closeHooks, io.Discard)
		if err != nil || !res.Finalized || actions != 0 || hasExistingManagedServiceUpgradeJournal(inst.Root) {
			t.Fatalf("explicit rollback post-takeover closure failed: res=%+v err=%v actions=%d journal=%v",
				res, err, actions, hasExistingManagedServiceUpgradeJournal(inst.Root))
		}
	})

	t.Run("ForwardJournalWithOldExeAndActiveStoreRemainsStrictlyBlocked", func(t *testing.T) {
		ctx := context.Background()
		inst, id, _, verified, dc, bundle := seedR16ReceiverFixture(t, t.TempDir())
		oldJSON, _ := json.Marshal(inst)
		r, _ := openTestRuntimeForCmd(t, inst.DataDir)
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		// Both: (1) mutated forward config_saved with old.exe, and (2) switching where
		// the originally-running service was already stopped (not untouched!) MUST remain
		// strictly blocked over an active store.
		cases := []struct {
			name  string
			phase string
			state svc.State
			live  string
		}{
			{"ConfigSavedRunningOld", managedServiceUpgradePhaseConfigSaved, svc.Running, "old.exe"},
			{"SwitchingAlreadyStopped", managedServiceUpgradePhaseSwitching, svc.Stopped, ""},
		}
		for _, tc := range cases {
			j := managedServiceUpgradeJournal{
				Schema: managedServiceUpgradeJournalSchema, Phase: tc.phase,
				TargetComposition: verified.Composition, OldExecutable: "old.exe", NewExecutable: "new.exe",
				ServiceExists: true, WasRunning: true, OldServiceConfig: oldJSON,
			}
			if err := writeManagedServiceUpgradeJournal(inst.Root, j); err != nil {
				t.Fatal(err)
			}
			actions := 0
			hooks := managedOSHooks{
				inspect: func(installation) (managedServiceSnapshot, error) {
					var pid uint32
					if tc.state != svc.Stopped {
						pid = 4201
					}
					return snapshotFromWinServiceState(true, tc.state, "old.exe", pid, tc.live), nil
				},
				stop:    func(installation) error { actions++; return nil },
				upgrade: func(installation, string) error { actions++; return nil },
			}
			if _, _, err := rollbackManagedInstallation(ctx, inst, id, verified, dc, bundle, hooks, io.Discard); err == nil {
				t.Fatalf("case %s must NOT be erased over active store", tc.name)
			}
			if _, _, err := cancelManagedInstallation(ctx, inst, id, verified, bundle, hooks, io.Discard); err == nil {
				t.Fatalf("case %s cancel must NOT bypass active store guard", tc.name)
			}
			if _, _, err := upgradeManagedInstallation(ctx, inst, id, verified, dc, bundle, "new.exe", false, hooks, io.Discard); err == nil {
				t.Fatalf("case %s upgrade must NOT discard unfinished forward obligation over active store", tc.name)
			}
			if actions != 0 || !hasExistingManagedServiceUpgradeJournal(inst.Root) {
				t.Fatalf("case %s guard disrupted service or dropped journal: actions=%d journal=%v",
					tc.name, actions, hasExistingManagedServiceUpgradeJournal(inst.Root))
			}
		}
	})
}

func TestR22_EarlyStopFailureAndCompletedThenStoppedClosure(t *testing.T) {
	t.Run("R21_1_FirstStopFailureLockedDeleteThenTakeoverClosesCleanly", func(t *testing.T) {
		ctx := context.Background()
		inst, id, _, verified, dc, bundle := seedR16ReceiverFixture(t, t.TempDir())
		journalPath := managedServiceUpgradeJournalPath(inst.Root)
		var lockedHandle windows.Handle
		locked := false
		unlock := func() {
			if locked {
				_ = windows.CloseHandle(lockedHandle)
				locked = false
			}
		}
		defer unlock()

		hooks := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				return snapshotFromWinServiceState(true, svc.Running, "old.exe", 5101, "old.exe"), nil
			},
			stop: func(installation) error {
				// Lock naturally-created service-upgrade.json right as first stop fails!
				ptr, err := windows.UTF16PtrFromString(journalPath)
				if err != nil {
					return err
				}
				h, err := windows.CreateFile(ptr, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
				if err != nil {
					return err
				}
				lockedHandle, locked = h, true
				return errors.New("injected stop denied; source remains running")
			},
			upgrade: func(installation, string) error { return nil },
		}
		_, _, firstErr := upgradeManagedInstallation(ctx, inst, id, verified, dc, bundle, "new.exe", false, hooks, io.Discard)
		unlock()
		if firstErr == nil {
			t.Fatal("expected first stop failure")
		}
		if !hasExistingManagedServiceUpgradeJournal(inst.Root) {
			t.Fatal("expected journal to remain while locked")
		}
		jRetained, err := readManagedServiceUpgradeJournal(inst.Root)
		if err != nil || jRetained.Phase != managedServiceUpgradePhaseSwitching {
			t.Fatalf("expected switching phase retained while locked: j=%+v err=%v", jRetained, err)
		}

		// Untouched source service legally activates a live readable store.
		r, tok := openTestRuntimeForCmd(t, inst.DataDir)
		owner := informationcontrol.Authenticate(ctx, tok)
		created, err := r.Product().Create(owner, contract.CreateInput{Content: "R22 early stop failure takeover note"})
		if err != nil {
			_ = r.Close()
			t.Fatal(err)
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		host := &serviceHost{settings: inst, identity: id, receiver: receiverState{ID: "r22-takeover", Snapshot: strings.Repeat("b", 64), Status: "active"}}
		if err := host.saveReceiver(); err != nil {
			t.Fatal(err)
		}

		// 1. --rollback & --cancel both close with 0 OS actions and preserve data!
		actions := 0
		verifyHooks := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				return snapshotFromWinServiceState(true, svc.Running, "old.exe", 5101, "old.exe"), nil
			},
			stop:      func(installation) error { actions++; return nil },
			upgrade:   func(installation, string) error { actions++; return nil },
			configure: func(installation, string) error { actions++; return nil },
		}
		_, rbRes, rbErr := rollbackManagedInstallation(ctx, inst, id, verified, dc, bundle, verifyHooks, io.Discard)
		if rbErr != nil || !rbRes.Finalized || actions != 0 || hasExistingManagedServiceUpgradeJournal(inst.Root) {
			t.Fatalf("R21-1 rollback closure failed: res=%+v err=%v actions=%d journal=%v", rbRes, rbErr, actions, hasExistingManagedServiceUpgradeJournal(inst.Root))
		}
		if err := writeManagedServiceUpgradeJournal(inst.Root, jRetained); err != nil {
			t.Fatal(err)
		}
		_, caRes, caErr := cancelManagedInstallation(ctx, inst, id, verified, bundle, verifyHooks, io.Discard)
		if caErr != nil || !caRes.Finalized || actions != 0 || hasExistingManagedServiceUpgradeJournal(inst.Root) {
			t.Fatalf("R21-1 cancel closure failed: res=%+v err=%v actions=%d journal=%v", caRes, caErr, actions, hasExistingManagedServiceUpgradeJournal(inst.Root))
		}
		// 2. --upgrade closes untouched switching journal and proceeds cleanly into active-store upgrade!
		if err := writeManagedServiceUpgradeJournal(inst.Root, jRetained); err != nil {
			t.Fatal(err)
		}
		activeUpgradeReached := false
		upHooks := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				return snapshotFromWinServiceState(true, svc.Running, "old.exe", 5101, "old.exe"), nil
			},
			stop: func(installation) error {
				activeUpgradeReached = true
				return errors.New("stop reached active-store upgrade")
			},
			upgrade: func(installation, string) error { return nil },
		}
		_, _, upErr := upgradeManagedInstallation(ctx, inst, id, verified, dc, bundle, "new.exe", false, upHooks, io.Discard)
		if hasExistingManagedServiceUpgradeJournal(inst.Root) || !activeUpgradeReached {
			t.Fatalf("R21-1 upgrade did not close untouched switching journal and proceed: journal=%v reached=%v err=%v",
				hasExistingManagedServiceUpgradeJournal(inst.Root), activeUpgradeReached, upErr)
		}
		r2, err := assembly.Open(assembly.Request{DataDir: inst.DataDir, ProductSemantics: assembly.Collaborative, VectorBundleDir: bundle})
		if err != nil {
			t.Fatal(err)
		}
		defer r2.Close()
		if got, err := r2.Product().ReadInformation(informationcontrol.Authenticate(ctx, tok), created.Information.ID); err != nil || got.Information.Content != "R22 early stop failure takeover note" {
			t.Fatalf("R21-1 takeover data damaged: got=%+v err=%v", got, err)
		}
	})

	t.Run("R21_2_CompletedRollbackAndSwitchedCloseCleanlyAfterLaterUserStop", func(t *testing.T) {
		ctx := context.Background()
		// Subcase A: rolled_back (WasRunning=true) + live store + user later stopped service!
		inst, id, _, verified, dc, bundle := seedR16ReceiverFixture(t, t.TempDir())
		oldJSON, _ := json.Marshal(inst)
		r, _ := openTestRuntimeForCmd(t, inst.DataDir)
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		j := managedServiceUpgradeJournal{
			Schema: managedServiceUpgradeJournalSchema, Phase: managedServiceUpgradePhaseRolledBack,
			TargetComposition: verified.Composition, OldExecutable: "old.exe", NewExecutable: "new.exe",
			ServiceExists: true, WasRunning: true, OldServiceConfig: oldJSON,
		}
		if err := writeManagedServiceUpgradeJournal(inst.Root, j); err != nil {
			t.Fatal(err)
		}
		actions := 0
		stoppedOldHooks := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				return snapshotFromWinServiceState(true, svc.Stopped, "old.exe", 0, ""), nil
			},
			stop:      func(installation) error { actions++; return nil },
			upgrade:   func(installation, string) error { actions++; return nil },
			configure: func(installation, string) error { actions++; return nil },
		}
		_, rbRes, rbErr := rollbackManagedInstallation(ctx, inst, id, verified, dc, bundle, stoppedOldHooks, io.Discard)
		if rbErr != nil || !rbRes.Finalized || actions != 0 || hasExistingManagedServiceUpgradeJournal(inst.Root) {
			t.Fatalf("R21-2 rolled_back + later stopped rollback failed: res=%+v err=%v actions=%d journal=%v",
				rbRes, rbErr, actions, hasExistingManagedServiceUpgradeJournal(inst.Root))
		}
		// Subcase B: empty store + rolled_back + later user stop -> --upgrade preserves current stopped state (configure only, 0 starts)!
		instB, idB, _, verifiedB, dcB, bundleB := seedR16ReceiverFixture(t, t.TempDir())
		oldJSONB, _ := json.Marshal(instB)
		jB := managedServiceUpgradeJournal{
			Schema: managedServiceUpgradeJournalSchema, Phase: managedServiceUpgradePhaseRolledBack,
			TargetComposition: verifiedB.Composition, OldExecutable: "old.exe", NewExecutable: "new.exe",
			ServiceExists: true, WasRunning: true, OldServiceConfig: oldJSONB,
		}
		if err := writeManagedServiceUpgradeJournal(instB.Root, jB); err != nil {
			t.Fatal(err)
		}
		startsB, configuresB := 0, 0
		curExeB := "old.exe"
		hooksB := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				return snapshotFromWinServiceState(true, svc.Stopped, curExeB, 0, ""), nil
			},
			stop:      func(installation) error { return nil },
			upgrade:   func(_ installation, exe string) error { startsB++; curExeB = exe; return nil },
			configure: func(_ installation, exe string) error { configuresB++; curExeB = exe; return nil },
		}
		_, upResB, upErrB := upgradeManagedInstallation(ctx, instB, idB, verifiedB, dcB, bundleB, "new.exe", false, hooksB, io.Discard)
		if upErrB != nil || !upResB.Finalized || startsB != 0 || configuresB != 1 || hasExistingManagedServiceUpgradeJournal(instB.Root) {
			t.Fatalf("R21-2 rolled_back + later stopped upgrade did not preserve stopped state: res=%+v err=%v starts=%d configures=%d",
				upResB, upErrB, startsB, configuresB)
		}

		// Subcase C (symmetric forward): switched (WasRunning=true) + user later stopped target service -> --upgrade closes with 0 actions!
		instC, idC, _, verifiedC, dcC, bundleC := seedR16ReceiverFixture(t, t.TempDir())
		oldJSONC, _ := json.Marshal(instC)
		updatedC := instC
		updatedC.Location.Composition = verifiedC.Composition
		updatedC.Location.Compatibility = dcC.CompatibilityDigest()
		if err := saveManagedInstallationConfig(updatedC, idC); err != nil {
			t.Fatal(err)
		}
		jC := managedServiceUpgradeJournal{
			Schema: managedServiceUpgradeJournalSchema, Phase: managedServiceUpgradePhaseSwitched,
			TargetComposition: verifiedC.Composition, OldExecutable: "old.exe", NewExecutable: "new.exe",
			ServiceExists: true, WasRunning: true, OldServiceConfig: oldJSONC,
		}
		if err := writeManagedServiceUpgradeJournal(instC.Root, jC); err != nil {
			t.Fatal(err)
		}
		actionsC := 0
		hooksC := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				return snapshotFromWinServiceState(true, svc.Stopped, "new.exe", 0, ""), nil
			},
			stop:      func(installation) error { actionsC++; return nil },
			upgrade:   func(installation, string) error { actionsC++; return nil },
			configure: func(installation, string) error { actionsC++; return nil },
		}
		_, upResC, upErrC := upgradeManagedInstallation(ctx, updatedC, idC, verifiedC, dcC, bundleC, "new.exe", false, hooksC, io.Discard)
		if upErrC != nil || !upResC.Finalized || actionsC != 0 || hasExistingManagedServiceUpgradeJournal(instC.Root) {
			t.Fatalf("R21-2 forward switched + later stopped closure failed: res=%+v err=%v actions=%d journal=%v",
				upResC, upErrC, actionsC, hasExistingManagedServiceUpgradeJournal(instC.Root))
		}
	})
}

func TestR23_TargetAcceptedWorkPreservesIdentityAndResumesForward(t *testing.T) {
	t.Run("R22_1_TargetAcceptedTransferBeforeConfirmationFailurePreservesTargetAndFinalizesOnRetry", func(t *testing.T) {
		ctx := context.Background()
		inst, id, _, verified, dc, bundle := seedR16ReceiverFixture(t, t.TempDir())
		currentExe := "old.exe"
		scmState := svc.Running
		stops, starts := 0, 0
		hooks := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				var pid uint32
				live := ""
				if scmState != svc.Stopped {
					pid = 6101
					live = currentExe
				}
				return snapshotFromWinServiceState(true, scmState, currentExe, pid, live), nil
			},
			stop: func(installation) error {
				stops++
				scmState = svc.Stopped
				return nil
			},
			upgrade: func(cfg installation, exe string) error {
				starts++
				currentExe = exe
				scmState = svc.Running
				if exe == "new.exe" {
					// Simulate target accepting & persisting a ready handoff transfer before
					// SCM startup confirmation query returns an error!
					h := &serviceHost{settings: cfg, identity: id, receiver: receiverState{ID: "r23-ready-transfer", Snapshot: strings.Repeat("c", 64), Status: "ready"}}
					if err := h.saveReceiver(); err != nil {
						return err
					}
					return errors.New("injected SCM startup confirmation query failure after receiver ready")
				}
				return nil
			},
		}
		_, _, upErr := upgradeManagedInstallation(ctx, inst, id, verified, dc, bundle, "new.exe", false, hooks, io.Discard)
		if upErr == nil {
			t.Fatal("expected injected confirmation failure")
		}
		persisted, persistedID, err := loadInstallation(inst.Root)
		if err != nil {
			t.Fatal(err)
		}
		if persisted.Location.Composition != verified.Composition || currentExe != "new.exe" || scmState != svc.Running || stops != 1 || starts != 1 {
			t.Fatalf("R22-1 violated: target identity/process reverted or disrupted after accepted transfer: comp=%s want=%s exe=%s state=%v stops=%d starts=%d",
				persisted.Location.Composition, verified.Composition, currentExe, scmState, stops, starts)
		}
		if !hasExistingManagedServiceUpgradeJournal(inst.Root) {
			t.Fatal("R22-1 violated: service-upgrade.json missing after target-preserved confirmation failure")
		}
		// Rollback MUST refuse while ready transfer exists, with 0 stops!
		if _, _, rbErr := rollbackManagedInstallation(ctx, persisted, persistedID, verified, dc, bundle, hooks, io.Discard); rbErr == nil || stops != 1 {
			t.Fatalf("R22-1 violated: rollback did not fail closed with 0 stops: rbErr=%v stops=%d", rbErr, stops)
		}
		// Retry --upgrade reconciles forward with 0 additional stops/starts and closes journal!
		resCfg, res, retryErr := upgradeManagedInstallation(ctx, persisted, persistedID, verified, dc, bundle, "new.exe", false, hooks, io.Discard)
		if retryErr != nil || !res.Finalized || resCfg.Location.Composition != verified.Composition || stops != 1 || starts != 1 || hasExistingManagedServiceUpgradeJournal(inst.Root) {
			t.Fatalf("R22-1 retry reconciliation failed: err=%v res=%+v comp=%s stops=%d starts=%d journal=%v",
				retryErr, res, resCfg.Location.Composition, stops, starts, hasExistingManagedServiceUpgradeJournal(inst.Root))
		}
	})

	t.Run("R22_1_TargetStoppedAfterAcceptingWorkResumesForwardWithoutDeadlock", func(t *testing.T) {
		ctx := context.Background()
		for _, mode := range []string{"ready_transfer", "active_store"} {
			t.Run(mode, func(t *testing.T) {
				inst, id, _, verified, dc, bundle := seedR16ReceiverFixture(t, t.TempDir())
				oldJSON, _ := json.Marshal(inst)
				updated := inst
				updated.Location.Composition = verified.Composition
				updated.Location.Compatibility = dc.CompatibilityDigest()
				if err := saveManagedInstallationConfig(updated, id); err != nil {
					t.Fatal(err)
				}
				j := managedServiceUpgradeJournal{
					Schema: managedServiceUpgradeJournalSchema, Phase: managedServiceUpgradePhaseConfigSaved,
					TargetComposition: verified.Composition, OldExecutable: "old.exe", NewExecutable: "new.exe",
					ServiceExists: true, WasRunning: true, OldServiceConfig: oldJSON,
				}
				if err := writeManagedServiceUpgradeJournal(inst.Root, j); err != nil {
					t.Fatal(err)
				}
				if mode == "ready_transfer" {
					h := &serviceHost{settings: updated, identity: id, receiver: receiverState{ID: "r23-stopped-ready", Snapshot: strings.Repeat("d", 64), Status: "ready"}}
					if err := h.saveReceiver(); err != nil {
						t.Fatal(err)
					}
				} else {
					r, _ := openTestRuntimeForCmd(t, updated.DataDir)
					if err := r.Close(); err != nil {
						t.Fatal(err)
					}
				}
				curExe, curState := "new.exe", svc.Stopped
				starts := 0
				hooks := managedOSHooks{
					inspect: func(installation) (managedServiceSnapshot, error) {
						var pid uint32
						live := ""
						if curState != svc.Stopped {
							pid = 6201
							live = curExe
						}
						return snapshotFromWinServiceState(true, curState, curExe, pid, live), nil
					},
					stop: func(installation) error { curState = svc.Stopped; return nil },
					upgrade: func(_ installation, exe string) error {
						starts++
						curExe = exe
						curState = svc.Running
						return nil
					},
				}
				resCfg, res, err := upgradeManagedInstallation(ctx, updated, id, verified, dc, bundle, "new.exe", false, hooks, io.Discard)
				if err != nil || !res.Finalized || resCfg.Location.Composition != verified.Composition || curExe != "new.exe" || curState != svc.Running || starts != 1 || hasExistingManagedServiceUpgradeJournal(inst.Root) {
					t.Fatalf("R22-1 stopped target forward resume (%s) failed: err=%v res=%+v exe=%s state=%v starts=%d journal=%v",
						mode, err, res, curExe, curState, starts, hasExistingManagedServiceUpgradeJournal(inst.Root))
				}
			})
		}
	})

	t.Run("R22_1_PostStopTOCTOUTransferArrivingDuringCompensationStopRestartsTarget", func(t *testing.T) {
		ctx := context.Background()
		inst, id, _, verified, dc, bundle := seedR16ReceiverFixture(t, t.TempDir())
		curExe, curState := "old.exe", svc.Running
		stopCount, startCount := 0, 0
		var targetCfg installation
		hooks := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				var pid uint32
				live := ""
				if curState != svc.Stopped {
					pid = 6301
					live = curExe
				}
				return snapshotFromWinServiceState(true, curState, curExe, pid, live), nil
			},
			stop: func(installation) error {
				stopCount++
				if stopCount == 2 {
					// Simulate transfer arriving right before compensation stop finishes!
					h := &serviceHost{settings: targetCfg, identity: id, receiver: receiverState{ID: "r23-toctou-ready", Snapshot: strings.Repeat("e", 64), Status: "ready"}}
					if err := h.saveReceiver(); err != nil {
						return err
					}
				}
				curState = svc.Stopped
				return nil
			},
			upgrade: func(cfg installation, exe string) error {
				startCount++
				curExe = exe
				curState = svc.Running
				if exe == "new.exe" && startCount == 1 {
					targetCfg = cfg
					return errors.New("injected first target startup confirmation error")
				}
				return nil
			},
		}
		_, _, upErr := upgradeManagedInstallation(ctx, inst, id, verified, dc, bundle, "new.exe", false, hooks, io.Discard)
		if upErr == nil {
			t.Fatal("expected first failure")
		}
		persisted, persistedID, err := loadInstallation(inst.Root)
		if err != nil {
			t.Fatal(err)
		}
		if persisted.Location.Composition != verified.Composition || curExe != "new.exe" || curState != svc.Running || !hasExistingManagedServiceUpgradeJournal(inst.Root) {
			t.Fatalf("R22-1 post-stop TOCTOU violated: comp=%s exe=%s state=%v journal=%v err=%v",
				persisted.Location.Composition, curExe, curState, hasExistingManagedServiceUpgradeJournal(inst.Root), upErr)
		}
		// Retry closes journal cleanly!
		_, res, retryErr := upgradeManagedInstallation(ctx, persisted, persistedID, verified, dc, bundle, "new.exe", false, hooks, io.Discard)
		if retryErr != nil || !res.Finalized || hasExistingManagedServiceUpgradeJournal(inst.Root) {
			t.Fatalf("R22-1 post-stop TOCTOU retry failed: err=%v res=%+v journal=%v", retryErr, res, hasExistingManagedServiceUpgradeJournal(inst.Root))
		}
	})
}

func TestR24_FreshPublicUpgradeChildHelper(t *testing.T) {
	if os.Getenv("OWNWARD_TEST_R24_CHILD") != "1" {
		return
	}
	ctx := context.Background()
	root := os.Getenv("OWNWARD_TEST_R24_ROOT")
	sourceFile := os.Getenv("OWNWARD_TEST_R24_SOURCE")
	bundle := os.Getenv("OWNWARD_TEST_R24_BUNDLE")
	scmExe := os.Getenv("OWNWARD_TEST_R24_SCM_EXE")
	scmRunning := os.Getenv("OWNWARD_TEST_R24_SCM_RUNNING") == "1"

	inst, _, err := loadInstallation(root)
	if err != nil {
		t.Fatalf("loadInstallation: %v", err)
	}
	actions := 0
	hooks := managedOSHooks{
		inspect: func(installation) (managedServiceSnapshot, error) {
			if scmRunning {
				return snapshotFromWinServiceState(true, svc.Running, scmExe, 7401, scmExe), nil
			}
			return snapshotFromWinServiceState(true, svc.Stopped, scmExe, 0, ""), nil
		},
		stop: func(installation) error { actions++; return errors.New("unexpected stop during zero-action closure") },
		upgrade: func(installation, string) error {
			actions++
			return errors.New("unexpected upgrade during zero-action closure")
		},
		configure: func(installation, string) error {
			actions++
			return errors.New("unexpected configure during zero-action closure")
		},
		install: func(installation) error {
			actions++
			return errors.New("unexpected install during zero-action closure")
		},
	}
	oldHooks, oldBundle := defaultManagedOSHooksFunc, serviceInstallVectorBundleFunc
	defaultManagedOSHooksFunc = func() managedOSHooks { return hooks }
	serviceInstallVectorBundleFunc = func() (string, error) { return bundle, nil }
	t.Cleanup(func() {
		defaultManagedOSHooksFunc = oldHooks
		serviceInstallVectorBundleFunc = oldBundle
	})

	var out bytes.Buffer
	args := []string{
		"service-install", "--data-dir", inst.Root,
		"--endpoint", inst.Location.Endpoint, "--listen", inst.Listen,
		"--name", inst.Name, "--receive-from", sourceFile, "--upgrade",
	}
	if err := runAccessCommand(ctx, args, &out, io.Discard); err != nil {
		t.Fatalf("fresh subprocess public service-install --upgrade failed: %v", err)
	}
	var resp map[string]any
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v (%s)", err, out.String())
	}
	if resp["status"] != "upgraded" || actions != 0 || hasExistingManagedServiceUpgradeJournal(inst.Root) {
		t.Fatalf("fresh subprocess closure mismatch: status=%v actions=%d journal=%v",
			resp["status"], actions, hasExistingManagedServiceUpgradeJournal(inst.Root))
	}
}

func TestR24_AdoptedExecutablePersistedBeforeExternalActionsAndClosesCrossProcess(t *testing.T) {
	t.Run("ResumeCommittedTarget_Upgrade_PersistsPathBBeforeActionAndClosesCrossProcess", func(t *testing.T) {
		ctx := context.Background()
		inst, id, src, verified, dc, bundle := seedR16ReceiverFixture(t, t.TempDir())
		sourceFile := filepath.Join(t.TempDir(), "source.json")
		if err := writePublic(sourceFile, src.Location); err != nil {
			t.Fatal(err)
		}
		oldJSON, err := json.Marshal(inst)
		if err != nil {
			t.Fatal(err)
		}
		updated := inst
		updated.Location.Composition = verified.Composition
		updated.Location.Compatibility = dc.CompatibilityDigest()
		if err := saveManagedInstallationConfig(updated, id); err != nil {
			t.Fatal(err)
		}
		// Seed a real active store with a note and a revoked principal so data + revocation continuity are verified end-to-end.
		r, ownerTok := openTestRuntimeForCmd(t, updated.DataDir)
		ownerCtx := informationcontrol.Authenticate(ctx, ownerTok)
		note, err := r.Product().Create(ownerCtx, contract.CreateInput{Content: "R24_PATH_B_CONTINUITY_NOTE"})
		if err != nil {
			t.Fatal(err)
		}
		member, memberTok, err := r.UserControl().Enroll(ownerCtx, "r24-revoked-user")
		if err != nil {
			t.Fatal(err)
		}
		if err := r.UserControl().SetPermissions(ownerCtx, member.ID, []contract.Permission{contract.ReadPermission}); err != nil {
			t.Fatal(err)
		}
		if err := r.UserControl().SetPermissions(ownerCtx, member.ID, nil); err != nil {
			t.Fatal(err)
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}

		pathA := filepath.Join(t.TempDir(), "release-A", "ownward.exe")
		pathB, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		j := managedServiceUpgradeJournal{
			Schema:            managedServiceUpgradeJournalSchema,
			Phase:             managedServiceUpgradePhaseConfigSaved,
			TargetComposition: verified.Composition,
			OldExecutable:     filepath.Join(t.TempDir(), "legacy", "ownward.exe"),
			NewExecutable:     pathA,
			ServiceExists:     true,
			WasRunning:        true,
			OldServiceConfig:  oldJSON,
		}
		if err := writeManagedServiceUpgradeJournal(inst.Root, j); err != nil {
			t.Fatal(err)
		}

		curExe, curState := pathA, svc.Stopped
		journalAtUpgrade := ""
		starts := 0
		inspects := 0
		hooks := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				inspects++
				// Fail post-upgrade inspect once to simulate interruption after B started (before journal removal).
				if inspects == 2 {
					return managedServiceSnapshot{}, errors.New("injected post-start readiness inspect interruption")
				}
				var pid uint32
				live := ""
				if curState != svc.Stopped {
					pid = 7401
					live = curExe
				}
				return snapshotFromWinServiceState(true, curState, curExe, pid, live), nil
			},
			stop: func(installation) error { curState = svc.Stopped; return nil },
			upgrade: func(_ installation, exe string) error {
				starts++
				// R23-1 invariant: durable journal MUST already hold adopted pathB BEFORE external SCM action runs!
				persistedJ, rErr := readManagedServiceUpgradeJournal(inst.Root)
				if rErr != nil {
					return rErr
				}
				journalAtUpgrade = persistedJ.NewExecutable
				curExe = exe
				curState = svc.Running
				return nil
			},
		}
		if _, _, err := upgradeManagedInstallation(ctx, updated, id, verified, dc, bundle, pathB, false, hooks, io.Discard); err == nil {
			t.Fatal("expected injected post-start inspect interruption")
		}
		if starts != 1 || !sameExecutablePath(curExe, pathB) || !sameExecutablePath(journalAtUpgrade, pathB) {
			t.Fatalf("R23-1 violated: starts=%d curExe=%q journalAtUpgrade=%q want=%q", starts, curExe, journalAtUpgrade, pathB)
		}
		afterJ, err := readManagedServiceUpgradeJournal(inst.Root)
		if err != nil {
			t.Fatalf("read journal after interruption: %v", err)
		}
		if !sameExecutablePath(afterJ.NewExecutable, pathB) || afterJ.Phase != managedServiceUpgradePhaseConfigSaved {
			t.Fatalf("R23-1 journal diverged: phase=%q newExe=%q want=%q", afterJ.Phase, afterJ.NewExecutable, pathB)
		}

		// Verify strict identity check is NOT relaxed: switched/A with SCM=B MUST still be rejected!
		mismatched := afterJ
		mismatched.Phase = managedServiceUpgradePhaseSwitched
		mismatched.NewExecutable = pathA
		if managedServiceSwitchAlreadyApplied(updated, mismatched, snapshotFromWinServiceState(true, svc.Running, pathB, 7401, pathB)) {
			t.Fatal("strict executable identity check was improperly relaxed for mismatched switched/A vs SCM=B")
		}

		// Fresh child subprocess running from pathB closes config_saved/B + Running/B via public CLI with 0 OS actions!
		runChild := func(scmRunning string) {
			cmd := exec.Command(pathB, "-test.run=^TestR24_FreshPublicUpgradeChildHelper$")
			cmd.Env = append(os.Environ(),
				"OWNWARD_TEST_R24_CHILD=1",
				"OWNWARD_TEST_R24_ROOT="+inst.Root,
				"OWNWARD_TEST_R24_SOURCE="+sourceFile,
				"OWNWARD_TEST_R24_BUNDLE="+bundle,
				"OWNWARD_TEST_R24_SCM_EXE="+pathB,
				"OWNWARD_TEST_R24_SCM_RUNNING="+scmRunning,
			)
			if out, cErr := cmd.CombinedOutput(); cErr != nil {
				t.Fatalf("fresh child public retry (running=%s) failed: %v\n%s", scmRunning, cErr, string(out))
			}
		}
		runChild("1")

		// Also verify switched/B + later user stop closes cleanly in a fresh child subprocess with 0 OS actions!
		switchedJ := afterJ
		switchedJ.Phase = managedServiceUpgradePhaseSwitched
		if err := writeManagedServiceUpgradeJournal(inst.Root, switchedJ); err != nil {
			t.Fatal(err)
		}
		runChild("0")

		// Re-open live store and confirm note and principal revocation remain intact.
		r2, err := assembly.Open(assembly.Request{DataDir: updated.DataDir, ProductSemantics: assembly.Collaborative, VectorBundleDir: bundle})
		if err != nil {
			t.Fatalf("re-open live store after R24 closure: %v", err)
		}
		defer r2.Close()
		got, err := r2.Product().ReadInformation(ownerCtx, note.Information.ID)
		if err != nil || got.Information.Content != "R24_PATH_B_CONTINUITY_NOTE" {
			t.Fatalf("note continuity lost after R24 closure: err=%v content=%q", err, got.Information.Content)
		}
		if _, err := r2.Product().ReadInformation(informationcontrol.Authenticate(ctx, memberTok), note.Information.ID); err == nil {
			t.Fatal("revoked principal unexpectedly regained read access after R24 closure")
		}
	})

	t.Run("ResumeCommittedTarget_Install_FreshAndPartialPathChange", func(t *testing.T) {
		ctx := context.Background()
		for _, tc := range []struct {
			name           string
			partialExists  bool
			expectInstalls int
			expectUpgrades int
		}{
			{name: "MissingServiceUsesInstall", partialExists: false, expectInstalls: 1, expectUpgrades: 0},
			{name: "PartialInstallAtPathAUsesUpgradeToPathB", partialExists: true, expectInstalls: 0, expectUpgrades: 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				inst, id, _, verified, dc, bundle := seedR16ReceiverFixture(t, t.TempDir())
				oldJSON, _ := json.Marshal(inst)
				updated := inst
				updated.Location.Composition = verified.Composition
				updated.Location.Compatibility = dc.CompatibilityDigest()
				if err := saveManagedInstallationConfig(updated, id); err != nil {
					t.Fatal(err)
				}
				h := &serviceHost{settings: updated, identity: id, receiver: receiverState{ID: "r24-install-" + tc.name, Snapshot: strings.Repeat("a", 64), Status: "ready"}}
				if err := h.saveReceiver(); err != nil {
					t.Fatal(err)
				}
				pathA := filepath.Join(t.TempDir(), "locA", "ownward.exe")
				pathB := filepath.Join(t.TempDir(), "locB", "ownward.exe")
				j := managedServiceUpgradeJournal{
					Schema:            managedServiceUpgradeJournalSchema,
					Phase:             managedServiceUpgradePhaseConfigSaved,
					TargetComposition: verified.Composition,
					OldExecutable:     "",
					NewExecutable:     pathA,
					ServiceExists:     false,
					WasRunning:        false,
					OldServiceConfig:  oldJSON,
				}
				if err := writeManagedServiceUpgradeJournal(inst.Root, j); err != nil {
					t.Fatal(err)
				}
				exists := tc.partialExists
				curExe := ""
				if tc.partialExists {
					curExe = pathA
				}
				curState := svc.Stopped
				installs, upgrades := 0, 0
				journalBeforeAction := ""
				hooks := managedOSHooks{
					inspect: func(installation) (managedServiceSnapshot, error) {
						var pid uint32
						live := ""
						if curState != svc.Stopped {
							pid = 7410
							live = curExe
						}
						return snapshotFromWinServiceState(exists, curState, curExe, pid, live), nil
					},
					stop: func(installation) error { curState = svc.Stopped; return nil },
					install: func(installation) error {
						installs++
						pj, rErr := readManagedServiceUpgradeJournal(inst.Root)
						if rErr != nil {
							return rErr
						}
						journalBeforeAction = pj.NewExecutable
						exists = true
						curExe = pathB
						curState = svc.Running
						return nil
					},
					upgrade: func(_ installation, exe string) error {
						upgrades++
						pj, rErr := readManagedServiceUpgradeJournal(inst.Root)
						if rErr != nil {
							return rErr
						}
						journalBeforeAction = pj.NewExecutable
						exists = true
						curExe = exe
						curState = svc.Running
						return nil
					},
				}
				_, res, err := upgradeManagedInstallation(ctx, updated, id, verified, dc, bundle, pathB, false, hooks, io.Discard)
				if err != nil || !res.Finalized || installs != tc.expectInstalls || upgrades != tc.expectUpgrades ||
					!sameExecutablePath(journalBeforeAction, pathB) || !sameExecutablePath(curExe, pathB) ||
					hasExistingManagedServiceUpgradeJournal(inst.Root) {
					t.Fatalf("%s failed: err=%v res=%+v installs=%d upgrades=%d journalBefore=%q curExe=%q journal=%v",
						tc.name, err, res, installs, upgrades, journalBeforeAction, curExe, hasExistingManagedServiceUpgradeJournal(inst.Root))
				}
			})
		}
	})

	t.Run("ResumeCommittedTarget_Configure_StoppedTargetPersistsPathBBeforeAction", func(t *testing.T) {
		ctx := context.Background()
		inst, id, _, verified, dc, bundle := seedR16ReceiverFixture(t, t.TempDir())
		oldJSON, _ := json.Marshal(inst)
		updated := inst
		updated.Location.Composition = verified.Composition
		updated.Location.Compatibility = dc.CompatibilityDigest()
		if err := saveManagedInstallationConfig(updated, id); err != nil {
			t.Fatal(err)
		}
		h := &serviceHost{settings: updated, identity: id, receiver: receiverState{ID: "r24-configure", Snapshot: strings.Repeat("b", 64), Status: "ready"}}
		if err := h.saveReceiver(); err != nil {
			t.Fatal(err)
		}
		oldExe := filepath.Join(t.TempDir(), "old", "ownward.exe")
		pathA := filepath.Join(t.TempDir(), "cfgA", "ownward.exe")
		pathB := filepath.Join(t.TempDir(), "cfgB", "ownward.exe")
		j := managedServiceUpgradeJournal{
			Schema:            managedServiceUpgradeJournalSchema,
			Phase:             managedServiceUpgradePhaseConfigSaved,
			TargetComposition: verified.Composition,
			OldExecutable:     oldExe,
			NewExecutable:     pathA,
			ServiceExists:     true,
			WasRunning:        false,
			OldServiceConfig:  oldJSON,
		}
		if err := writeManagedServiceUpgradeJournal(inst.Root, j); err != nil {
			t.Fatal(err)
		}
		// SCM still points to oldExe (configure has not yet updated the stopped service binary).
		curExe := oldExe
		configures := 0
		journalBeforeConfigure := ""
		hooks := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				return snapshotFromWinServiceState(true, svc.Stopped, curExe, 0, ""), nil
			},
			stop:    func(installation) error { return nil },
			upgrade: func(installation, string) error { return errors.New("must not start stopped service") },
			configure: func(_ installation, exe string) error {
				configures++
				pj, rErr := readManagedServiceUpgradeJournal(inst.Root)
				if rErr != nil {
					return rErr
				}
				journalBeforeConfigure = pj.NewExecutable
				curExe = exe
				return nil
			},
		}
		_, res, err := upgradeManagedInstallation(ctx, updated, id, verified, dc, bundle, pathB, false, hooks, io.Discard)
		if err != nil || !res.Finalized || configures != 1 || !sameExecutablePath(journalBeforeConfigure, pathB) ||
			!sameExecutablePath(curExe, pathB) || hasExistingManagedServiceUpgradeJournal(inst.Root) {
			t.Fatalf("configure resume failed: err=%v res=%+v configures=%d journalBefore=%q curExe=%q journal=%v",
				err, res, configures, journalBeforeConfigure, curExe, hasExistingManagedServiceUpgradeJournal(inst.Root))
		}
	})

	t.Run("DataLessRetry_SameClass_PersistsPathBBeforeStopAndPartialInstallPathChange", func(t *testing.T) {
		ctx := context.Background()
		inst, id, _, verified, dc, bundle := seedR16ReceiverFixture(t, t.TempDir())
		oldJSON, _ := json.Marshal(inst)
		pathA := filepath.Join(t.TempDir(), "dlA", "ownward.exe")
		pathB := filepath.Join(t.TempDir(), "dlB", "ownward.exe")
		// Simulate R18-1 partial install left ServiceExists=false in journal, SCM already registered with pathA,
		// now retrying from same-composition pathB!
		j := managedServiceUpgradeJournal{
			Schema:            managedServiceUpgradeJournalSchema,
			Phase:             managedServiceUpgradePhaseSwitching,
			TargetComposition: verified.Composition,
			OldExecutable:     "",
			NewExecutable:     pathA,
			ServiceExists:     false,
			WasRunning:        false,
			OldServiceConfig:  oldJSON,
		}
		if err := writeManagedServiceUpgradeJournal(inst.Root, j); err != nil {
			t.Fatal(err)
		}
		exists, curExe, curState := true, pathA, svc.Stopped
		installs, upgrades := 0, 0
		journalBeforeUpgrade := ""
		hooks := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				var pid uint32
				live := ""
				if curState != svc.Stopped {
					pid = 7420
					live = curExe
				}
				return snapshotFromWinServiceState(exists, curState, curExe, pid, live), nil
			},
			stop: func(installation) error { curState = svc.Stopped; return nil },
			install: func(installation) error {
				installs++
				return errors.New("installOSService(allowBinaryUpdate=false) would reject pathA->pathB")
			},
			upgrade: func(_ installation, exe string) error {
				upgrades++
				pj, rErr := readManagedServiceUpgradeJournal(inst.Root)
				if rErr != nil {
					return rErr
				}
				journalBeforeUpgrade = pj.NewExecutable
				curExe = exe
				curState = svc.Running
				return nil
			},
		}
		_, res, err := upgradeManagedInstallation(ctx, inst, id, verified, dc, bundle, pathB, false, hooks, io.Discard)
		if err != nil || !res.Finalized || installs != 0 || upgrades != 1 ||
			!sameExecutablePath(journalBeforeUpgrade, pathB) || !sameExecutablePath(curExe, pathB) ||
			hasExistingManagedServiceUpgradeJournal(inst.Root) {
			t.Fatalf("data-less same-class partial-install pathA->pathB retry failed: err=%v res=%+v installs=%d upgrades=%d journalBefore=%q curExe=%q journal=%v",
				err, res, installs, upgrades, journalBeforeUpgrade, curExe, hasExistingManagedServiceUpgradeJournal(inst.Root))
		}
	})
}
