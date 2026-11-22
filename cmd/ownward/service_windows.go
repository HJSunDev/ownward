//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unsafe"

	"github.com/HJSunDev/ownward/internal/adapter/remote"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

func installOSService(s installation) error {
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	return installOrUpgradeOSService(s, binary, false, true)
}

func upgradeOSService(s installation, binary string) error {
	if strings.TrimSpace(binary) == "" {
		var err error
		binary, err = os.Executable()
		if err != nil {
			return err
		}
	}
	return installOrUpgradeOSService(s, binary, true, true)
}

func configureOSServiceBinary(s installation, binary string) error {
	if strings.TrimSpace(binary) == "" {
		return errors.New("缺少系统服务可执行路径，无法更新服务配置")
	}
	return installOrUpgradeOSService(s, binary, true, false)
}

func snapshotFromWinServiceState(exists bool, state svc.State, configuredExe string, pid uint32, liveExe string) managedServiceSnapshot {
	if !exists {
		return managedServiceSnapshot{Exists: false, State: managedServiceStateStopped}
	}
	var ms managedServiceState
	switch state {
	case svc.Stopped:
		ms = managedServiceStateStopped
	case svc.StartPending:
		ms = managedServiceStateStartPending
	case svc.StopPending:
		ms = managedServiceStateStopPending
	case svc.Running:
		ms = managedServiceStateRunning
	default:
		ms = managedServiceStateOther
	}
	return managedServiceSnapshot{
		Exists:         true,
		WasRunning:     state == svc.Running || state == svc.StartPending,
		State:          ms,
		Executable:     configuredExe,
		PID:            int(pid),
		LiveExecutable: strings.TrimSpace(liveExe),
	}
}

func queryServiceStatusProcess(service *mgr.Service) (windows.SERVICE_STATUS_PROCESS, error) {
	var ssp windows.SERVICE_STATUS_PROCESS
	var needed uint32
	err := windows.QueryServiceStatusEx(
		service.Handle,
		windows.SC_STATUS_PROCESS_INFO,
		(*byte)(unsafe.Pointer(&ssp)),
		uint32(unsafe.Sizeof(ssp)),
		&needed,
	)
	return ssp, err
}

func stopServiceHandle(service *mgr.Service, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	stopSent := false
	for time.Now().Before(deadline) {
		ssp, err := queryServiceStatusProcess(service)
		if err != nil {
			return err
		}
		state := svc.State(ssp.CurrentState)
		if state == svc.Stopped {
			return nil
		}
		if state == svc.StopPending || state == svc.StartPending {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		if !stopSent {
			if _, err := service.Control(svc.Stop); err != nil {
				if errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
					return nil
				}
				if errors.Is(err, windows.ERROR_SERVICE_CANNOT_ACCEPT_CTRL) {
					time.Sleep(100 * time.Millisecond)
					continue
				}
				return err
			}
			stopSent = true
		}
		time.Sleep(100 * time.Millisecond)
	}
	if ssp, err := queryServiceStatusProcess(service); err == nil && svc.State(ssp.CurrentState) == svc.Stopped {
		return nil
	}
	return errors.New("等待系统服务安全停止超时")
}

func inspectOSService(s installation) (managedServiceSnapshot, error) {
	manager, err := mgr.Connect()
	if err != nil {
		return managedServiceSnapshot{}, errors.New("检查系统服务需要部署主机管理员授权")
	}
	defer manager.Disconnect()
	service, err := manager.OpenService(s.Name)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return snapshotFromWinServiceState(false, svc.Stopped, "", 0, ""), nil
	}
	if err != nil {
		return managedServiceSnapshot{}, err
	}
	defer service.Close()
	cfg, err := service.Config()
	if err != nil || !isOwnwardServiceForRoot(cfg.BinaryPathName, s.Root) {
		return managedServiceSnapshot{}, errors.New("同名系统服务不属于此安装，拒绝升级")
	}
	ssp, err := queryServiceStatusProcess(service)
	if err != nil {
		return managedServiceSnapshot{}, err
	}
	liveExe := ""
	if ssp.ProcessId != 0 {
		if resolved, pErr := processExecutablePath(int(ssp.ProcessId)); pErr == nil {
			liveExe = resolved
		}
	}
	return snapshotFromWinServiceState(true, svc.State(ssp.CurrentState), parseServiceExecutable(cfg.BinaryPathName), ssp.ProcessId, liveExe), nil
}

func stopOSService(s installation) error {
	manager, err := mgr.Connect()
	if err != nil {
		return errors.New("停止系统服务需要部署主机管理员授权")
	}
	defer manager.Disconnect()
	service, err := manager.OpenService(s.Name)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return nil
	}
	if err != nil {
		return err
	}
	defer service.Close()
	cfg, err := service.Config()
	if err != nil || !isOwnwardServiceForRoot(cfg.BinaryPathName, s.Root) {
		return errors.New("同名系统服务不属于此安装，拒绝停止")
	}
	return stopServiceHandle(service, 30*time.Second)
}

