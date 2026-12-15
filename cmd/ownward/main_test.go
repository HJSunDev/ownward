package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/composition"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestIsolatedReleaseCLIAndMCPAssembleWithoutRepository(t *testing.T) {
	binary, root := buildIsolatedRelease(t)
	t.Setenv("OWNWARD_ORGANIZATION_ENDPOINT", "invalid")
	t.Setenv("OWNWARD_ORGANIZATION_COMMAND", "invalid")
	env := isolatedZeroQuotaEnv(t, t.TempDir())
	packaged := func(exe string, args ...string) *exec.Cmd {
		cmd := exec.Command(exe, args...)
		cmd.Dir, cmd.Env = root, env
		for _, entry := range cmd.Environ() {
			key, _, _ := strings.Cut(entry, "=")
			if strings.HasPrefix(strings.ToUpper(key), "OWNWARD_ORGANIZATION_") {
				t.Fatal("发布测试子进程继承了宿主组织执行器配置")
			}
		}
		return cmd
	}
	dataDir := filepath.Join(root, "data")
	verOut := runPackagedCLI(t, packaged(binary, "version"))
	if !bytes.Contains(verOut, []byte("isolated-release")) {
		t.Fatalf("isolated release CLI did not report version: %s", verOut)
	}
	maintOut := runPackagedCLI(t, packaged(binary, "maintain", "--data-dir", dataDir))
	if !bytes.Contains(maintOut, []byte("{")) {
		t.Fatalf("isolated release CLI did not assemble runtime: %s", maintOut)
	}

	mcpData := filepath.Join(root, "mcp-data")
	t.Cleanup(func() { runPackagedCLI(t, packaged(binary, "stop", "--data-dir", mcpData)) })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "isolated-release-test", Version: "1"}, nil)
	command := packaged(binary, "mcp", "--data-dir", mcpData)
	var connectorLog bytes.Buffer
	command.Stderr = &connectorLog
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: command}, nil)
	if err != nil {
		t.Fatalf("isolated release MCP failed: %v\n%s", err, connectorLog.String())
	}
	if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "ownward_rules", Arguments: map[string]any{}}); err != nil {
		t.Fatalf("isolated release MCP did not assemble: %v", err)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	descriptor, err := readSharedMCPDescriptor(filepath.Join(mcpData, "runtime", "mcp-service.json"))
	if err != nil {
		t.Fatal(err)
	}

	manifestPath := filepath.Join(root, "bin", "embedding", "manifest.json")
	manifestBytes, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var vectorManifest struct {
		Model struct {
			Path string `json:"path"`
		} `json:"model"`
	}
	if err := json.Unmarshal(manifestBytes, &vectorManifest); err != nil || vectorManifest.Model.Path == "" {
		t.Fatalf("read packaged model identity: %v", err)
	}
	// 运行中的服务可能仍映射模型。另建同一程序和清单的客户端，只替换它的模型。
	clientDir := filepath.Join(root, "client")
	if err := linkReleaseTree(filepath.Dir(binary), clientDir, filepath.Join("embedding", vectorManifest.Model.Path)); err != nil {
		t.Fatal(err)
	}
	clientBinary := filepath.Join(clientDir, filepath.Base(binary))
	secondClient := mcp.NewClient(&mcp.Implementation{Name: "isolated-release-reuse-test", Version: "1"}, nil)
	command = packaged(clientBinary, "mcp", "--data-dir", mcpData)
	secondSession, err := secondClient.Connect(ctx, &mcp.CommandTransport{Command: command}, nil)
	if err != nil {
		t.Fatalf("repeated connector rehashed full model instead of reusing shared service: %v", err)
	}
	if _, err := secondSession.CallTool(ctx, &mcp.CallToolParams{Name: "ownward_rules", Arguments: map[string]any{}}); err != nil {
		t.Fatalf("repeated connector did not reuse shared service: %v", err)
	}
	if err := secondSession.Close(); err != nil {
		t.Fatal(err)
	}
	reused, err := readSharedMCPDescriptor(filepath.Join(mcpData, "runtime", "mcp-service.json"))
	if err != nil || reused.PID != descriptor.PID || reused.ServiceIdentity != descriptor.ServiceIdentity {
		t.Fatalf("repeated connector did not retain the matching shared service: %v", err)
	}

	fullValidationData := filepath.Join(root, "full-validation-data")
	command = packaged(clientBinary, "maintain", "--data-dir", fullValidationData)
	if output, err := command.CombinedOutput(); err == nil || !bytes.Contains(output, []byte("校验向量模型")) {
		t.Fatalf("runtime owner did not reject tampered full model: %v %s", err, output)
	}
	if _, err := os.Stat(fullValidationData); !os.IsNotExist(err) {
		t.Fatalf("full runtime verification failure created product state: %v", err)
	}
	if err := os.WriteFile(manifestPath, append(manifestBytes, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	tamperedData := filepath.Join(root, "tampered-data")
	command = packaged(binary, "maintain", "--data-dir", tamperedData)
	if output, err := command.CombinedOutput(); err == nil || !bytes.Contains(output, []byte("内置组合身份不一致")) {
		t.Fatalf("tampered packaged vector was not rejected: %v %s", err, output)
	}
	if _, err := os.Stat(tamperedData); !os.IsNotExist(err) {
		t.Fatalf("tampered package created product state: %v", err)
	}
	tamperedMCP := filepath.Join(root, "tampered-mcp")
	command = packaged(binary, "mcp", "--data-dir", tamperedMCP)
	if output, err := command.CombinedOutput(); err == nil || !bytes.Contains(output, []byte("内置组合身份不一致")) {
		t.Fatalf("tampered packaged MCP was not rejected: %v %s", err, output)
	}
	if _, err := os.Stat(filepath.Join(tamperedMCP, "runtime", "mcp-service.json")); !os.IsNotExist(err) {
		t.Fatalf("tampered package created a shared descriptor: %v", err)
	}
}

func TestBearerTokenHandlerRejectsMissingOrWrongCredentials(t *testing.T) {
	handler := bearerTokenHandler(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusNoContent)
	}), "secret")
	for _, authorization := range []string{"", "Bearer wrong", "Basic secret"} {
		request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/", nil)
		request.Header.Set("Authorization", authorization)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusUnauthorized {
			t.Fatalf("authorization %q returned %d", authorization, response.Code)
		}
	}
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/", nil)
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("valid bearer token returned %d", response.Code)
	}
}

