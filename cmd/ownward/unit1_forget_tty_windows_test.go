//go:build windows

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"debug/pe"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/HJSunDev/ownward/internal/assembly"
	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/semantics"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sys/windows"
)

type conptySession struct {
	hpc      windows.Handle
	inWrite  *os.File
	outRead  *os.File
	procInfo windows.ProcessInformation
	attrList *windows.ProcThreadAttributeListContainer

	mu     sync.Mutex
	output bytes.Buffer
	readCh chan struct{}
}

func startConPTYProcess(t *testing.T, exe string, args []string, dir string, extraEnv []string) *conptySession {
	t.Helper()
	var ptyInRead, ptyInWrite windows.Handle
	if err := windows.CreatePipe(&ptyInRead, &ptyInWrite, nil, 0); err != nil {
		t.Fatalf("CreatePipe(in): %v", err)
	}
	var ptyOutRead, ptyOutWrite windows.Handle
	if err := windows.CreatePipe(&ptyOutRead, &ptyOutWrite, nil, 0); err != nil {
		_ = windows.CloseHandle(ptyInRead)
		_ = windows.CloseHandle(ptyInWrite)
		t.Fatalf("CreatePipe(out): %v", err)
	}

	var hpc windows.Handle
	if err := windows.CreatePseudoConsole(windows.Coord{X: 120, Y: 40}, ptyInRead, ptyOutWrite, 0, &hpc); err != nil {
		_ = windows.CloseHandle(ptyInRead)
		_ = windows.CloseHandle(ptyInWrite)
		_ = windows.CloseHandle(ptyOutRead)
		_ = windows.CloseHandle(ptyOutWrite)
		t.Fatalf("CreatePseudoConsole: %v", err)
	}
	_ = windows.CloseHandle(ptyInRead)
	_ = windows.CloseHandle(ptyOutWrite)

	attrList, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		windows.ClosePseudoConsole(hpc)
		_ = windows.CloseHandle(ptyInWrite)
		_ = windows.CloseHandle(ptyOutRead)
		t.Fatalf("NewProcThreadAttributeList: %v", err)
	}
	if err := attrList.Update(windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, *(*unsafe.Pointer)(unsafe.Pointer(&hpc)), unsafe.Sizeof(hpc)); err != nil {
		attrList.Delete()
		windows.ClosePseudoConsole(hpc)
		_ = windows.CloseHandle(ptyInWrite)
		_ = windows.CloseHandle(ptyOutRead)
		t.Fatalf("Update(PSEUDOCONSOLE): %v", err)
	}

	var siEx windows.StartupInfoEx
	siEx.Cb = uint32(unsafe.Sizeof(siEx))
	siEx.StartupInfo.Flags = windows.STARTF_USESTDHANDLES
	siEx.StartupInfo.StdInput = 0
	siEx.StartupInfo.StdOutput = 0
	siEx.StartupInfo.StdErr = 0
	siEx.ProcThreadAttributeList = attrList.List()

	allArgs := append([]string{exe}, args...)
	var quoted []string
	for _, a := range allArgs {
		quoted = append(quoted, syscall.EscapeArg(a))
	}
	cmdLinePtr, err := windows.UTF16PtrFromString(strings.Join(quoted, " "))
	if err != nil {
		t.Fatal(err)
	}
	cwdPtr, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		t.Fatal(err)
	}
	envBlock := buildUTF16EnvBlock(append(os.Environ(), extraEnv...))

	var procInfo windows.ProcessInformation
	err = windows.CreateProcess(
		nil,
		cmdLinePtr,
		nil,
		nil,
		false,
		windows.EXTENDED_STARTUPINFO_PRESENT|windows.CREATE_UNICODE_ENVIRONMENT,
		&envBlock[0],
		cwdPtr,
		&siEx.StartupInfo,
		&procInfo,
	)
	if err != nil {
		attrList.Delete()
		windows.ClosePseudoConsole(hpc)
		_ = windows.CloseHandle(ptyInWrite)
		_ = windows.CloseHandle(ptyOutRead)
		t.Fatalf("CreateProcess in ConPTY failed: %v", err)
	}

	sess := &conptySession{
		hpc:      hpc,
		inWrite:  os.NewFile(uintptr(ptyInWrite), "conpty-in"),
		outRead:  os.NewFile(uintptr(ptyOutRead), "conpty-out"),
		procInfo: procInfo,
		attrList: attrList,
		readCh:   make(chan struct{}, 1),
	}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, rErr := sess.outRead.Read(buf)
			if n > 0 {
				sess.mu.Lock()
				sess.output.Write(buf[:n])
				sess.mu.Unlock()
				select {
				case sess.readCh <- struct{}{}:
				default:
				}
			}
			if rErr != nil {
				return
			}
		}
	}()
	t.Cleanup(sess.close)
	return sess
}

func buildUTF16EnvBlock(env []string) []uint16 {
	var block []uint16
	for _, entry := range env {
		if entry == "" {
			continue
		}
		block = append(block, utf16.Encode([]rune(entry))...)
		block = append(block, 0)
	}
	block = append(block, 0)
	return block
}

func (c *conptySession) snapshotOutput() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.output.String()
}

func (c *conptySession) waitForSubstring(t *testing.T, sub string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		cur := c.snapshotOutput()
		if strings.Contains(cur, sub) {
			return cur
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %q in ConPTY output; got:\n%s", sub, cur)
		}
		select {
		case <-c.readCh:
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func (c *conptySession) sendLine(t *testing.T, line string) {
	t.Helper()
	if _, err := c.inWrite.WriteString(line + "\r\n"); err != nil {
		t.Fatalf("write to ConPTY stdin: %v", err)
	}
}

func (c *conptySession) waitExit(t *testing.T, timeout time.Duration) uint32 {
	t.Helper()
	ms := uint32(timeout.Milliseconds())
	ev, err := windows.WaitForSingleObject(c.procInfo.Process, ms)
	if err != nil || ev != windows.WAIT_OBJECT_0 {
		t.Fatalf("ConPTY process did not exit within %s: event=%d err=%v\noutput:\n%s", timeout, ev, err, c.snapshotOutput())
	}
	var exitCode uint32
	if err := windows.GetExitCodeProcess(c.procInfo.Process, &exitCode); err != nil {
		t.Fatalf("GetExitCodeProcess: %v", err)
	}
	// Give output reader a brief moment to drain buffered terminal lines before closing ConPTY.
	time.Sleep(40 * time.Millisecond)
	return exitCode
}

func (c *conptySession) close() {
	if c.inWrite != nil {
		_ = c.inWrite.Close()
		c.inWrite = nil
	}
	if c.hpc != 0 {
		windows.ClosePseudoConsole(c.hpc)
		c.hpc = 0
	}
	if c.outRead != nil {
		_ = c.outRead.Close()
		c.outRead = nil
	}
	if c.procInfo.Thread != 0 {
		_ = windows.CloseHandle(c.procInfo.Thread)
		c.procInfo.Thread = 0
	}
	if c.procInfo.Process != 0 {
		_ = windows.TerminateProcess(c.procInfo.Process, 1)
		_ = windows.CloseHandle(c.procInfo.Process)
		c.procInfo.Process = 0
	}
	if c.attrList != nil {
		c.attrList.Delete()
		c.attrList = nil
	}
}

func assertProtectedCurrentUserWindowsDACL(t *testing.T, path string) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo(%s): %v", path, err)
	}
	ctrl, _, err := sd.Control()
	if err != nil {
		t.Fatalf("sd.Control(%s): %v", path, err)
	}
	if ctrl&windows.SE_DACL_PROTECTED == 0 {
		t.Fatalf("expected SE_DACL_PROTECTED on %s, got control=%#x sddl=%s", path, ctrl, sd.String())
	}
	sddl := sd.String()
	for _, broad := range []string{";WD)", ";BU)", ";AU)"} {
		if strings.Contains(sddl, broad) {
			t.Fatalf("expected current-user restricted DACL on %s, but found broad trustee %s in SDDL %s", path, broad, sddl)
		}
	}
}

func assertConsoleSubsystemBinary(t *testing.T, exePath string) {
	t.Helper()
	f, err := pe.Open(exePath)
	if err != nil {
		t.Fatalf("pe.Open(%s): %v", exePath, err)
	}
	defer f.Close()
	opt, ok := f.OptionalHeader.(*pe.OptionalHeader64)
	if !ok {
		t.Fatalf("expected PE32+ OptionalHeader64 on %s", exePath)
	}
	const imageSubsystemWindowsCUI = 3
	if opt.Subsystem != imageSubsystemWindowsCUI {
		t.Fatalf("expected Windows Console subsystem (3) on %s, got %d", exePath, opt.Subsystem)
	}
}

