package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/HJSunDev/ownward/internal/adapter/remote"
	"github.com/HJSunDev/ownward/internal/assembly"
)

func startManagedLocal(s installation, r *assembly.Runtime, quit ...func()) (func(), error) {
	admitting := &atomic.Bool{}
	admitting.Store(true)
	return startManagedLocalGated(s, r, admitting, false, nil, quit...)
}

func startManagedLocalGated(s installation, r *assembly.Runtime, admitting *atomic.Bool, probeGate bool, onAdmit func() error, quit ...func()) (func(), error) {
	identity, dataIdentity, err := sharedMCPIdentity(s.DataDir, version, r.Composition().Composition)
	if err != nil {
		return nil, err
	}
	proof, err := s.vault().Load(ownerRecoveryScope(s.DataDir), "owner-recovery")
	if err != nil {
		return nil, err
	}
	if admitting == nil {
		admitting = &atomic.Bool{}
		admitting.Store(!probeGate)
	}
	secured := &controlHTTPServer{
		server:          productServer(r),
		control:         r.UserControl(),
		product:         r.Management(),
		kernel:          r.UnderlyingKernel(),
		runtime:         r,
		generation:      r.OperationGeneration,
		vault:           s.vault(),
		recovery:        proof,
		dataDir:         s.DataDir,
		admitting:       admitting,
		serviceIdentity: identity,
	}
	secured.window, err = newOwnerWindow(r, s.DataDir)
	if err != nil {
		return nil, err
	}
	if len(quit) > 0 {
		secured.SetOwnerQuit(quit[0])
	}
	if err := s.vault().Save(ownerRecoveryScope(s.DataDir), "owner-recovery", secured.recovery); err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	d := &sharedMCPDescriptor{Schema: "ownward.shared-mcp/v1", PID: os.Getpid(), Endpoint: "http://" + listener.Addr().String(), BearerToken: connectionID(), ServiceIdentity: identity, DataIdentity: dataIdentity, StartedAt: time.Now().UTC().Format(time.RFC3339), ManagedRoot: s.Root}
	mainPath := filepath.Join(s.DataDir, "runtime", "mcp-service.json")
	probingPath := filepath.Join(s.DataDir, "runtime", "mcp-service.probing.json")
	if err := os.MkdirAll(filepath.Dir(mainPath), 0700); err != nil {
		listener.Close()
		return nil, err
	}
	removeOwned := func(target string) {
		if cur, rErr := readSharedMCPDescriptor(target); rErr == nil && cur.PID == d.PID && cur.ServiceIdentity == d.ServiceIdentity {
			_ = os.Remove(target)
		}
	}
	secured.SetPublishAdmitted(func() error {
		if onAdmit != nil {
			if err := onAdmit(); err != nil {
				return err
			}
		}
		if err := atomicWriteSharedMCPDescriptor(mainPath, d); err != nil {
			return err
		}
		_ = secured.PublishOwnerEntry(d.Endpoint)
		removeOwned(probingPath)
		return nil
	})
	base := secured.HTTPHandler()
	handler := http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path == sharedMCPStatusPath {
			payload := map[string]string{
				"service_identity":     identity,
				"composition_identity": r.Composition().Composition,
				"upgrade_protocol":     "v1",
				"admitting":            strconv.FormatBool(admitting.Load()),
			}
			if sid := secured.StoreID(); sid != "" {
				payload["store_id"] = sid
			}
			if exePath, exeErr := os.Executable(); exeErr == nil && filepath.IsAbs(exePath) {
				payload["executable"] = filepath.Clean(exePath)
			}
			_ = json.NewEncoder(w).Encode(payload)
			return
		}
		if request.URL.Path == sharedMCPShutdownPath {
			http.Error(w, "由系统服务管理停止与更新", 403)
			return
		}
		base.ServeHTTP(w, request)
	})
	life, cancel := context.WithCancel(context.Background())
	browser := secured.BrowserHandler(d.Endpoint)
	if browser != nil {
		rawBrowser := browser
		browser = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if !admitting.Load() {
				http.Error(w, "service probing, not yet admitting", http.StatusServiceUnavailable)
				return
			}
			rawBrowser.ServeHTTP(w, req)
		})
	}
	server := &http.Server{Handler: mountOwnerWindow(bearerTokenHandler(handler, d.BearerToken), browser), ReadHeaderTimeout: 5 * time.Second, BaseContext: func(net.Listener) context.Context { return life }}
	activePath := mainPath
	if probeGate {
		activePath = probingPath
	} else {
		_ = secured.PublishOwnerEntry(d.Endpoint) // optional, rebuildable window hint
	}
	if err := atomicWriteSharedMCPDescriptor(activePath, d); err != nil {
		cancel()
		listener.Close()
		return nil, err
	}
	go server.Serve(listener)
	return func() {
		cancel()
		_ = remote.Shutdown(context.Background(), server)
		_ = server.Close()
		removeOwned(probingPath)
		removeOwned(mainPath)
	}, nil
}