type fakeHTTPMCPServer struct{}

func (fakeHTTPMCPServer) HTTPHandler() http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusNoContent) })
}

func TestSharedMCPServicePublishesAuthenticatedIdentityAndShutsDown(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	descriptorPath := filepath.Join(dataDir, "runtime", "mcp-service.json")
	controlPath := filepath.Join(dataDir, "runtime", "mcp-control.json")
	t.Setenv(sharedMCPDescriptorEnvironment, descriptorPath)
	t.Setenv(sharedMCPControlDescriptorEnvironment, controlPath)
	t.Setenv(sharedMCPTokenEnvironment, "test-token")
	t.Setenv(sharedMCPControlTokenEnvironment, "test-control-token")
	t.Setenv(sharedMCPIdentityEnvironment, "sha256:"+strings.Repeat("a", 64))
	result := make(chan error, 1)
	go func() {
		result <- runHTTPMCP(context.Background(), fakeHTTPMCPServer{}, "127.0.0.1:0", "test-token", &bytes.Buffer{})
	}()
	var descriptor *sharedMCPDescriptor
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var err error
		descriptor, err = readSharedMCPDescriptor(descriptorPath)
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if descriptor == nil {
		t.Fatal("shared service did not publish its descriptor")
	}
	ctrlDesc, err := readSharedMCPControlDescriptor(controlPath)
	if err != nil || ctrlDesc.ControlToken != "test-control-token" || ctrlDesc.ServiceIdentity != descriptor.ServiceIdentity {
		t.Fatalf("shared service control descriptor mismatch: %v %#v", err, ctrlDesc)
	}
	identity, err := probeSharedMCP(context.Background(), descriptor)
	if err != nil || identity != descriptor.ServiceIdentity {
		t.Fatalf("shared service identity probe failed: %v %q", err, identity)
	}
	wrong := *descriptor
	wrong.BearerToken = "wrong"
	if _, err := probeSharedMCP(context.Background(), &wrong); err == nil {
		t.Fatal("shared service accepted a wrong bearer token")
	}
	if err := shutdownSharedMCPWithControl(context.Background(), ctrlDesc.Endpoint, ctrlDesc.ControlToken); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("shared service did not shut down")
	}
	if _, err := os.Stat(descriptorPath); !os.IsNotExist(err) {
		t.Fatalf("shared descriptor survived owner shutdown: %v", err)
	}
	if _, err := os.Stat(controlPath); !os.IsNotExist(err) {
		t.Fatalf("shared control descriptor survived owner shutdown: %v", err)
	}
}