func TestUnit1WindowsConPTYForgetMatrixAndDaemonTakeover(t *testing.T) {
	clearModelEnvironment(t)
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OWNWARD_ORGANIZATION_PROFILE", "")
	t.Setenv("OWNWARD_EXTERNAL_INTELLIGENCE_SELECTION", filepath.Join(repoRoot, "benchmarks", "support", "fixtures", "external-intelligence-runtime.json"))

	binary, releaseRoot, _ := buildIsolatedRelease(t)
	assertConsoleSubsystemBinary(t, binary)

	dataDir := filepath.Join(releaseRoot, "forget-matrix-data")
	runCLI := func(args ...string) []byte {
		t.Helper()
		return runPackagedCLI(t, binary, releaseRoot, args...)
	}
	runCLIExpectFail := func(stdin string, extraEnv []string, args ...string) string {
		t.Helper()
		cmd := exec.Command(binary, args...)
		cmd.Dir = releaseRoot
		cmd.Env = append(os.Environ(), extraEnv...)
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		out, cErr := cmd.CombinedOutput()
		if cErr == nil {
			t.Fatalf("expected command %v to fail, but succeeded with output:\n%s", args, out)
		}
		return string(out)
	}

	createAsset := func(content string) string {
		raw := runCLI("create", "--data-dir", dataDir, "--content", content)
		var res contract.MutationResult
		if err := json.Unmarshal(raw, &res); err != nil || res.Information.ID == "" {
			t.Fatalf("create failed: %v %s", err, raw)
		}
		return res.Information.ID
	}

	assetA := createAsset("SAFE_ASSET_A_KEEP_INTACT")
	assetB := createAsset("ORIGINAL_SECRET_B_V1_BODY")
	// Update B to rev 2 with --keep-original so HasOriginal == true!
	runCLI("update", "--data-dir", dataDir, "--id", assetB, "--revision", "1", "--keep-original", "--content", "TARGET_SECRET_B_V2_PREVIEW_TEXT")
	assetC := createAsset("PROPOSED_SURVIVOR_C_BODY")
	assetD := createAsset("DECLINED_SURVIVOR_D_BODY")

	assertProtectedCurrentUserWindowsDACL(t, dataDir)

	// Start and verify mcp-http descriptors DACL, then shut down so we test cold takeover too!
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	{
		cmd := exec.Command(binary, "mcp", "--data-dir", dataDir)
		cmd.Dir = releaseRoot
		sess, cErr := runMCPConnectForTest(ctx, cmd)
		if cErr != nil {
			t.Fatalf("initial mcp connect failed: %v", cErr)
		}
		_ = sess.Close()
		svcPath := filepath.Join(dataDir, "runtime", "mcp-service.json")
		ctrlPath := filepath.Join(dataDir, "runtime", "mcp-control.json")
		assertProtectedCurrentUserWindowsDACL(t, filepath.Join(dataDir, "runtime"))
		assertProtectedCurrentUserWindowsDACL(t, svcPath)
		assertProtectedCurrentUserWindowsDACL(t, ctrlPath)
		desc, rErr := readSharedMCPDescriptor(svcPath)
		if rErr != nil {
			t.Fatal(rErr)
		}
		if err := shutdownSharedMCP(ctx, desc); err != nil {
			t.Fatal(err)
		}
		waitForFileAbsent(t, svcPath, 5*time.Second)
	}

	// --- F2: Propose op-target-b on B@2; same-ID target mismatch A@1 fails; non-TTY pipe stdin fails! ---
	propRaw := runCLI("forget", "--data-dir", dataDir, "--propose", "--id", "op-target-b", "--asset", assetB+"@2")
	var propRec contract.ForgetReceipt
	if err := json.Unmarshal(propRaw, &propRec); err != nil || propRec.Status != "awaiting_owner_confirmation" {
		t.Fatalf("propose op-target-b failed: %v %s", err, propRaw)
	}
	runCLIExpectFail("", nil, "forget", "--data-dir", dataDir, "--propose", "--id", "op-target-b", "--asset", assetA+"@1")
	nonTTYOut := runCLIExpectFail("ABCDEF12\n", nil, "forget", "--data-dir", dataDir, "--approve", "op-target-b")
	if !strings.Contains(nonTTYOut, "TTY") {
		t.Fatalf("expected non-TTY rejection message, got: %s", nonTTYOut)
	}

	// --- F3: Daemon spawn disabled or directory lock busy keeps proposal in awaiting_owner_confirmation! ---
	{
		ptyDisabled := startConPTYProcess(t, binary, []string{"forget", "--data-dir", dataDir, "--approve", "op-target-b"}, releaseRoot, []string{
			disableSharedDaemonSpawnEnvironment + "=1",
		})
		if code := ptyDisabled.waitExit(t, 10*time.Second); code == 0 {
			t.Fatalf("F3 failed: forget --approve succeeded when daemon spawn was disabled:\n%s", ptyDisabled.snapshotOutput())
		}
		if out := ptyDisabled.snapshotOutput(); strings.Contains(out, "必须在真实交互式终端") || !strings.Contains(out, "尚未执行删除") {
			t.Fatalf("F3 failed for wrong reason (expected daemon unavailable error inside ConPTY, got):\n%s", out)
		}
		ptyDisabled.close()

		stRaw := runCLI("forget", "--data-dir", dataDir, "--status", "op-target-b")
		var stRec contract.ForgetReceipt
		if err := json.Unmarshal(stRaw, &stRec); err != nil || stRec.Status != "awaiting_owner_confirmation" {
			t.Fatalf("F3 failed: op-target-b did not stay awaiting_owner_confirmation: %v %s", err, stRaw)
		}
	}

	// --- F1: Propose C@1, Decline D@1, reject flip D@1 -> approve, reject wrong code on B@2, preserve C & D across full rebuild! ---
	runCLI("forget", "--data-dir", dataDir, "--propose", "--id", "op-prop-c", "--asset", assetC+"@1")
	runCLI("forget", "--data-dir", dataDir, "--propose", "--id", "op-dec-d", "--asset", assetD+"@1")
	decRaw := runCLI("forget", "--data-dir", dataDir, "--decline", "op-dec-d")
	var decRec contract.ForgetReceipt
	if err := json.Unmarshal(decRaw, &decRec); err != nil || decRec.Status != "declined" {
		t.Fatalf("decline op-dec-d failed: %v %s", err, decRaw)
	}

	// Attempt to flip declined op-dec-d to approve inside real ConPTY -> must fail closed!
	{
		ptyFlip := startConPTYProcess(t, binary, []string{"forget", "--data-dir", dataDir, "--approve", "op-dec-d"}, releaseRoot, []string{
			sharedMCPIdleTimeoutEnvironment + "=450ms",
		})
		if code := ptyFlip.waitExit(t, 15*time.Second); code == 0 {
			t.Fatalf("F1 failed: declined op-dec-d allowed flip to approve:\n%s", ptyFlip.snapshotOutput())
		}
		if out := ptyFlip.snapshotOutput(); strings.Contains(out, "必须在真实交互式终端") || !strings.Contains(out, "已被拒绝") {
			t.Fatalf("F1 flip failed for wrong reason (expected declined conflict inside ConPTY, got):\n%s", out)
		}
		ptyFlip.close()
	}

	// Shut down any daemon before running cold rebuild, then verify proposed C & declined D survive full `ownward rebuild`!
	if desc, rErr := readSharedMCPDescriptor(filepath.Join(dataDir, "runtime", "mcp-service.json")); rErr == nil {
		_ = shutdownSharedMCP(ctx, desc)
		waitForFileAbsent(t, filepath.Join(dataDir, "runtime", "mcp-service.json"), 5*time.Second)
	}
	runCLI("rebuild", "--data-dir", dataDir)
	for _, surv := range []struct{ id, marker string }{
		{assetC, "PROPOSED_SURVIVOR_C_BODY"},
		{assetD, "DECLINED_SURVIVOR_D_BODY"},
	} {
		rOut := runCLI("read", "--data-dir", dataDir, "--id", surv.id)
		if !bytes.Contains(rOut, []byte(surv.marker)) {
			t.Fatalf("proposed/declined asset %s lost or hidden by rebuild: %s", surv.id, rOut)
		}
		sOut := runCLI("search", "--data-dir", dataDir, "--query", surv.marker)
		if !bytes.Contains(sOut, []byte(surv.id)) {
			t.Fatalf("proposed/declined asset %s missing from lexical search after rebuild: %s", surv.id, sOut)
		}
	}

	// Wrong confirm_code in ConPTY on op-target-b -> rejected, B@2 stays readable!
	{
		ptyWrong := startConPTYProcess(t, binary, []string{"forget", "--data-dir", dataDir, "--approve", "op-target-b"}, releaseRoot, []string{
			sharedMCPIdleTimeoutEnvironment + "=450ms",
		})
		out := ptyWrong.waitForSubstring(t, "输入 8 位核验码确认永久删除", 20*time.Second)
		if !strings.Contains(out, "TARGET_SECRET_B_V2_PREVIEW_TEXT") || !strings.Contains(out, "含已保存原件") || strings.Contains(out, "SAFE_ASSET_A_KEEP_INTACT") {
			t.Fatalf("ConPTY preview did not display authoritative target B@2 + original marker: %s", out)
		}
		ptyWrong.sendLine(t, "00000000")
		if code := ptyWrong.waitExit(t, 10*time.Second); code == 0 {
			t.Fatalf("wrong confirm_code succeeded in ConPTY:\n%s", ptyWrong.snapshotOutput())
		}
		ptyWrong.close()
		if desc, rErr := readSharedMCPDescriptor(filepath.Join(dataDir, "runtime", "mcp-service.json")); rErr == nil {
			_ = shutdownSharedMCP(ctx, desc)
			waitForFileAbsent(t, filepath.Join(dataDir, "runtime", "mcp-service.json"), 5*time.Second)
		}
		bRead := runCLI("read", "--data-dir", dataDir, "--id", assetB, "--include-original")
		if !bytes.Contains(bRead, []byte("TARGET_SECRET_B_V2_PREVIEW_TEXT")) || !bytes.Contains(bRead, []byte("ORIGINAL_SECRET_B_V1_BODY")) {
			t.Fatalf("target B or its original altered after cancelled ConPTY prompt: %s", bRead)
		}
	}

	// --- Positive ConPTY Approval + No Pre-existing Daemon + Controlled Copy Hold + Idle-Exit Guard! ---
	ins, err := boundedstore.InspectDeployment(ctx, dataDir)
	if err != nil || ins.StoreID == "" {
		t.Fatalf("InspectDeployment failed: %v %+v", err, ins)
	}
	const heldCopyID = "444444444444444444444444444444444444444444444444"
	snapFilePath := filepath.Join(dataDir, "stores", ins.StoreID, "snapshots", heldCopyID+".sqlite")
	if err := os.MkdirAll(filepath.Dir(snapFilePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snapFilePath, []byte("held-controlled-copy-Target_Secret_B"), 0o600); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dataDir, "stores", ins.StoreID, "ownward.sqlite")
	{
		rawDB, oErr := sql.Open("sqlite", filepath.ToSlash(dbPath))
		if oErr != nil {
			t.Fatal(oErr)
		}
		if _, eErr := rawDB.Exec("INSERT INTO controlled_copies(id,epoch,state) VALUES(?,1,'building'); PRAGMA wal_checkpoint(TRUNCATE);", heldCopyID); eErr != nil {
			_ = rawDB.Close()
			t.Fatal(eErr)
		}
		_ = rawDB.Close()
	}

	// Open snapFilePath WITHOUT FILE_SHARE_DELETE so cleanCopies cannot delete it while heldHandle is open!
	snapPathPtr, _ := windows.UTF16PtrFromString(snapFilePath)
	heldHandle, err := windows.CreateFile(
		snapPathPtr,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, // deliberately omit FILE_SHARE_DELETE!
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		t.Fatalf("CreateFile(held snapshot): %v", err)
	}
	t.Cleanup(func() {
		if heldHandle != windows.InvalidHandle {
			_ = windows.CloseHandle(heldHandle)
			heldHandle = windows.InvalidHandle
		}
	})

	svcPath := filepath.Join(dataDir, "runtime", "mcp-service.json")
	ctrlPath := filepath.Join(dataDir, "runtime", "mcp-control.json")
	if _, statErr := os.Stat(svcPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected no pre-existing daemon before ConPTY takeover, found %s", svcPath)
	}

	codeRe := regexp.MustCompile(`防误触核验码:\s*([0-9A-F]{8})`)
	ptyApprove := startConPTYProcess(t, binary, []string{"forget", "--data-dir", dataDir, "--approve", "op-target-b"}, releaseRoot, []string{
		sharedMCPIdleTimeoutEnvironment + "=450ms",
	})
	promptOut := ptyApprove.waitForSubstring(t, "输入 8 位核验码确认永久删除", 25*time.Second)
	matches := codeRe.FindStringSubmatch(promptOut)
	if len(matches) != 2 {
		t.Fatalf("failed to extract 8-char confirm_code from ConPTY prompt:\n%s", promptOut)
	}
	confirmCode := matches[1]

	// Record spawned daemon PID from mcp-service.json BEFORE sending approval so we send ZERO requests after CLI exits!
	spawnedDesc, err := readSharedMCPDescriptor(svcPath)
	if err != nil || spawnedDesc.PID <= 0 {
		t.Fatalf("expected ConPTY forget --approve to spawn mcp-http daemon: %v %#v", err, spawnedDesc)
	}

	ptyApprove.sendLine(t, confirmCode)
	if exitCode := ptyApprove.waitExit(t, 15*time.Second); exitCode != 0 {
		t.Fatalf("ConPTY forget --approve exited %d:\n%s", exitCode, ptyApprove.snapshotOutput())
	}
	ptyApprove.close()

	// Send ZERO HTTP/MCP/CLI requests for 900ms (> 2x 450ms idle timeout) while heldHandle blocks cleanCopies!
	// Spawned mcp-http daemon MUST stay alive because HasPendingForget() == true!
	time.Sleep(900 * time.Millisecond)
	if checkProcessLiveness(spawnedDesc.PID) != processLivenessAlive {
		t.Fatalf("spawned mcp-http daemon (PID %d) prematurely idle-exited while held controlled copy blocked forget completion!", spawnedDesc.PID)
	}

	// Now release heldHandle (still sending ZERO client requests!) -> daemon retries cleanCopies, completes forget, and THEN idle-exits cleanly!
	_ = windows.CloseHandle(heldHandle)
	heldHandle = windows.InvalidHandle

	deadline := time.Now().Add(20 * time.Second)
	for {
		if checkProcessLiveness(spawnedDesc.PID) == processLivenessDead {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("spawned mcp-http daemon (PID %d) did not finish forget and idle-exit within 20s after snapshot handle release", spawnedDesc.PID)
		}
		time.Sleep(100 * time.Millisecond)
	}
	waitForFileAbsent(t, svcPath, 3*time.Second)
	waitForFileAbsent(t, ctrlPath, 3*time.Second)
	if _, statErr := os.Stat(snapFilePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("held controlled copy file survived forget completion: %v", statErr)
	}

	// Verify state='complete' & status='completed', idempotent replay on ownward_forget_request, cannot decline after approve, and B + original are completely gone!
	finalStatusRaw := runCLI("forget", "--data-dir", dataDir, "--status", "op-target-b")
	var finalRec contract.ForgetReceipt
	if err := json.Unmarshal(finalStatusRaw, &finalRec); err != nil || finalRec.Status != "completed" {
		t.Fatalf("expected op-target-b status=completed after daemon autonomous finish, got: %v %s", err, finalStatusRaw)
	}
	replayPropRaw := runCLI("forget", "--data-dir", dataDir, "--propose", "--id", "op-target-b", "--asset", assetB+"@2")
	var replayRec contract.ForgetReceipt
	if err := json.Unmarshal(replayPropRaw, &replayRec); err != nil || replayRec.Status != "completed" {
		t.Fatalf("idempotent replay of completed op-target-b failed: %v %s", err, replayPropRaw)
	}
	runCLIExpectFail("", nil, "forget", "--data-dir", dataDir, "--decline", "op-target-b")
	runCLIExpectFail("", nil, "read", "--data-dir", dataDir, "--id", assetB)

	// Surviving assets A, C, D remain 100% readable!
	for _, id := range []string{assetA, assetC, assetD} {
		_ = runCLI("read", "--data-dir", dataDir, "--id", id)
	}

	// --- F4: Packaged CLI backup + dual restore cross-instance rejection! ---
	runCLI("forget", "--data-dir", dataDir, "--propose", "--id", "op-pre-backup", "--asset", assetA+"@1")
	backupZip := filepath.Join(releaseRoot, "unit1-backup.zip")
	runCLI("backup", "--data-dir", dataDir, "--output", backupZip)
	rDir1 := filepath.Join(releaseRoot, "restore-cli-1")
	rDir2 := filepath.Join(releaseRoot, "restore-cli-2")
	runCLI("restore", "--data-dir", rDir1, "--backup", backupZip)
	runCLI("restore", "--data-dir", rDir2, "--backup", backupZip)
	for _, rDir := range []string{rDir1, rDir2} {
		ptyCross := startConPTYProcess(t, binary, []string{"forget", "--data-dir", rDir, "--approve", "op-pre-backup"}, releaseRoot, []string{
			sharedMCPIdleTimeoutEnvironment + "=450ms",
		})
		if code := ptyCross.waitExit(t, 15*time.Second); code == 0 {
			t.Fatalf("F4 failed: pre-backup proposal succeeded in restored instance %s", rDir)
		}
		if out := ptyCross.snapshotOutput(); strings.Contains(out, "必须在真实交互式终端") {
			t.Fatalf("F4 failed for wrong reason (ConPTY not attached in %s):\n%s", rDir, out)
		}
		ptyCross.close()
		if desc, rErr := readSharedMCPDescriptor(filepath.Join(rDir, "runtime", "mcp-service.json")); rErr == nil {
			_ = shutdownSharedMCP(ctx, desc)
		}
	}
}