func isOwnwardServiceForRoot(cmdLine, root string) bool {
	suffix := windows.ComposeCommandLine([]string{"service-run", "--data-dir", root})
	return strings.HasSuffix(strings.TrimSpace(cmdLine), suffix)
}

func installOrUpgradeOSService(s installation, binary string, allowBinaryUpdate, startService bool) error {
	manager, err := mgr.Connect()
	if err != nil {
		return errors.New("安装系统服务需要部署主机管理员授权")
	}
	defer manager.Disconnect()
	service, err := manager.CreateService(s.Name, binary, mgr.Config{DisplayName: "Ownward", Description: "用户持有的信息体系", StartType: mgr.StartAutomatic}, "service-run", "--data-dir", s.Root)
	if errors.Is(err, windows.ERROR_SERVICE_EXISTS) {
		service, err = manager.OpenService(s.Name)
		if err != nil {
			return err
		}
		config, configErr := service.Config()
		expected := windows.ComposeCommandLine([]string{binary, "service-run", "--data-dir", s.Root})
		if configErr != nil {
			service.Close()
			return errors.New("无法读取同名系统服务配置")
		}
		if config.BinaryPathName != expected {
			if !allowBinaryUpdate || !isOwnwardServiceForRoot(config.BinaryPathName, s.Root) {
				service.Close()
				return errors.New("同名系统服务不属于此安装，请选择独立服务名称")
			}
		} else if !isOwnwardServiceForRoot(config.BinaryPathName, s.Root) {
			service.Close()
			return errors.New("同名系统服务不属于此安装，请选择独立服务名称")
		}
		if allowBinaryUpdate && startService {
			// R19-1: ChangeServiceConfigW never replaces a running process and
			// StartServiceW returns ERROR_SERVICE_ALREADY_RUNNING if an old or
			// mismatched process is still active. Always stop any non-stopped
			// owned service before updating BinaryPathName and starting the target binary.
			ssp, qErr := queryServiceStatusProcess(service)
			if qErr != nil {
				service.Close()
				return fmt.Errorf("查询托管服务当前运行状态失败: %w", qErr)
			}
			if svc.State(ssp.CurrentState) != svc.Stopped {
				if stopErr := stopServiceHandle(service, 30*time.Second); stopErr != nil {
					service.Close()
					return fmt.Errorf("切换/恢复系统服务前停止既有进程失败: %w", stopErr)
				}
			}
		}
		if config.BinaryPathName != expected {
			config.BinaryPathName = expected
			if err := service.UpdateConfig(config); err != nil {
				service.Close()
				return fmt.Errorf("更新系统服务可执行路径失败: %w", err)
			}
		}
	}
	if err != nil {
		return err
	}
	defer service.Close()
	if err := service.SetRecoveryActions([]mgr.RecoveryAction{{Type: mgr.ServiceRestart, Delay: 5 * time.Second}, {Type: mgr.ServiceRestart, Delay: 30 * time.Second}}, 86400); err != nil {
		return err
	}
	if !startService {
		return nil
	}
	if err := service.Start(); err != nil {
		if errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
			if allowBinaryUpdate {
				return errors.New("托管系统服务仍有未退出实例在运行，拒绝复用旧进程替代目标程序")
			}
		} else {
			return err
		}
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		ssp, err := queryServiceStatusProcess(service)
		if err != nil {
			return err
		}
		state := svc.State(ssp.CurrentState)
		if state == svc.Running {
			if ssp.ProcessId != 0 {
				if liveExe, pErr := processExecutablePath(int(ssp.ProcessId)); pErr == nil && strings.TrimSpace(liveExe) != "" && !sameExecutablePath(liveExe, binary) {
					return fmt.Errorf("托管系统服务实际运行程序（%s）与目标程序（%s）不一致", liveExe, binary)
				}
			}
			return nil
		}
		if state == svc.Stopped {
			return fmt.Errorf("系统服务启动失败（%d）；安装已保留，可重试", ssp.Win32ExitCode)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("安装已保留，系统服务仍在启动；请检查服务状态后接续")
}

type serviceRunner struct {
	s installation
	i remote.Identity
}

func (r serviceRunner) Execute(_ []string, requests <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	status <- svc.Status{State: svc.StartPending}
	done := make(chan error, 1)
	ready := make(chan struct{})
	go func() { done <- serveInstallationReady(ctx, r.s, r.i, func() { close(ready) }) }()
	select {
	case err := <-done:
		if err != nil {
			return false, 1
		}
		return false, 0
	case <-ready:
	}
	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for {
		select {
		case err := <-done:
			if err != nil {
				return false, 1
			}
			return false, 0
		case request := <-requests:
			switch request.Cmd {
			case svc.Interrogate:
				status <- request.CurrentStatus
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending}
				cancel()
				if err := <-done; err != nil {
					return false, 1
				}
				return false, 0
			}
		}
	}
}
func runManagedService(ctx context.Context, s installation, i remote.Identity) error {
	managed, err := svc.IsWindowsService()
	if err != nil {
		return err
	}
	if managed {
		return svc.Run(s.Name, serviceRunner{s, i})
	}
	return serveInstallation(ctx, s, i)
}