func TestSharedMCPDescriptorRejectsNonLoopbackEndpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "descriptor.json")
	descriptor := &sharedMCPDescriptor{Schema: "ownward.shared-mcp/v1", PID: 1, Endpoint: "http://192.0.2.1:9999", BearerToken: "secret", ServiceIdentity: "identity", DataIdentity: "data"}
	if err := atomicWriteSharedMCPDescriptor(path, descriptor); err != nil {
		t.Fatal(err)
	}
	if _, err := readSharedMCPDescriptor(path); err == nil || !strings.Contains(err.Error(), "回环") {
		t.Fatalf("non-loopback descriptor was accepted: %v", err)
	}
}

func TestSharedMCPIdentityIncludesActiveComposition(t *testing.T) {
	first, firstData := sharedMCPIdentityFromArtifacts("C:/data", "v1", []byte("binary"), []byte("vector"), "composition-a")
	second, secondData := sharedMCPIdentityFromArtifacts("C:/data", "v1", []byte("binary"), []byte("vector"), "composition-b")
	if first == second || firstData != secondData {
		t.Fatalf("composition did not independently affect shared service identity: %q %q / %q %q", first, second, firstData, secondData)
	}
}

func TestSharedMCPExternalBinaryConcurrentClients(t *testing.T) {
	binary := os.Getenv("OWNWARD_SHARED_MCP_BINARY")
	if binary == "" {
		t.Skip("set OWNWARD_SHARED_MCP_BINARY to run the packaged shared-core test")
	}
	dataDir := filepath.Join(t.TempDir(), "data")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	type connection struct {
		session *mcp.ClientSession
		err     error
	}
	ready := make(chan connection, 2)
	for index := 0; index < 2; index++ {
		go func(index int) {
			client := mcp.NewClient(&mcp.Implementation{Name: "shared-test", Version: "1"}, nil)
			command := exec.Command(binary, "mcp", "--data-dir", dataDir)
			session, err := client.Connect(ctx, &mcp.CommandTransport{Command: command}, nil)
			ready <- connection{session: session, err: err}
		}(index)
	}
	connections := make([]*mcp.ClientSession, 0, 2)
	for range 2 {
		result := <-ready
		if result.err != nil {
			t.Fatalf("concurrent stdio connector failed: %v", result.err)
		}
		connections = append(connections, result.session)
	}
	defer func() {
		for _, session := range connections {
			_ = session.Close()
		}
		ctrlDesc, err := readSharedMCPControlDescriptor(filepath.Join(dataDir, "runtime", "mcp-control.json"))
		if err == nil {
			_ = shutdownSharedMCPWithControl(context.Background(), ctrlDesc.Endpoint, ctrlDesc.ControlToken)
		}
	}()
	created, err := connections[0].CallTool(ctx, &mcp.CallToolParams{Name: "ownward_create", Arguments: map[string]any{"content": "shared-core-integration-value"}})
	if err != nil || created.IsError {
		t.Fatalf("first client could not create through shared core: %v %#v", err, created)
	}
	encoded, _ := json.Marshal(created.StructuredContent)
	var createResult struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(encoded, &createResult); err != nil || createResult.ID == "" {
		t.Fatalf("create result had no stable identity: %v %s", err, encoded)
	}
	read, err := connections[1].CallTool(ctx, &mcp.CallToolParams{Name: "ownward_read", Arguments: map[string]any{"id": createResult.ID}})
	if err != nil || read.IsError {
		t.Fatalf("second client could not read first client result: %v %#v", err, read)
	}
	readJSON, _ := json.Marshal(read.StructuredContent)
	if !bytes.Contains(readJSON, []byte("shared-core-integration-value")) {
		t.Fatalf("clients did not observe one authoritative state: %s", readJSON)
	}
	worker := mcp.NewClient(&mcp.Implementation{Name: "semantic-client", Version: "1"}, nil)
	command := exec.Command(binary, "mcp", "--role", "semantic-worker", "--data-dir", dataDir)
	semantic, err := worker.Connect(ctx, &mcp.CommandTransport{Command: command}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer semantic.Close()
	for _, panel := range []struct {
		session  *mcp.ClientSession
		count    int
		semantic bool
	}{{connections[0], 12, false}, {semantic, 4, true}} {
		count := 0
		for tool, err := range panel.session.Tools(ctx, nil) {
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(tool.Name, "ownward_semantic_") != panel.semantic || tool.OutputSchema == nil {
				t.Fatalf("unexpected tool or missing schema on packaged stdio panel: %s", tool.Name)
			}
			count++
		}
		if count != panel.count {
			t.Fatalf("stdio listed %d tools, want %d", count, panel.count)
		}
	}
	work, err := semantic.CallTool(ctx, &mcp.CallToolParams{Name: "ownward_semantic_work", Arguments: map[string]any{"asset_ids": []string{createResult.ID}}})
	if err != nil || work.IsError {
		t.Fatalf("semantic worker could not open the product client's source: %v", err)
	}
	if err := connections[0].Close(); err != nil {
		t.Fatal(err)
	}
	connections = connections[1:]
	if _, err := connections[0].CallTool(ctx, &mcp.CallToolParams{Name: "ownward_rules", Arguments: map[string]any{}}); err != nil {
		t.Fatalf("remaining client lost the shared core when another client exited: %v", err)
	}
}

func runPackagedCLI(t *testing.T, command *exec.Cmd) []byte {
	t.Helper()
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("run %v: %v\noutput: %s", command.Args, err, output)
	}
	return output
}