func TestUnit1PackagedR1Regressions(t *testing.T) {
	clearModelEnvironment(t)
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OWNWARD_ORGANIZATION_PROFILE", "")
	t.Setenv("OWNWARD_EXTERNAL_INTELLIGENCE_SELECTION", filepath.Join(repoRoot, "benchmarks", "support", "fixtures", "external-intelligence-runtime.json"))

	binary, releaseRoot, _ := buildIsolatedRelease(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	runCLI := func(args ...string) []byte {
		t.Helper()
		return runPackagedCLI(t, binary, releaseRoot, args...)
	}
	runCLIExpectFail := func(stdin string, extraEnv []string, args ...string) string {
		t.Helper()
		cmd := exec.Command(binary, args...)
		cmd.Dir = releaseRoot
		cmd.Env = append(os.Environ(), extraEnv...)
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		out, cErr := cmd.CombinedOutput()
		if cErr == nil {
			t.Fatalf("expected command %v to fail, but succeeded with output:\n%s", args, out)
		}
		return string(out)
	}

	// 1. Major 5 & Major 3 on packaged EXE!
	statusDir := filepath.Join(releaseRoot, "r1-status-and-mcp")
	t.Cleanup(func() {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutCancel()
		if desc, rErr := readSharedMCPDescriptor(filepath.Join(statusDir, "runtime", "mcp-service.json")); rErr == nil {
			_ = shutdownSharedMCP(shutCtx, desc)
			deadline := time.Now().Add(4 * time.Second)
			for time.Now().Before(deadline) {
				if _, sErr := os.Stat(filepath.Join(statusDir, "runtime", "mcp-service.json")); errors.Is(sErr, os.ErrNotExist) {
					break
				}
				time.Sleep(40 * time.Millisecond)
			}
		}
	})
	createOut := runCLI("create", "--data-dir", statusDir, "--content", "status sentinel probe")
	var created contract.MutationResult
	if err := json.Unmarshal(createOut, &created); err != nil || created.Information.ID == "" {
		t.Fatalf("packaged create failed: %v %s", err, createOut)
	}

	// Inject synthetic 64-hex confirm_secret sentinel into authority_header!
	const cliSentinel = "feedfacecafebeef0123456789abcdeffeedfacecafebeef0123456789abcdef"
	insSt, err := boundedstore.InspectDeployment(ctx, statusDir)
	if err != nil || insSt.StoreID == "" {
		t.Fatalf("InspectDeployment(statusDir): %v %+v", err, insSt)
	}
	stDBPath := filepath.Join(statusDir, "stores", insSt.StoreID, "ownward.sqlite")
	{
		rawDB, oErr := sql.Open("sqlite", filepath.ToSlash(stDBPath))
		if oErr != nil {
			t.Fatal(oErr)
		}
		var hdr []byte
		if sErr := rawDB.QueryRow("SELECT data FROM authority_header WHERE singleton=1").Scan(&hdr); sErr != nil {
			_ = rawDB.Close()
			t.Fatal(sErr)
		}
		var hdrMap map[string]any
		if uErr := json.Unmarshal(hdr, &hdrMap); uErr != nil {
			_ = rawDB.Close()
			t.Fatal(uErr)
		}
		hdrMap["confirm_secret"] = cliSentinel
		newHdr, _ := json.Marshal(hdrMap)
		if _, eErr := rawDB.Exec("UPDATE authority_header SET data=? WHERE singleton=1; PRAGMA wal_checkpoint(TRUNCATE);", newHdr); eErr != nil {
			_ = rawDB.Close()
			t.Fatal(eErr)
		}
		_ = rawDB.Close()
	}

	// Offline `ownward status` MUST NOT contain cliSentinel or "confirm_secret"!
	offlineStatus := runCLI("status", "--data-dir", statusDir)
	if bytes.Contains(offlineStatus, []byte(cliSentinel)) || bytes.Contains(offlineStatus, []byte("confirm_secret")) {
		t.Fatalf("Major 5 failed: offline packaged `ownward status` leaked confirm_secret:\n%s", offlineStatus)
	}

	// Connect real packaged `ownward.exe mcp` (starts live `mcp-http`), check online `ownward status` AND Major 3 over stdio MCP!
	mcpCmd := exec.Command(binary, "mcp", "--data-dir", statusDir)
	mcpCmd.Dir = releaseRoot
	mcpSess, err := runMCPConnectForTest(ctx, mcpCmd)
	if err != nil {
		t.Fatalf("packaged mcp connect failed: %v", err)
	}
	onlineStatus := runCLI("status", "--data-dir", statusDir)
	if bytes.Contains(onlineStatus, []byte(cliSentinel)) || bytes.Contains(onlineStatus, []byte("confirm_secret")) {
		_ = mcpSess.Close()
		t.Fatalf("Major 5 failed: online packaged `ownward status` leaked confirm_secret:\n%s", onlineStatus)
	}

	// Major 3 over real packaged stdio MCP: open A's work -> read extra B -> create C qualifies B -> reject unverified B -> accept fresh basis!
	resA := hostCall(t, mcpSess, "ownward_create", map[string]any{"content": "packaged MCP A"}, true)
	var outA struct {
		Result contract.MutationResult `json:"result"`
	}
	_ = decodeTool(resA, &outA)
	var workA struct {
		Work []struct {
			ID string `json:"id"`
		} `json:"work"`
	}
	_ = decodeTool(hostCall(t, mcpSess, "ownward_semantic_work", map[string]any{"asset_ids": []string{outA.Result.Information.ID}}, true), &workA)

	resB := hostCall(t, mcpSess, "ownward_create", map[string]any{"content": "packaged MCP extra B port 5432"}, true)
	var outB struct {
		Result contract.MutationResult `json:"result"`
	}
	_ = decodeTool(resB, &outB)
	var readB1 struct {
		Basis string `json:"basis"`
	}
	_ = decodeTool(hostCall(t, mcpSess, "ownward_read", map[string]any{"id": outB.Result.Information.ID}, true), &readB1)
	hostCall(t, mcpSess, "ownward_create", map[string]any{
		"content":            "packaged MCP C qualifies B port 5433",
		"explicit_relations": []map[string]any{{"type": "qualifies", "target_id": outB.Result.Information.ID}},
	}, true)

	pkgSub := func(ref semantics.CandidateReference) map[string]any {
		return map[string]any{
			"submission": semantics.Submission{
				Schema:      semantics.SubmissionSchema,
				WorkID:      workA.Work[0].ID,
				AssetID:     outA.Result.Information.ID,
				Revision:    1,
				InputAssets: []semantics.CandidateReference{ref},
				Capability:  semantics.Capability{ID: "pkg-test", Version: "1"},
				Status:      semantics.SubmissionComplete,
				Analysis: semantics.Analysis{
					Summary: "packaged summary",
					Cues:    []semantics.Cue{},
					Topics:  []string{},
				},
			},
		}
	}
	rPkg1 := hostCall(t, mcpSess, "ownward_semantic_submit", pkgSub(semantics.CandidateReference{ID: outB.Result.Information.ID, Revision: 1}), false)
	if tc, ok := rPkg1.Content[0].(*mcp.TextContent); !ok || !strings.Contains(tc.Text, "basis") {
		txt := ""
		if ok {
			txt = tc.Text
		}
		_ = mcpSess.Close()
		t.Fatalf("Major 3 packaged MCP missing-basis error mismatch: %q", txt)
	}
	rPkg2 := hostCall(t, mcpSess, "ownward_semantic_submit", pkgSub(semantics.CandidateReference{ID: outB.Result.Information.ID, Revision: 1, Basis: readB1.Basis}), false)
	if tc, ok := rPkg2.Content[0].(*mcp.TextContent); !ok || !strings.Contains(tc.Text, "更正") {
		txt := ""
		if ok {
			txt = tc.Text
		}
		_ = mcpSess.Close()
		t.Fatalf("Major 3 packaged MCP stale-basis error mismatch: %q", txt)
	}

	var readB2 struct {
		Basis string `json:"basis"`
	}
	_ = decodeTool(hostCall(t, mcpSess, "ownward_read", map[string]any{"id": outB.Result.Information.ID}, true), &readB2)
	subOK := hostCall(t, mcpSess, "ownward_semantic_submit", pkgSub(semantics.CandidateReference{ID: outB.Result.Information.ID, Revision: 1, Basis: readB2.Basis}), true)
	var pkgSubRes struct {
		Organization struct {
			Status string `json:"status"`
		} `json:"organization"`
	}
	if err := decodeTool(subOK, &pkgSubRes); err != nil || pkgSubRes.Organization.Status != "ready" {
		_ = mcpSess.Close()
		t.Fatalf("Major 3 packaged MCP positive submit did not reach ready: err=%v out=%+v", err, pkgSubRes)
	}
	_ = mcpSess.Close()
	if desc, rErr := readSharedMCPDescriptor(filepath.Join(statusDir, "runtime", "mcp-service.json")); rErr == nil {
		_ = shutdownSharedMCP(ctx, desc)
		waitForFileAbsent(t, filepath.Join(statusDir, "runtime", "mcp-service.json"), 5*time.Second)
	}

	// 2. Blocker 1 & Blocker 2 & Major 4 on packaged CLI!
	managedRoot := filepath.Join(releaseRoot, "r1-managed-root")
	v1Dir := filepath.Join(managedRoot, "data")
	runCLI("create", "--data-dir", v1Dir, "--content", "v1 live asset for packaged CLI migration")
	fgtCreate := runCLI("create", "--data-dir", v1Dir, "--content", "v1 cleaning forget target")
	var fgtAsset contract.MutationResult
	_ = json.Unmarshal(fgtCreate, &fgtAsset)
	insV1, err := boundedstore.InspectDeployment(ctx, v1Dir)
	if err != nil || insV1.StoreID == "" {
		t.Fatalf("InspectDeployment(v1Dir): %v %+v", err, insV1)
	}
	v1DBPath := filepath.Join(v1Dir, "stores", insV1.StoreID, "ownward.sqlite")
	{
		// Downgrade v1Dir's store to authentic format=1 with 1 owner_draft AND 1 cleaning forget (digest='')!
		rawDB, oErr := sql.Open("sqlite", filepath.ToSlash(v1DBPath))
		if oErr != nil {
			t.Fatal(oErr)
		}
		draftBody := []byte("CLI_EXPORTED_DRAFT_SURVIVES_M4")
		draftSum := sha256.Sum256(draftBody)
		draftHex := hex.EncodeToString(draftSum[:])
		if _, eErr := rawDB.Exec(`PRAGMA foreign_keys=OFF;
			UPDATE store_meta SET value=1 WHERE key='format';
			DELETE FROM store_meta WHERE key='instance_id';
			INSERT OR REPLACE INTO store_meta(key,value) VALUES('owner_work_epoch',5);
			CREATE TABLE control_records(key TEXT PRIMARY KEY, revision INTEGER NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
			CREATE TABLE authority_items(kind TEXT NOT NULL, id TEXT NOT NULL, sequence INTEGER NOT NULL, state TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY(kind,id)) WITHOUT ROWID;
			CREATE TABLE access_principals(id TEXT PRIMARY KEY, revision INTEGER NOT NULL, digest TEXT NOT NULL, permissions INTEGER NOT NULL) WITHOUT ROWID;
			CREATE TABLE owner_drafts(id TEXT PRIMARY KEY, revision INTEGER NOT NULL, target TEXT NOT NULL DEFAULT '', target_revision INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
			CREATE TABLE upgrade_sessions(id TEXT PRIMARY KEY, target_store TEXT NOT NULL, phase TEXT NOT NULL) WITHOUT ROWID;
			CREATE TABLE precomputed_vectors(payload TEXT NOT NULL, space TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY(payload,space)) WITHOUT ROWID;

			DROP VIEW IF EXISTS live_assets;
			DROP TABLE IF EXISTS forget_targets;
			DROP TABLE IF EXISTS forget_operations;
			CREATE TABLE forget_operations(id TEXT PRIMARY KEY, principal TEXT NOT NULL, digest TEXT NOT NULL, state TEXT NOT NULL, targets INTEGER NOT NULL DEFAULT 0, terms INTEGER NOT NULL DEFAULT 0) WITHOUT ROWID;
			CREATE TABLE forget_targets(operation TEXT NOT NULL REFERENCES forget_operations(id), asset TEXT NOT NULL, revision INTEGER NOT NULL, PRIMARY KEY(operation,asset)) WITHOUT ROWID;
			CREATE VIEW live_assets AS SELECT a.* FROM assets a WHERE a.deleted=0 AND NOT EXISTS(SELECT 1 FROM forget_targets t JOIN forget_operations f ON f.id=t.operation WHERE t.asset=a.id AND f.state!='staging');
		`); eErr != nil {
			_ = rawDB.Close()
			t.Fatal(eErr)
		}
		if _, eErr := rawDB.Exec("INSERT INTO payloads(id,operation,state,content_bytes,details_bytes,digest) VALUES('cli-draft-pl','op-cli-draft','published',?,?,?)", len(draftBody), 2, draftHex); eErr != nil {
			_ = rawDB.Close()
			t.Fatal(eErr)
		}
		if _, eErr := rawDB.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES('cli-draft-pl',0,0,?)", draftBody); eErr != nil {
			_ = rawDB.Close()
			t.Fatal(eErr)
		}
		if _, eErr := rawDB.Exec(`
			INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES('cli-draft-pl',1,0,'{}');
			INSERT INTO owner_drafts VALUES('cli-draft-1',1,'',0,'general','2026-11-30T00:00:00Z','2026-11-30T00:00:00Z','cli-draft-pl');
		`); eErr != nil {
			_ = rawDB.Close()
			t.Fatal(eErr)
		}
		opAudit, _ := json.Marshal(map[string]any{
			"request": map[string]any{"id": "cli-v1-fgt", "operation": "forget", "targets": []contract.AssetVersion{{ID: fgtAsset.Information.ID, Revision: 1}}},
			"status":  "cleaning",
		})
		if _, eErr := rawDB.Exec("INSERT INTO authority_items VALUES('operations','cli-v1-fgt',1,'cleaning',?)", opAudit); eErr != nil {
			_ = rawDB.Close()
			t.Fatal(eErr)
		}
		if _, eErr := rawDB.Exec("UPDATE access_header SET deletion_epoch=1 WHERE singleton=1; INSERT INTO forget_operations(id,principal,digest,state,targets,terms) VALUES('cli-v1-fgt','owner-v1','','cleaning',1,1);"); eErr != nil {
			_ = rawDB.Close()
			t.Fatal(eErr)
		}
		if _, eErr := rawDB.Exec("INSERT INTO forget_targets(operation,asset,revision) VALUES('cli-v1-fgt',?,1)", fgtAsset.Information.ID); eErr != nil {
			_ = rawDB.Close()
			t.Fatal(eErr)
		}
		if _, eErr := rawDB.Exec(`
			UPDATE lexical_stats SET documents=max(0,documents-1) WHERE singleton=1;
			PRAGMA foreign_keys=ON;
			PRAGMA wal_checkpoint(TRUNCATE);
		`); eErr != nil {
			_ = rawDB.Close()
			t.Fatal(eErr)
		}
		_ = rawDB.Close()
	}
	if checkV1, cErr := boundedstore.InspectDeployment(ctx, v1Dir); cErr != nil || !checkV1.StructureValid || checkV1.SQLiteFormat != 1 {
		t.Fatalf("constructed packaged v1 fixture invalid: err=%v ins=%+v", cErr, checkV1)
	}

	// Blocker 2 CLI: `export-drafts --output <v1Dir>/stores/<id>/inside` MUST FAIL!
	runCLIExpectFail("", nil, "export-drafts", "--data-dir", v1Dir, "--output", filepath.Join(v1Dir, "stores", insV1.StoreID, "inside"))

	// Blocker 1 CLI: when parent `managedRoot/protected` exists, `migrate --data-dir <managedRoot>/data` MUST FAIL without deleting v1DBPath!
	if err := os.MkdirAll(filepath.Join(managedRoot, "protected"), 0o700); err != nil {
		t.Fatal(err)
	}
	runCLIExpectFail("", nil, "migrate", "--data-dir", v1Dir)
	if _, statErr := os.Stat(v1DBPath); statErr != nil {
		t.Fatalf("Blocker 1 CLI failed: v1DBPath deleted when parent protected/ existed: %v", statErr)
	}
	_ = os.RemoveAll(filepath.Join(managedRoot, "protected"))

	// Now export drafts to sibling external directory -> migrate -> verify exported draft survives M4 AND Major 4 forget targets/replay work!
	extDraftDir := filepath.Join(releaseRoot, "r1-external-drafts")
	runCLI("export-drafts", "--data-dir", v1Dir, "--output", extDraftDir)
	runCLI("migrate", "--data-dir", v1Dir, "--drop-drafts", "--draft-export", filepath.Join(extDraftDir, "export-manifest.json"))
	if _, statErr := os.Stat(filepath.Join(v1Dir, "stores", insV1.StoreID)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected old v1 store directory removed at M4, got %v", statErr)
	}
	exportedBody, err := os.ReadFile(filepath.Join(extDraftDir, "drafts", "cli-draft-1.txt"))
	if err != nil || string(exportedBody) != "CLI_EXPORTED_DRAFT_SURVIVES_M4" {
		t.Fatalf("Blocker 2 CLI failed: exported draft missing/corrupted after migrate: err=%v body=%q", err, string(exportedBody))
	}

	fgtStRaw := runCLI("forget", "--data-dir", v1Dir, "--status", "cli-v1-fgt")
	var fgtStRec contract.ForgetReceipt
	if err := json.Unmarshal(fgtStRaw, &fgtStRec); err != nil || len(fgtStRec.Targets) != 1 || fgtStRec.Targets[0].ID != fgtAsset.Information.ID {
		t.Fatalf("Major 4 CLI failed: forget --status lost targets after migrate: err=%v out=%s", err, fgtStRaw)
	}
	fgtReplayRaw := runCLI("forget", "--data-dir", v1Dir, "--propose", "--id", "cli-v1-fgt", "--asset", fgtAsset.Information.ID+"@1")
	var fgtReplayRec contract.ForgetReceipt
	if err := json.Unmarshal(fgtReplayRaw, &fgtReplayRec); err != nil || len(fgtReplayRec.Targets) != 1 {
		t.Fatalf("Major 4 CLI failed: same-param forget --propose conflicted after migrate: err=%v out=%s", err, fgtReplayRaw)
	}

	// 3. R2 Blocker 1 & Blocker 2 on packaged EXE:
	// (a) v1 with different 512d vector space -> status reports format_upgrade+vector_space_rebuild -> migrate exits 0 -> read & rebuild both exit 0!
	diffSpaceDir := filepath.Join(releaseRoot, "r2-diff-space-v1")
	diffCreatedRaw := runCLI("create", "--data-dir", diffSpaceDir, "--content", "asset surviving v1 non-equivalent space migration")
	var diffCreated contract.MutationResult
	if err := json.Unmarshal(diffCreatedRaw, &diffCreated); err != nil {
		t.Fatal(err)
	}
	insDiff, err := boundedstore.InspectDeployment(ctx, diffSpaceDir)
	if err != nil {
		t.Fatal(err)
	}
	diffDBPath := filepath.Join(diffSpaceDir, "stores", insDiff.StoreID, "ownward.sqlite")
	{
		rawDB, oErr := sql.Open("sqlite", filepath.ToSlash(diffDBPath))
		if oErr != nil {
			t.Fatal(oErr)
		}
		if _, eErr := rawDB.Exec(`PRAGMA foreign_keys=OFF;
			UPDATE store_meta SET value=1 WHERE key='format';
			UPDATE generations SET space='emb_legacy_unrecognized_512d';
			UPDATE vector_delta SET space='emb_legacy_unrecognized_512d';
			UPDATE vector_blocks SET space='emb_legacy_unrecognized_512d';
			CREATE TABLE control_records(key TEXT PRIMARY KEY, revision INTEGER NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
			CREATE TABLE owner_drafts(id TEXT PRIMARY KEY, revision INTEGER NOT NULL, target TEXT NOT NULL DEFAULT '', target_revision INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
			CREATE TABLE upgrade_sessions(id TEXT PRIMARY KEY, target_store TEXT NOT NULL, phase TEXT NOT NULL) WITHOUT ROWID;
			PRAGMA foreign_keys=ON;
			PRAGMA wal_checkpoint(TRUNCATE);
		`); eErr != nil {
			_ = rawDB.Close()
			t.Fatal(eErr)
		}
		_ = rawDB.Close()
	}
	preStatusRaw := runCLI("status", "--data-dir", diffSpaceDir)
	if !bytes.Contains(preStatusRaw, []byte("format_upgrade")) || !bytes.Contains(preStatusRaw, []byte("vector_space_rebuild")) {
		t.Fatalf("expected format_upgrade and vector_space_rebuild in pre-migrate status, got: %s", preStatusRaw)
	}
	runCLI("migrate", "--data-dir", diffSpaceDir)
	readAfterMig := runCLI("read", "--data-dir", diffSpaceDir, "--id", diffCreated.Information.ID)
	if !bytes.Contains(readAfterMig, []byte("asset surviving v1 non-equivalent space migration")) {
		t.Fatalf("R2 Blocker 1 packaged CLI: read failed or lost content after space migrate: %s", readAfterMig)
	}
	runCLI("rebuild", "--data-dir", diffSpaceDir)

	// (b) R2 Blocker 2 packaged CLI: missing draft chunks rejected by export-drafts, truncated manifest rejected by migrate!
	corruptDraftDir := filepath.Join(releaseRoot, "r2-corrupt-draft-v1")
	runCLI("create", "--data-dir", corruptDraftDir, "--content", "live asset in corrupt draft store")
	insCD, err := boundedstore.InspectDeployment(ctx, corruptDraftDir)
	if err != nil {
		t.Fatal(err)
	}
	cdDBPath := filepath.Join(corruptDraftDir, "stores", insCD.StoreID, "ownward.sqlite")
	{
		rawDB, oErr := sql.Open("sqlite", filepath.ToSlash(cdDBPath))
		if oErr != nil {
			t.Fatal(oErr)
		}
		dBody := []byte("TWENTY_FIVE_BYTES_DRAFT!!")
		dSum := sha256.Sum256(dBody)
		dHex := hex.EncodeToString(dSum[:])
		if _, eErr := rawDB.Exec(`PRAGMA foreign_keys=OFF;
			UPDATE store_meta SET value=1 WHERE key='format';
			CREATE TABLE control_records(key TEXT PRIMARY KEY, revision INTEGER NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
			CREATE TABLE owner_drafts(id TEXT PRIMARY KEY, revision INTEGER NOT NULL, target TEXT NOT NULL DEFAULT '', target_revision INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
			CREATE TABLE upgrade_sessions(id TEXT PRIMARY KEY, target_store TEXT NOT NULL, phase TEXT NOT NULL) WITHOUT ROWID;
		`); eErr != nil {
			_ = rawDB.Close()
			t.Fatal(eErr)
		}
		if _, eErr := rawDB.Exec("INSERT INTO payloads(id,operation,state,content_bytes,details_bytes,digest) VALUES('cd-pl','op-cd','published',25,2,?)", dHex); eErr != nil {
			_ = rawDB.Close()
			t.Fatal(eErr)
		}
		// Intentionally omit part=0 chunk (missing chunk corruption)!
		if _, eErr := rawDB.Exec(`
			INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES('cd-pl',1,0,'{}');
			INSERT INTO owner_drafts VALUES('cd-draft-1',1,'',0,'general','2026-11-30T00:00:00Z','2026-11-30T00:00:00Z','cd-pl');
			PRAGMA foreign_keys=ON;
			PRAGMA wal_checkpoint(TRUNCATE);
		`); eErr != nil {
			_ = rawDB.Close()
			t.Fatal(eErr)
		}
		_ = rawDB.Close()
	}
	cdExportOut := filepath.Join(releaseRoot, "r2-cd-export")
	runCLIExpectFail("", nil, "export-drafts", "--data-dir", corruptDraftDir, "--output", cdExportOut)
	if _, statErr := os.Stat(cdDBPath); statErr != nil {
		t.Fatalf("corrupt draft source DB disappeared: %v", statErr)
	}

	// 4. R3 Blocker 1 & Blocker 2 on packaged EXE:
	// Prepare an M3-b cutpoint fixture with 20B content:
	r3Dir := filepath.Join(releaseRoot, "r3-m3b-cutpoint")
	r3CreateRaw := runCLI("create", "--data-dir", r3Dir, "--content", "EXACT_TWENTY_BYTES!!")
	var r3Created contract.MutationResult
	if err := json.Unmarshal(r3CreateRaw, &r3Created); err != nil {
		t.Fatal(err)
	}
	insR3, err := boundedstore.InspectDeployment(ctx, r3Dir)
	if err != nil {
		t.Fatal(err)
	}
	r3SrcDB := filepath.Join(r3Dir, "stores", insR3.StoreID, "ownward.sqlite")
	{
		rawDB, oErr := sql.Open("sqlite", filepath.ToSlash(r3SrcDB))
		if oErr != nil {
			t.Fatal(oErr)
		}
		if _, eErr := rawDB.Exec(`PRAGMA foreign_keys=OFF;
			UPDATE store_meta SET value=1 WHERE key='format';
			CREATE TABLE control_records(key TEXT PRIMARY KEY, revision INTEGER NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
			CREATE TABLE owner_drafts(id TEXT PRIMARY KEY, revision INTEGER NOT NULL, target TEXT NOT NULL DEFAULT '', target_revision INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
			CREATE TABLE upgrade_sessions(id TEXT PRIMARY KEY, target_store TEXT NOT NULL, phase TEXT NOT NULL) WITHOUT ROWID;
			PRAGMA foreign_keys=ON;
			PRAGMA wal_checkpoint(TRUNCATE);
		`); eErr != nil {
			_ = rawDB.Close()
			t.Fatal(eErr)
		}
		_ = rawDB.Close()
	}
	targetContract, err := assembly.CurrentDataContract(assembly.Collaborative)
	if err != nil {
		t.Fatal(err)
	}
	stopAtM3b := errors.New("stop-packaged-m3b")
	m3bPkgRes, err := boundedstore.MigrateDeployment(ctx, r3Dir, boundedstore.MigrateOptions{
		DataContract: targetContract,
		InitialControl: contract.ControlState{
			Schema:                 contract.ControlStateSchema,
			Revision:               1,
			ActiveComposition:      "pkg-r3",
			ActiveKernelGeneration: "pkg-r3",
		},
		AfterStep: func(step string) error {
			if step == "M3-b" {
				return stopAtM3b
			}
			return nil
		},
	})
	if !errors.Is(err, stopAtM3b) {
		t.Fatalf("expected stop-packaged-m3b, got %v", err)
	}
	r3TgtDB := filepath.Join(r3Dir, "stores", m3bPkgRes.TargetID, "ownward.sqlite")

	// (a) R3 Blocker 2 on packaged EXE: rename source ownward.sqlite -> renamed.sqlite -> packaged `migrate` MUST FAIL and preserve renamed.sqlite & migrate.json!
	r3RenamedSrc := filepath.Join(filepath.Dir(r3SrcDB), "renamed.sqlite")
	if err := os.Rename(r3SrcDB, r3RenamedSrc); err != nil {
		t.Fatal(err)
	}
	runCLIExpectFail("", nil, "migrate", "--data-dir", r3Dir)
	if _, statErr := os.Stat(r3RenamedSrc); statErr != nil {
		t.Fatalf("R3 Blocker 2 packaged CLI failed: renamed.sqlite deleted: %v", statErr)
	}
	if err := os.Rename(r3RenamedSrc, r3SrcDB); err != nil {
		t.Fatal(err)
	}

	// (b) R3 Blocker 1 on packaged EXE: delete 20B content_chunks in candidate at M3-b -> packaged `migrate` AND `read` MUST FAIL and preserve source & migrate.json!
	var savedChunk []byte
	var tgtPayload string
	{
		rawTgt, oErr := sql.Open("sqlite", filepath.ToSlash(r3TgtDB))
		if oErr != nil {
			t.Fatal(oErr)
		}
		if qErr := rawTgt.QueryRow("SELECT payload FROM assets WHERE id=?", r3Created.Information.ID).Scan(&tgtPayload); qErr != nil {
			_ = rawTgt.Close()
			t.Fatal(qErr)
		}
		if qErr := rawTgt.QueryRow("SELECT bytes FROM content_chunks WHERE payload=? AND part=0 AND ordinal=0", tgtPayload).Scan(&savedChunk); qErr != nil {
			_ = rawTgt.Close()
			t.Fatal(qErr)
		}
		if _, eErr := rawTgt.Exec("PRAGMA foreign_keys=OFF; DELETE FROM content_chunks WHERE payload=? AND part=0; PRAGMA wal_checkpoint(TRUNCATE);", tgtPayload); eErr != nil {
			_ = rawTgt.Close()
			t.Fatal(eErr)
		}
		_ = rawTgt.Close()
	}
	runCLIExpectFail("", nil, "migrate", "--data-dir", r3Dir)
	runCLIExpectFail("", nil, "read", "--data-dir", r3Dir, "--id", r3Created.Information.ID)
	if _, statErr := os.Stat(r3SrcDB); statErr != nil {
		t.Fatalf("R3 Blocker 1 packaged CLI failed: r3SrcDB deleted despite missing target chunk: %v", statErr)
	}

	// Restore target chunk -> packaged `migrate` exits 0 and packaged `read` returns exact 20B content!
	{
		rawTgt, oErr := sql.Open("sqlite", filepath.ToSlash(r3TgtDB))
		if oErr != nil {
			t.Fatal(oErr)
		}
		if _, eErr := rawTgt.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES(?,0,0,?); PRAGMA wal_checkpoint(TRUNCATE);", tgtPayload, savedChunk); eErr != nil {
			_ = rawTgt.Close()
			t.Fatal(eErr)
		}
		_ = rawTgt.Close()
	}
	runCLI("migrate", "--data-dir", r3Dir)
	r3ReadAfter := runCLI("read", "--data-dir", r3Dir, "--id", r3Created.Information.ID)
	if !bytes.Contains(r3ReadAfter, []byte("EXACT_TWENTY_BYTES!!")) {
		t.Fatalf("R3 packaged CLI positive control failed to read back 20B content: %s", r3ReadAfter)
	}

	// 5. R4 Regressions on packaged EXE (`read --include-original` part=1, empty `snapshots/` after `backup`, and M3-c half-issued reclaim ticket)!
	r4Dir := filepath.Join(releaseRoot, "r4-backup-snapshots-and-original")
	r4CreateRaw := runCLI("create", "--data-dir", r4Dir, "--content", "v1 original body", "--context", "env=alpha")
	var r4Created contract.MutationResult
	if err := json.Unmarshal(r4CreateRaw, &r4Created); err != nil {
		t.Fatal(err)
	}
	runCLI("update", "--data-dir", r4Dir, "--id", r4Created.Information.ID, "--revision", "1", "--keep-original", "--content", "v1 updated body", "--context", "env=alpha")
	r4BackupZip := filepath.Join(releaseRoot, "r4-pre-migrate-backup.zip")
	runCLI("backup", "--data-dir", r4Dir, "--output", r4BackupZip)
	insR4, err := boundedstore.InspectDeployment(ctx, r4Dir)
	if err != nil {
		t.Fatal(err)
	}
	// Confirm `backup` left an empty `snapshots/` directory inside stores/<source_id>/!
	r4SrcDir := filepath.Join(r4Dir, "stores", insR4.StoreID)
	if stInfo, stErr := os.Stat(filepath.Join(r4SrcDir, "snapshots")); stErr != nil || !stInfo.IsDir() {
		t.Fatalf("expected backup to leave snapshots/ dir in %s, got info=%v err=%v", r4SrcDir, stInfo, stErr)
	}
	r4SrcDB := filepath.Join(r4SrcDir, "ownward.sqlite")
	{
		rawDB, oErr := sql.Open("sqlite", filepath.ToSlash(r4SrcDB))
		if oErr != nil {
			t.Fatal(oErr)
		}
		if _, eErr := rawDB.Exec(`PRAGMA foreign_keys=OFF;
			UPDATE store_meta SET value=1 WHERE key='format';
			CREATE TABLE control_records(key TEXT PRIMARY KEY, revision INTEGER NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
			CREATE TABLE owner_drafts(id TEXT PRIMARY KEY, revision INTEGER NOT NULL, target TEXT NOT NULL DEFAULT '', target_revision INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
			CREATE TABLE upgrade_sessions(id TEXT PRIMARY KEY, target_store TEXT NOT NULL, phase TEXT NOT NULL) WITHOUT ROWID;
			PRAGMA foreign_keys=ON;
			PRAGMA wal_checkpoint(TRUNCATE);
		`); eErr != nil {
			_ = rawDB.Close()
			t.Fatal(eErr)
		}
		_ = rawDB.Close()
	}

	// Stop at M3-c, simulate BOTH missing original part=1 chunk AND half-issued `.ownward-reclaim-ticket`:
	stopAtM3cR4 := errors.New("stop-packaged-m3c-r4")
	m3cR4Res, err := boundedstore.MigrateDeployment(ctx, r4Dir, boundedstore.MigrateOptions{
		DataContract: targetContract,
		InitialControl: contract.ControlState{
			Schema:                 contract.ControlStateSchema,
			Revision:               1,
			ActiveComposition:      "pkg-r4",
			ActiveKernelGeneration: "pkg-r4",
		},
		AfterStep: func(step string) error {
			if step == "M3-c" {
				return stopAtM3cR4
			}
			return nil
		},
	})
	if !errors.Is(err, stopAtM3cR4) {
		t.Fatalf("expected stop-packaged-m3c-r4, got %v", err)
	}
	// Write a half-issued `.ownward-reclaim-ticket` in sourceDir while migrate.json still has SourceReclaimTicket == ""!
	halfTicketJSON := fmt.Sprintf(`{"source_id":%q,"target_id":%q,"ticket":"0123456789abcdef0123456789abcdef0123456789abcdef"}`,
		m3cR4Res.SourceID, m3cR4Res.TargetID)
	if err := os.WriteFile(filepath.Join(r4SrcDir, ".ownward-reclaim-ticket"), []byte(halfTicketJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// Delete retained original's part=1 chunk in candidate -> packaged `migrate` MUST FAIL and keep r4SrcDB!
	r4TgtDB := filepath.Join(r4Dir, "stores", m3cR4Res.TargetID, "ownward.sqlite")
	var savedOrigPart1 []byte
	var origPayloadID string
	{
		rawTgt, oErr := sql.Open("sqlite", filepath.ToSlash(r4TgtDB))
		if oErr != nil {
			t.Fatal(oErr)
		}
		if qErr := rawTgt.QueryRow("SELECT payload FROM asset_originals WHERE asset=?", r4Created.Information.ID).Scan(&origPayloadID); qErr != nil {
			_ = rawTgt.Close()
			t.Fatal(qErr)
		}
		if qErr := rawTgt.QueryRow("SELECT bytes FROM content_chunks WHERE payload=? AND part=1 AND ordinal=0", origPayloadID).Scan(&savedOrigPart1); qErr != nil {
			_ = rawTgt.Close()
			t.Fatal(qErr)
		}
		_, _ = rawTgt.Exec("PRAGMA foreign_keys=OFF")
		if _, eErr := rawTgt.Exec("DELETE FROM content_chunks WHERE payload=? AND part=1", origPayloadID); eErr != nil {
			_ = rawTgt.Close()
			t.Fatal(eErr)
		}
		_, _ = rawTgt.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
		_ = rawTgt.Close()
	}
	runCLIExpectFail("", nil, "migrate", "--data-dir", r4Dir)
	if _, statErr := os.Stat(r4SrcDB); statErr != nil {
		t.Fatalf("R4 Blocker 1 packaged CLI failed: source DB deleted despite missing original part=1 chunk: %v", statErr)
	}

	// Restore retained original's part=1 chunk -> packaged `migrate` (with both empty `snapshots/` AND half-issued `.ownward-reclaim-ticket`!) MUST exit 0, and `read --include-original` MUST return both updated & original metadata!
	{
		rawTgt, oErr := sql.Open("sqlite", filepath.ToSlash(r4TgtDB))
		if oErr != nil {
			t.Fatal(oErr)
		}
		if _, eErr := rawTgt.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES(?,1,0,?)", origPayloadID, savedOrigPart1); eErr != nil {
			_ = rawTgt.Close()
			t.Fatal(eErr)
		}
		_, _ = rawTgt.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
		_ = rawTgt.Close()
	}
	runCLI("migrate", "--data-dir", r4Dir)
	if _, statErr := os.Lstat(r4SrcDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected r4SrcDir (with empty snapshots/ + half-issued ticket) cleaned at M4, got %v", statErr)
	}
	r4ReadOrig := runCLI("read", "--data-dir", r4Dir, "--id", r4Created.Information.ID, "--include-original")
	if !bytes.Contains(r4ReadOrig, []byte("v1 original body")) || !bytes.Contains(r4ReadOrig, []byte("alpha")) {
		t.Fatalf("R4 packaged CLI `read --include-original` missing body or context: %s", r4ReadOrig)
	}

	// 6. R5 Regressions on packaged EXE (`rules` & `migrate` across all 4 scratch/mig-verify cases + empty split tables with control_records stopping forget)!
	// 6a) Case 1: Initialized v2 store (r4Dir), no ledger, unknown file in scratch/mig-verify/ -> `rules` exits 0 & keeps file!
	r5Unreg1 := filepath.Join(r4Dir, "scratch", "mig-verify", "unregistered.txt")
	if err := os.MkdirAll(filepath.Dir(r5Unreg1), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r5Unreg1, []byte("keep-r5-1"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLI("rules", "--data-dir", r4Dir)
	if got, rErr := os.ReadFile(r5Unreg1); rErr != nil || string(got) != "keep-r5-1" {
		t.Fatalf("R5 Blocker 1 packaged Case 1 failed: %v %q", rErr, string(got))
	}

	// 6b) Case 2: Never-initialized directory, no ledger, unknown file in scratch/mig-verify/ -> `migrate` exits 1 & keeps file!
	r5UninitDir := filepath.Join(releaseRoot, "r5-never-initialized")
	r5Unreg2 := filepath.Join(r5UninitDir, "scratch", "mig-verify", "unregistered-uninit.txt")
	if err := os.MkdirAll(filepath.Dir(r5Unreg2), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r5Unreg2, []byte("keep-r5-2"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLIExpectFail("", nil, "migrate", "--data-dir", r5UninitDir)
	if got, rErr := os.ReadFile(r5Unreg2); rErr != nil || string(got) != "keep-r5-2" {
		t.Fatalf("R5 Blocker 1 packaged Case 2 failed: %v %q", rErr, string(got))
	}

	// 6c) Case 3: Valid ledger with 1 registered copy + sibling unregistered.txt -> `rules` exits 0, cleans copy & ledger, keeps unregistered.txt!
	r5RegID := "abcdef0123456789abcdef0123456789abcdef0123456789"
	r5RegDir := filepath.Join(r4Dir, "scratch", "mig-verify", r5RegID)
	if err := os.MkdirAll(r5RegDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r5RegDir, "ownward.sqlite"), []byte("registered-copy"), 0o600); err != nil {
		t.Fatal(err)
	}
	r5LedgerPath := filepath.Join(r4Dir, "migrate-scratch.json")
	if err := os.WriteFile(r5LedgerPath, []byte(fmt.Sprintf(`{"schema":"ownward.migration-scratch/v1","copies":[%q]}`, r5RegID)), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLI("rules", "--data-dir", r4Dir)
	if _, statErr := os.Lstat(r5RegDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("R5 Blocker 1 packaged Case 3 failed: registered copy survived: %v", statErr)
	}
	if _, statErr := os.Lstat(r5LedgerPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("R5 Blocker 1 packaged Case 3 failed: ledger survived: %v", statErr)
	}
	if got, rErr := os.ReadFile(r5Unreg1); rErr != nil || string(got) != "keep-r5-1" {
		t.Fatalf("R5 Blocker 1 packaged Case 3 failed: sibling unregistered.txt deleted: %v %q", rErr, string(got))
	}

	// 6d) Case 4: Truncated ledger + unregistered.txt -> `rules` fails closed & preserves both!
	if err := os.WriteFile(r5LedgerPath, []byte(`{"schema":"ownward.migration-scratch/v1","copies":[`), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLIExpectFail("", nil, "rules", "--data-dir", r4Dir)
	if got, rErr := os.ReadFile(r5Unreg1); rErr != nil || string(got) != "keep-r5-1" {
		t.Fatalf("R5 Blocker 1 packaged Case 4 failed: unregistered.txt deleted: %v %q", rErr, string(got))
	}
	if _, statErr := os.Stat(r5LedgerPath); statErr != nil {
		t.Fatalf("R5 Blocker 1 packaged Case 4 failed: truncated ledger deleted: %v", statErr)
	}
	_ = os.Remove(r5LedgerPath)
	_ = os.Remove(r5Unreg1)

	// 6e) R5 Major 2 on packaged EXE: v1 store with empty authority_header + empty authority_items + control_records('authority') stopping forget -> `migrate` exits 0!
	r5CtrlDir := filepath.Join(releaseRoot, "r5-empty-split-tables-v1")
	r5CreateRaw := runCLI("create", "--data-dir", r5CtrlDir, "--content", "target of legacy stopping forget")
	var r5Created contract.MutationResult
	if err := json.Unmarshal(r5CreateRaw, &r5Created); err != nil {
		t.Fatal(err)
	}
	insR5, err := boundedstore.InspectDeployment(ctx, r5CtrlDir)
	if err != nil {
		t.Fatal(err)
	}
	r5DBPath := filepath.Join(r5CtrlDir, "stores", insR5.StoreID, "ownward.sqlite")
	{
		rawDB, oErr := sql.Open("sqlite", filepath.ToSlash(r5DBPath))
		if oErr != nil {
			t.Fatal(oErr)
		}
		var sysID string
		_ = rawDB.QueryRow("SELECT system FROM access_header WHERE singleton=1").Scan(&sysID)
		ctrlJSON, _ := json.Marshal(map[string]any{
			"schema":                   contract.UserControlStateSchema,
			"revision":                 2,
			"active_composition":       "pkg-v1",
			"active_kernel_generation": "pkg-v1",
			"information_control": map[string]any{
				"system_id":         sysID,
				"deletion_revision": 1,
				"operations": []map[string]any{
					{
						"request": map[string]any{
							"id":        "pkg-r5-stopping",
							"operation": "forget",
							"targets":   []contract.AssetVersion{{ID: r5Created.Information.ID, Revision: 1}},
						},
						"status": "stopping",
					},
				},
			},
		})
		ctrlSum := sha256.Sum256(ctrlJSON)
		ctrlHex := hex.EncodeToString(ctrlSum[:])
		for _, fn := range []func() error{
			func() error {
				_, e := rawDB.Exec(`PRAGMA foreign_keys=OFF;
					UPDATE store_meta SET value=1 WHERE key='format';
					CREATE TABLE control_records(key TEXT PRIMARY KEY, revision INTEGER NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
					CREATE TABLE authority_items(kind TEXT NOT NULL, id TEXT NOT NULL, sequence INTEGER NOT NULL, state TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY(kind,id)) WITHOUT ROWID;
					CREATE TABLE owner_drafts(id TEXT PRIMARY KEY, revision INTEGER NOT NULL, target TEXT NOT NULL DEFAULT '', target_revision INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
					CREATE TABLE upgrade_sessions(id TEXT PRIMARY KEY, target_store TEXT NOT NULL, phase TEXT NOT NULL) WITHOUT ROWID;
					DELETE FROM authority_header;
					DELETE FROM authority_items;`)
				return e
			},
			func() error {
				_, e := rawDB.Exec("INSERT INTO payloads(id,operation,state,content_bytes,details_bytes,digest) VALUES('r5-ctrl-pl','op-r5-ctrl','published',?,0,?)", len(ctrlJSON), ctrlHex)
				return e
			},
			func() error {
				_, e := rawDB.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES('r5-ctrl-pl',0,0,?)", ctrlJSON)
				return e
			},
			func() error {
				_, e := rawDB.Exec("INSERT INTO control_records(key,revision,payload) VALUES('authority',2,'r5-ctrl-pl')")
				return e
			},
			func() error {
				_, e := rawDB.Exec("PRAGMA foreign_keys=ON; PRAGMA wal_checkpoint(TRUNCATE);")
				return e
			},
		} {
			if eErr := fn(); eErr != nil {
				_ = rawDB.Close()
				t.Fatal(eErr)
			}
		}
		_ = rawDB.Close()
	}
	runCLI("migrate", "--data-dir", r5CtrlDir)
	r5FgtStatus := runCLI("forget", "--data-dir", r5CtrlDir, "--status", "pkg-r5-stopping")
	if !bytes.Contains(r5FgtStatus, []byte(r5Created.Information.ID)) {
		t.Fatalf("R5 Major 2 packaged CLI failed: migrated forget receipt missing target: %s", r5FgtStatus)
	}

	// 7. R6 Regressions on packaged EXE (parent regular files at `scratch/mig-verify` & `scratch`, `{}` storage.json on `migrate --abort`, and lossless `legacy_audit` fields)!
	// 7a) Regular file at `scratch/mig-verify` and `scratch` on initialized v2 store with valid ledger listing absent copy -> `rules` exits 0 & keeps regular file!
	r6AbsentID := "fedcba9876543210fedcba9876543210fedcba9876543210"
	r6LedgerBytes := []byte(fmt.Sprintf(`{"schema":"ownward.migration-scratch/v1","copies":[%q]}`, r6AbsentID))
	_ = os.MkdirAll(filepath.Join(r5CtrlDir, "scratch"), 0o700)
	r6MVFile := filepath.Join(r5CtrlDir, "scratch", "mig-verify")
	if err := os.WriteFile(r6MVFile, []byte("keep-regular-mv"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r5CtrlDir, "migrate-scratch.json"), r6LedgerBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	runCLI("rules", "--data-dir", r5CtrlDir)
	if got, rErr := os.ReadFile(r6MVFile); rErr != nil || string(got) != "keep-regular-mv" {
		t.Fatalf("R6 Blocker 1 packaged regular mig-verify deleted: %v %q", rErr, string(got))
	}
	_ = os.Remove(r6MVFile)
	_ = os.Remove(filepath.Join(r5CtrlDir, "scratch"))

	r6ScratchFile := filepath.Join(r5CtrlDir, "scratch")
	if err := os.WriteFile(r6ScratchFile, []byte("keep-regular-scratch"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r5CtrlDir, "migrate-scratch.json"), r6LedgerBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	// Because `<data-dir>/scratch` itself is a regular file, runtime assembly refuses `MkdirAll(scratch)` while preserving `r6ScratchFile` untouched!
	runCLIExpectFail("", nil, "rules", "--data-dir", r5CtrlDir)
	if got, rErr := os.ReadFile(r6ScratchFile); rErr != nil || string(got) != "keep-regular-scratch" {
		t.Fatalf("R6 Blocker 1 packaged regular scratch deleted: %v %q", rErr, string(got))
	}
	_ = os.Remove(r6ScratchFile)

	// 7b) Empty JSON object `{}` in `storage.json` -> `migrate --abort` AND `migrate` both exit 1 AND preserve registered copy + ledger!
	r6RegID := "00112233445566778899aabbccddeeff0011223344556677"
	r6RegCopy := filepath.Join(r5CtrlDir, "scratch", "mig-verify", r6RegID, "ownward.sqlite")
	if err := os.MkdirAll(filepath.Dir(r6RegCopy), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r6RegCopy, []byte("preserve-under-empty-ptr"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r5CtrlDir, "migrate-scratch.json"), []byte(fmt.Sprintf(`{"schema":"ownward.migration-scratch/v1","copies":[%q]}`, r6RegID)), 0o600); err != nil {
		t.Fatal(err)
	}
	savedR5Ptr, err := os.ReadFile(filepath.Join(r5CtrlDir, "storage.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r5CtrlDir, "storage.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLIExpectFail("", nil, "migrate", "--abort", "--data-dir", r5CtrlDir)
	runCLIExpectFail("", nil, "migrate", "--data-dir", r5CtrlDir)
	if _, statErr := os.Stat(r6RegCopy); statErr != nil {
		t.Fatalf("R6 Blocker 1 packaged `migrate --abort` deleted registered copy under `{}` pointer: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(r5CtrlDir, "migrate-scratch.json")); statErr != nil {
		t.Fatalf("R6 Blocker 1 packaged `migrate --abort` deleted ledger under `{}` pointer: %v", statErr)
	}
	_ = os.WriteFile(filepath.Join(r5CtrlDir, "storage.json"), savedR5Ptr, 0o600)
	runCLI("rules", "--data-dir", r5CtrlDir)

	// 7c) R6 Major 2 on packaged EXE: monolithic `control_records` with `requester`, `approver`, `approver_revision`, `affected` preserved in migrated v2 SQLite!
	r6AuditDir := filepath.Join(releaseRoot, "r6-monolithic-audit-v1")
	r6AuditCreateRaw := runCLI("create", "--data-dir", r6AuditDir, "--content", "asset with rich legacy forget audit")
	var r6AuditCreated contract.MutationResult
	if err := json.Unmarshal(r6AuditCreateRaw, &r6AuditCreated); err != nil {
		t.Fatal(err)
	}
	insR6, err := boundedstore.InspectDeployment(ctx, r6AuditDir)
	if err != nil {
		t.Fatal(err)
	}
	r6SrcDB := filepath.Join(r6AuditDir, "stores", insR6.StoreID, "ownward.sqlite")
	{
		rawDB, oErr := sql.Open("sqlite", filepath.ToSlash(r6SrcDB))
		if oErr != nil {
			t.Fatal(oErr)
		}
		var sysID string
		_ = rawDB.QueryRow("SELECT system FROM access_header WHERE singleton=1").Scan(&sysID)
		ctrlJSON, _ := json.Marshal(map[string]any{
			"schema":                   contract.UserControlStateSchema,
			"revision":                 2,
			"active_composition":       "pkg-r6",
			"active_kernel_generation": "pkg-r6",
			"information_control": map[string]any{
				"system_id":         sysID,
				"deletion_revision": 1,
				"operations": []map[string]any{
					{
						"requester":         "agent_zhixing",
						"approver":          "owner_console",
						"approver_revision": 9,
						"affected":          []string{r6AuditCreated.Information.ID},
						"request": map[string]any{
							"id":        "pkg-r6-rich-audit",
							"operation": "forget",
							"targets":   []contract.AssetVersion{{ID: r6AuditCreated.Information.ID, Revision: 1}},
						},
						"status": "stopping",
					},
				},
			},
		})
		ctrlSum := sha256.Sum256(ctrlJSON)
		ctrlHex := hex.EncodeToString(ctrlSum[:])
		for _, fn := range []func() error{
			func() error {
				_, e := rawDB.Exec(`PRAGMA foreign_keys=OFF;
					UPDATE store_meta SET value=1 WHERE key='format';
					CREATE TABLE control_records(key TEXT PRIMARY KEY, revision INTEGER NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
					CREATE TABLE owner_drafts(id TEXT PRIMARY KEY, revision INTEGER NOT NULL, target TEXT NOT NULL DEFAULT '', target_revision INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
					CREATE TABLE upgrade_sessions(id TEXT PRIMARY KEY, target_store TEXT NOT NULL, phase TEXT NOT NULL) WITHOUT ROWID;
					DROP TABLE IF EXISTS authority_header;
					DROP TABLE IF EXISTS authority_items;`)
				return e
			},
			func() error {
				_, e := rawDB.Exec("INSERT INTO payloads(id,operation,state,content_bytes,details_bytes,digest) VALUES('r6-ctrl-pl','op-r6-ctrl','published',?,0,?)", len(ctrlJSON), ctrlHex)
				return e
			},
			func() error {
				_, e := rawDB.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES('r6-ctrl-pl',0,0,?)", ctrlJSON)
				return e
			},
			func() error {
				_, e := rawDB.Exec("INSERT INTO control_records(key,revision,payload) VALUES('authority',2,'r6-ctrl-pl')")
				return e
			},
			func() error {
				_, e := rawDB.Exec("PRAGMA foreign_keys=ON; PRAGMA wal_checkpoint(TRUNCATE);")
				return e
			},
		} {
			if eErr := fn(); eErr != nil {
				_ = rawDB.Close()
				t.Fatal(eErr)
			}
		}
		_ = rawDB.Close()
	}
	runCLI("migrate", "--data-dir", r6AuditDir)
	insR6After, err := boundedstore.InspectDeployment(ctx, r6AuditDir)
	if err != nil {
		t.Fatal(err)
	}
	{
		rawAfter, oErr := sql.Open("sqlite", filepath.ToSlash(filepath.Join(r6AuditDir, "stores", insR6After.StoreID, "ownward.sqlite")))
		if oErr != nil {
			t.Fatal(oErr)
		}
		var reqJSON []byte
		if qErr := rawAfter.QueryRow("SELECT request_json FROM forget_operations WHERE id='pkg-r6-rich-audit'").Scan(&reqJSON); qErr != nil {
			_ = rawAfter.Close()
			t.Fatal(qErr)
		}
		_ = rawAfter.Close()
		for _, field := range []string{"agent_zhixing", "owner_console", "approver_revision", "affected"} {
			if !bytes.Contains(reqJSON, []byte(field)) {
				t.Fatalf("R6 Major 2 packaged CLI dropped field %q from request_json: %s", field, reqJSON)
			}
		}
	}

	// 8. R7 Regressions on packaged EXE: truncated closing `}` in committed `authority_items` (`cleaning` + `declined`) vs complete JSON controls!
	prepareR7SplitFixture := func(name, status string, withUnderlying bool, truncate bool) (string, string, string) {
		dir := filepath.Join(releaseRoot, name)
		createOut := runCLI("create", "--data-dir", dir, "--content", "r7 asset "+name)
		var cr contract.MutationResult
		if err := json.Unmarshal(createOut, &cr); err != nil {
			t.Fatal(err)
		}
		ins, err := boundedstore.InspectDeployment(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		srcDB := filepath.Join(dir, "stores", ins.StoreID, "ownward.sqlite")
		opID := "pkg-r7-" + name
		fullAudit, _ := json.Marshal(map[string]any{
			"requester":         "agent_pkg_r7",
			"approver":          "owner_pkg_r7",
			"approver_revision": 3,
			"request": map[string]any{
				"id":        opID,
				"operation": "forget",
				"targets":   []contract.AssetVersion{{ID: cr.Information.ID, Revision: 1}},
			},
			"status": status,
		})
		stored := fullAudit
		if truncate {
			stored = fullAudit[:len(fullAudit)-1]
		}
		rawDB, oErr := sql.Open("sqlite", filepath.ToSlash(srcDB))
		if oErr != nil {
			t.Fatal(oErr)
		}
		steps := []func() error{
			func() error {
				_, e := rawDB.Exec(`PRAGMA foreign_keys=OFF;
					UPDATE store_meta SET value=1 WHERE key='format';
					CREATE TABLE control_records(key TEXT PRIMARY KEY, revision INTEGER NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
					CREATE TABLE authority_items(kind TEXT NOT NULL, id TEXT NOT NULL, sequence INTEGER NOT NULL, state TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY(kind,id)) WITHOUT ROWID;
					CREATE TABLE owner_drafts(id TEXT PRIMARY KEY, revision INTEGER NOT NULL, target TEXT NOT NULL DEFAULT '', target_revision INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
					CREATE TABLE upgrade_sessions(id TEXT PRIMARY KEY, target_store TEXT NOT NULL, phase TEXT NOT NULL) WITHOUT ROWID;
					DROP VIEW IF EXISTS live_assets;
					DROP TABLE IF EXISTS forget_targets;
					DROP TABLE IF EXISTS forget_operations;
					CREATE TABLE forget_operations(id TEXT PRIMARY KEY, principal TEXT NOT NULL, digest TEXT NOT NULL, state TEXT NOT NULL, targets INTEGER NOT NULL DEFAULT 0, terms INTEGER NOT NULL DEFAULT 0) WITHOUT ROWID;
					CREATE TABLE forget_targets(operation TEXT NOT NULL REFERENCES forget_operations(id), asset TEXT NOT NULL, revision INTEGER NOT NULL, PRIMARY KEY(operation,asset)) WITHOUT ROWID;
					CREATE VIEW live_assets AS SELECT a.* FROM assets a WHERE a.deleted=0 AND NOT EXISTS(SELECT 1 FROM forget_targets t JOIN forget_operations f ON f.id=t.operation WHERE t.asset=a.id AND f.state!='staging');`)
				return e
			},
			func() error {
				_, e := rawDB.Exec("INSERT INTO authority_items VALUES('operations',?,1,?,?)", opID, status, stored)
				return e
			},
		}
		if withUnderlying {
			steps = append(steps,
				func() error {
					_, e := rawDB.Exec("UPDATE access_header SET deletion_epoch=1 WHERE singleton=1")
					return e
				},
				func() error {
					_, e := rawDB.Exec("INSERT INTO forget_operations(id,principal,digest,state,targets,terms) VALUES(?,'owner-v1','','cleaning',1,1)", opID)
					return e
				},
				func() error {
					_, e := rawDB.Exec("INSERT INTO forget_targets(operation,asset,revision) VALUES(?,?,1)", opID, cr.Information.ID)
					return e
				},
			)
		}
		steps = append(steps, func() error {
			_, e := rawDB.Exec("PRAGMA foreign_keys=ON; PRAGMA wal_checkpoint(TRUNCATE);")
			return e
		})
		for _, fn := range steps {
			if eErr := fn(); eErr != nil {
				_ = rawDB.Close()
				t.Fatal(eErr)
			}
		}
		_ = rawDB.Close()
		return dir, ins.StoreID, opID
	}

	// 8a) Truncated `cleaning` -> `migrate` exits 1, active pointer stays on sourceID, source DB preserved!
	r7CleanTruncDir, r7CleanTruncSrcID, _ := prepareR7SplitFixture("clean-trunc", "cleaning", true, true)
	runCLIExpectFail("", nil, "migrate", "--data-dir", r7CleanTruncDir)
	if ptrRaw, _ := os.ReadFile(filepath.Join(r7CleanTruncDir, "storage.json")); !bytes.Contains(ptrRaw, []byte(r7CleanTruncSrcID)) {
		t.Fatalf("R7 cleaning truncated changed storage.json: %s", ptrRaw)
	}
	if _, stErr := os.Stat(filepath.Join(r7CleanTruncDir, "stores", r7CleanTruncSrcID, "ownward.sqlite")); stErr != nil {
		t.Fatalf("R7 cleaning truncated deleted source DB: %v", stErr)
	}

	// 8b) Intact `cleaning` control -> `migrate` exits 0, `forget --status` works, `legacy_audit` retained!
	r7CleanOKDir, _, r7CleanOKOp := prepareR7SplitFixture("clean-ok", "cleaning", true, false)
	runCLI("migrate", "--data-dir", r7CleanOKDir)
	r7CleanSt := runCLI("forget", "--data-dir", r7CleanOKDir, "--status", r7CleanOKOp)
	if !bytes.Contains(r7CleanSt, []byte(r7CleanOKOp)) {
		t.Fatalf("R7 cleaning intact status failed: %s", r7CleanSt)
	}

	// 8c) Truncated `declined` -> `migrate` exits 1, active pointer stays on sourceID, source DB preserved!
	r7DecTruncDir, r7DecTruncSrcID, _ := prepareR7SplitFixture("dec-trunc", "declined", false, true)
	runCLIExpectFail("", nil, "migrate", "--data-dir", r7DecTruncDir)
	if ptrRaw, _ := os.ReadFile(filepath.Join(r7DecTruncDir, "storage.json")); !bytes.Contains(ptrRaw, []byte(r7DecTruncSrcID)) {
		t.Fatalf("R7 declined truncated changed storage.json: %s", ptrRaw)
	}
	if _, stErr := os.Stat(filepath.Join(r7DecTruncDir, "stores", r7DecTruncSrcID, "ownward.sqlite")); stErr != nil {
		t.Fatalf("R7 declined truncated deleted source DB: %v", stErr)
	}

	// 8d) Intact `declined` control -> `migrate` exits 0, `forget --status` returns `declined`!
	r7DecOKDir, _, r7DecOKOp := prepareR7SplitFixture("dec-ok", "declined", false, false)
	runCLI("migrate", "--data-dir", r7DecOKDir)
	r7DecSt := runCLI("forget", "--data-dir", r7DecOKDir, "--status", r7DecOKOp)
	if !bytes.Contains(r7DecSt, []byte(`"declined"`)) {
		t.Fatalf("R7 declined intact status expected declined, got: %s", r7DecSt)
	}

	// 9. R8 Regressions on packaged EXE:
	// 9a) `approved` on revision 1 followed by user `update` to revision 2 -> `migrate` + `maintain` MUST preserve revision 2 readable AND report `declined` on old op!
	r8Rev2Dir := filepath.Join(releaseRoot, "r8-approved-rev2")
	r8CreateOut := runCLI("create", "--data-dir", r8Rev2Dir, "--content", "r8 initial revision 1")
	var r8Created contract.MutationResult
	if err := json.Unmarshal(r8CreateOut, &r8Created); err != nil {
		t.Fatal(err)
	}
	runCLI("update", "--data-dir", r8Rev2Dir, "--id", r8Created.Information.ID, "--revision", "1", "--content", "r8 user updated revision 2")
	insR8Rev2, err := boundedstore.InspectDeployment(ctx, r8Rev2Dir)
	if err != nil {
		t.Fatal(err)
	}
	{
		rawDB, oErr := sql.Open("sqlite", filepath.ToSlash(filepath.Join(r8Rev2Dir, "stores", insR8Rev2.StoreID, "ownward.sqlite")))
		if oErr != nil {
			t.Fatal(oErr)
		}
		opJSON, _ := json.Marshal(map[string]any{
			"requester":         "owner-pkg-r8",
			"approver":          "owner-pkg-r8",
			"approver_revision": 1,
			"request": map[string]any{
				"id":        "pkg-r8-approved-rev1",
				"operation": "forget",
				"targets":   []contract.AssetVersion{{ID: r8Created.Information.ID, Revision: 1}},
			},
			"status": "approved",
		})
		prJSON, _ := json.Marshal(map[string]any{
			"id":          "owner-pkg-r8",
			"revision":    1,
			"permissions": []contract.Permission{contract.ReadPermission, contract.MaintainPermission, contract.ManagePermission},
		})
		for _, fn := range []func() error{
			func() error {
				_, e := rawDB.Exec(`PRAGMA foreign_keys=OFF;
					UPDATE store_meta SET value=1 WHERE key='format';
					CREATE TABLE control_records(key TEXT PRIMARY KEY, revision INTEGER NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
					CREATE TABLE access_principals(id TEXT PRIMARY KEY, revision INTEGER NOT NULL, credential TEXT NOT NULL UNIQUE, permissions INTEGER NOT NULL) WITHOUT ROWID;
					CREATE TABLE authority_items(kind TEXT NOT NULL, id TEXT NOT NULL, sequence INTEGER NOT NULL, state TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY(kind,id)) WITHOUT ROWID;
					CREATE TABLE owner_drafts(id TEXT PRIMARY KEY, revision INTEGER NOT NULL, target TEXT NOT NULL DEFAULT '', target_revision INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
					CREATE TABLE upgrade_sessions(id TEXT PRIMARY KEY, target_store TEXT NOT NULL, phase TEXT NOT NULL) WITHOUT ROWID;`)
				return e
			},
			func() error {
				_, e := rawDB.Exec("INSERT INTO access_principals VALUES('owner-pkg-r8',1,'cred-owner-r8',7)")
				return e
			},
			func() error {
				_, e := rawDB.Exec("INSERT INTO authority_items VALUES('principals','owner-pkg-r8',1,'',?)", prJSON)
				return e
			},
			func() error {
				_, e := rawDB.Exec("INSERT INTO authority_items VALUES('operations','pkg-r8-approved-rev1',1,'approved',?)", opJSON)
				return e
			},
			func() error {
				_, e := rawDB.Exec("PRAGMA foreign_keys=ON; PRAGMA wal_checkpoint(TRUNCATE);")
				return e
			},
		} {
			if eErr := fn(); eErr != nil {
				_ = rawDB.Close()
				t.Fatal(eErr)
			}
		}
		_ = rawDB.Close()
	}
	runCLI("migrate", "--data-dir", r8Rev2Dir)
	runCLI("maintain", "--data-dir", r8Rev2Dir)
	r8ReadAfter := runCLI("read", "--data-dir", r8Rev2Dir, "--id", r8Created.Information.ID)
	if !bytes.Contains(r8ReadAfter, []byte("r8 user updated revision 2")) {
		t.Fatalf("R8 Blocker 1 packaged CLI erased or corrupted revision 2: %s", r8ReadAfter)
	}
	r8FgtStatus := runCLI("forget", "--data-dir", r8Rev2Dir, "--status", "pkg-r8-approved-rev1")
	if !bytes.Contains(r8FgtStatus, []byte(`"declined"`)) {
		t.Fatalf("R8 Blocker 1 packaged CLI expected declined receipt for superseded approval, got: %s", r8FgtStatus)
	}

	// 9b) Explicit `operation="forget"` with `targets=[]` (`cleaning` & `declined`) -> `migrate` exits 1, source DB + pointer + manifest untouched!
	for _, stMode := range []string{"cleaning", "declined"} {
		r8EmptyDir := filepath.Join(releaseRoot, "r8-empty-targets-"+stMode)
		runCLI("create", "--data-dir", r8EmptyDir, "--content", "r8 empty targets "+stMode)
		insEmpty, iErr := boundedstore.InspectDeployment(ctx, r8EmptyDir)
		if iErr != nil {
			t.Fatal(iErr)
		}
		emptySrcDB := filepath.Join(r8EmptyDir, "stores", insEmpty.StoreID, "ownward.sqlite")
		{
			rawDB, oErr := sql.Open("sqlite", filepath.ToSlash(emptySrcDB))
			if oErr != nil {
				t.Fatal(oErr)
			}
			badOp, _ := json.Marshal(map[string]any{
				"requester": "agent-pkg-r8",
				"request": map[string]any{
					"id":        "pkg-r8-empty-" + stMode,
					"operation": "forget",
					"targets":   []contract.AssetVersion{},
				},
				"status": stMode,
			})
			for _, fn := range []func() error{
				func() error {
					_, e := rawDB.Exec(`PRAGMA foreign_keys=OFF;
						UPDATE store_meta SET value=1 WHERE key='format';
						CREATE TABLE control_records(key TEXT PRIMARY KEY, revision INTEGER NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
						CREATE TABLE authority_items(kind TEXT NOT NULL, id TEXT NOT NULL, sequence INTEGER NOT NULL, state TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY(kind,id)) WITHOUT ROWID;
						CREATE TABLE owner_drafts(id TEXT PRIMARY KEY, revision INTEGER NOT NULL, target TEXT NOT NULL DEFAULT '', target_revision INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
						CREATE TABLE upgrade_sessions(id TEXT PRIMARY KEY, target_store TEXT NOT NULL, phase TEXT NOT NULL) WITHOUT ROWID;`)
					return e
				},
				func() error {
					_, e := rawDB.Exec("INSERT INTO authority_items VALUES('operations',?,1,?,?)", "pkg-r8-empty-"+stMode, stMode, badOp)
					return e
				},
				func() error {
					_, e := rawDB.Exec("PRAGMA foreign_keys=ON; PRAGMA wal_checkpoint(TRUNCATE);")
					return e
				},
			} {
				if eErr := fn(); eErr != nil {
					_ = rawDB.Close()
					t.Fatal(eErr)
				}
			}
			_ = rawDB.Close()
		}
		ptrBefore, _ := os.ReadFile(filepath.Join(r8EmptyDir, "storage.json"))
		manBefore, _ := os.ReadFile(filepath.Join(r8EmptyDir, "assets", "manifest.json"))
		dbBefore, _ := os.ReadFile(emptySrcDB)
		runCLIExpectFail("目标范围无效", nil, "migrate", "--data-dir", r8EmptyDir)
		ptrAfter, _ := os.ReadFile(filepath.Join(r8EmptyDir, "storage.json"))
		manAfter, _ := os.ReadFile(filepath.Join(r8EmptyDir, "assets", "manifest.json"))
		dbAfter, _ := os.ReadFile(emptySrcDB)
		if !bytes.Equal(ptrBefore, ptrAfter) || !bytes.Equal(manBefore, manAfter) || !bytes.Equal(dbBefore, dbAfter) {
			t.Fatalf("R8 Major 2 packaged CLI (%s) mutated source DB, storage.json, or manifest.json!", stMode)
		}
	}

	// 10. R9 Regressions on packaged EXE:
	// (a) `request.targets=[]` + `targets=[B@1]`, (b) `request.targets=[A@1]` + `targets=[]`,
	// and (c) underlying `forget_operations(targets=0)` with 1 `forget_targets` row MUST exit 1 with unchanged SHA-256;
	// (d) top-level-only `targets=[B@1]` and consistent dual-list controls MUST exit 0!
	for _, tc := range []struct {
		name               string
		opID               string
		rowState           string
		makeJSON           func(aid string) string
		underlyingDeclared int
		wantPass           bool
	}{
		{
			name:     "r9-req-empty-top-one",
			opID:     "pkg-r9-req-empty",
			rowState: "declined",
			makeJSON: func(aid string) string {
				return fmt.Sprintf(`{"requester":"agent-r9","targets":[{"id":%q,"revision":1}],"request":{"id":"pkg-r9-req-empty","operation":"forget","targets":[]},"status":"declined"}`, aid)
			},
			underlyingDeclared: -1,
			wantPass:           false,
		},
		{
			name:     "r9-req-one-top-empty",
			opID:     "pkg-r9-top-empty",
			rowState: "declined",
			makeJSON: func(aid string) string {
				return fmt.Sprintf(`{"requester":"agent-r9","targets":[],"request":{"id":"pkg-r9-top-empty","operation":"forget","targets":[{"id":%q,"revision":1}]},"status":"declined"}`, aid)
			},
			underlyingDeclared: -1,
			wantPass:           false,
		},
		{
			name:     "r9-underlying-zero-declared",
			opID:     "pkg-r9-zero-decl",
			rowState: "cleaning",
			makeJSON: func(aid string) string {
				return fmt.Sprintf(`{"requester":"owner-r9","request":{"id":"pkg-r9-zero-decl","operation":"forget","targets":[{"id":%q,"revision":1}]},"status":"cleaning"}`, aid)
			},
			underlyingDeclared: 0,
			wantPass:           false,
		},
		{
			name:     "r9-top-only-ok",
			opID:     "pkg-r9-top-ok",
			rowState: "declined",
			makeJSON: func(aid string) string {
				return fmt.Sprintf(`{"id":"pkg-r9-top-ok","targets":[{"id":%q,"revision":1}],"status":"declined"}`, aid)
			},
			underlyingDeclared: -1,
			wantPass:           true,
		},
		{
			name:     "r9-both-equal-ok",
			opID:     "pkg-r9-both-ok",
			rowState: "declined",
			makeJSON: func(aid string) string {
				return fmt.Sprintf(`{"id":"pkg-r9-both-ok","targets":[{"id":%q,"revision":1}],"request":{"id":"pkg-r9-both-ok","operation":"forget","targets":[{"id":%q,"revision":1}]},"status":"declined"}`, aid, aid)
			},
			underlyingDeclared: -1,
			wantPass:           true,
		},
	} {
		dir := filepath.Join(releaseRoot, tc.name)
		crOut := runCLI("create", "--data-dir", dir, "--content", "r9 packaged asset "+tc.name)
		var cr contract.MutationResult
		if err := json.Unmarshal(crOut, &cr); err != nil {
			t.Fatal(err)
		}
		ins, err := boundedstore.InspectDeployment(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		srcDB := filepath.Join(dir, "stores", ins.StoreID, "ownward.sqlite")
		rawDB, oErr := sql.Open("sqlite", filepath.ToSlash(srcDB))
		if oErr != nil {
			t.Fatal(oErr)
		}
		steps := []func() error{
			func() error {
				_, e := rawDB.Exec(`PRAGMA foreign_keys=OFF;
					UPDATE store_meta SET value=1 WHERE key='format';
					CREATE TABLE control_records(key TEXT PRIMARY KEY, revision INTEGER NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
					CREATE TABLE authority_items(kind TEXT NOT NULL, id TEXT NOT NULL, sequence INTEGER NOT NULL, state TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY(kind,id)) WITHOUT ROWID;
					CREATE TABLE owner_drafts(id TEXT PRIMARY KEY, revision INTEGER NOT NULL, target TEXT NOT NULL DEFAULT '', target_revision INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
					CREATE TABLE upgrade_sessions(id TEXT PRIMARY KEY, target_store TEXT NOT NULL, phase TEXT NOT NULL) WITHOUT ROWID;
					DROP VIEW IF EXISTS live_assets;
					DROP TABLE IF EXISTS forget_targets;
					DROP TABLE IF EXISTS forget_operations;
					CREATE TABLE forget_operations(id TEXT PRIMARY KEY, principal TEXT NOT NULL, digest TEXT NOT NULL, state TEXT NOT NULL, targets INTEGER NOT NULL DEFAULT 0, terms INTEGER NOT NULL DEFAULT 0) WITHOUT ROWID;
					CREATE TABLE forget_targets(operation TEXT NOT NULL REFERENCES forget_operations(id), asset TEXT NOT NULL, revision INTEGER NOT NULL, PRIMARY KEY(operation,asset)) WITHOUT ROWID;
					CREATE VIEW live_assets AS SELECT a.* FROM assets a WHERE a.deleted=0 AND NOT EXISTS(SELECT 1 FROM forget_targets t JOIN forget_operations f ON f.id=t.operation WHERE t.asset=a.id AND f.state!='staging');`)
				return e
			},
			func() error {
				_, e := rawDB.Exec("INSERT INTO authority_items VALUES('operations',?,1,?,?)", tc.opID, tc.rowState, []byte(tc.makeJSON(cr.Information.ID)))
				return e
			},
		}
		if tc.underlyingDeclared >= 0 {
			steps = append(steps,
				func() error {
					_, e := rawDB.Exec("UPDATE access_header SET deletion_epoch=1 WHERE singleton=1")
					return e
				},
				func() error {
					_, e := rawDB.Exec("INSERT INTO forget_operations(id,principal,digest,state,targets,terms) VALUES(?,'owner-r9','','cleaning',?,1)", tc.opID, tc.underlyingDeclared)
					return e
				},
				func() error {
					_, e := rawDB.Exec("INSERT INTO forget_targets(operation,asset,revision) VALUES(?,?,1)", tc.opID, cr.Information.ID)
					return e
				},
			)
		}
		steps = append(steps, func() error {
			_, e := rawDB.Exec("PRAGMA foreign_keys=ON; PRAGMA wal_checkpoint(TRUNCATE);")
			return e
		})
		for _, fn := range steps {
			if eErr := fn(); eErr != nil {
				_ = rawDB.Close()
				t.Fatal(eErr)
			}
		}
		_ = rawDB.Close()

		if tc.wantPass {
			runCLI("migrate", "--data-dir", dir)
			stOut := runCLI("forget", "--data-dir", dir, "--status", tc.opID)
			if !bytes.Contains(stOut, []byte(cr.Information.ID)) {
				t.Fatalf("R9 positive control %s missing target in status: %s", tc.name, stOut)
			}
		} else {
			ptrBefore, _ := os.ReadFile(filepath.Join(dir, "storage.json"))
			manBefore, _ := os.ReadFile(filepath.Join(dir, "assets", "manifest.json"))
			dbBefore, _ := os.ReadFile(srcDB)
			runCLIExpectFail("", nil, "migrate", "--data-dir", dir)
			ptrAfter, _ := os.ReadFile(filepath.Join(dir, "storage.json"))
			manAfter, _ := os.ReadFile(filepath.Join(dir, "assets", "manifest.json"))
			dbAfter, _ := os.ReadFile(srcDB)
			if !bytes.Equal(ptrBefore, ptrAfter) || !bytes.Equal(manBefore, manAfter) || !bytes.Equal(dbBefore, dbAfter) {
				t.Fatalf("R9 reject case %s mutated source DB, storage.json, or manifest.json!", tc.name)
			}
		}
	}
}

func runMCPConnectForTest(ctx context.Context, cmd *exec.Cmd) (*mcp.ClientSession, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: "unit1-conpty-test", Version: "1"}, nil)
	return client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
}

func waitForFileAbsent(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("file %s still present after %s", path, timeout)
}