func buildIsolatedRelease(t *testing.T) (string, string) {
	t.Helper()
	repository, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(repository, "manifests", "compositions", "v1", "current-collaborative.json")
	manifest, err := composition.Load(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	vectorManifest := ""
	for _, component := range manifest.Components {
		if component.Role != "vector" {
			continue
		}
		for _, content := range component.Content {
			if content.Name == "manifest.json" {
				vectorManifest = filepath.Join(repository, filepath.FromSlash(content.Path))
			}
		}
	}
	if vectorManifest == "" {
		t.Fatal("source composition did not bind the packaged vector manifest")
	}
	// A source checkout has no bundle. Once its directory exists, even a missing
	// manifest is a broken release input and must fail full verification.
	if _, err := os.Lstat(filepath.Dir(vectorManifest)); os.IsNotExist(err) {
		t.Skip("frozen release vector artifacts are not available in this checkout")
	} else if err != nil {
		t.Fatal(err)
	}
	if _, err := composition.Verify(repository, manifest); err != nil {
		t.Fatalf("source composition was not build-ready: %v", err)
	}
	releaseRoot, err := os.MkdirTemp(filepath.Dir(repository), ".ownward-release-isolation-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		deadline := time.Now().Add(5 * time.Second)
		for {
			removeErr := os.RemoveAll(releaseRoot)
			if _, statErr := os.Stat(releaseRoot); os.IsNotExist(statErr) {
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("remove isolated release fixture: %v", removeErr)
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
	})
	binDir := filepath.Join(releaseRoot, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(binDir, "ownward.exe")
	build := exec.Command("go", "build", "-trimpath", "-ldflags=-s -w -X main.version=isolated-release", "-o", binary, "./cmd/ownward")
	build.Dir = repository
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build isolated release: %v\n%s", err, output)
	}
	if err := linkReleaseTree(filepath.Dir(vectorManifest), filepath.Join(binDir, "embedding"), ""); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{".git", "manifests", ".tmp"} {
		if _, err := os.Stat(filepath.Join(releaseRoot, forbidden)); !os.IsNotExist(err) {
			t.Fatalf("isolated release contains %s: %v", forbidden, err)
		}
	}
	return binary, releaseRoot
}

func linkReleaseTree(source, target, tamper string) error {
	return filepath.WalkDir(source, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		destination := filepath.Join(target, relative)
		if entry.IsDir() {
			return os.MkdirAll(destination, 0o755)
		}
		if !entry.Type().IsRegular() {
			return errors.New("release fixture contains a non-regular vector artifact")
		}
		if relative == tamper {
			return os.WriteFile(destination, []byte("tampered-model"), 0o644)
		}
		if entry.Name() != "manifest.json" {
			if err := os.Link(path, destination); err == nil {
				return nil
			}
		}
		sourceFile, err := os.Open(path)
		if err != nil {
			return err
		}
		defer sourceFile.Close()
		targetFile, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(targetFile, sourceFile)
		closeErr := targetFile.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
}
