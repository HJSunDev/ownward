package embedding

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBundleBindsArtifactsAndCompleteSpaceDefinition(t *testing.T) {
	root := t.TempDir()
	model := []byte("model")
	runtime := []byte("runtime")
	if err := os.MkdirAll(filepath.Join(root, "runtime"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "model"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "model", "embedding.gguf"), model, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "runtime", "llama-server.exe"), runtime, 0o700); err != nil {
		t.Fatal(err)
	}
	legal := map[string][]byte{
		"legal/embeddinggemma/GEMMA_TERMS_OF_USE.md":          []byte("terms"),
		"legal/embeddinggemma/GEMMA_PROHIBITED_USE_POLICY.md": []byte("policy"),
		"legal/embeddinggemma/USE_RESTRICTIONS.md":            []byte("restrictions"),
		"legal/embeddinggemma/MODIFICATIONS.md":               []byte("modifications"),
		"legal/embeddinggemma/NOTICE":                         []byte("notice"),
		"legal/llama.cpp/LICENSE":                             []byte("license"),
	}
	legalDigests := make(map[string]string, len(legal))
	for path, content := range legal {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, filepath.FromSlash(path))), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(path)), content, 0o600); err != nil {
			t.Fatal(err)
		}
		legalDigests[path] = digest(content)
	}
	manifest := Manifest{
		Schema: ManifestSchema, Capability: "embeddinggemma-300m-q8/llama.cpp-b10488",
		Model: ModelArtifact{Path: "model/embedding.gguf", SHA256: digest(model)},
		Runtime: RuntimeArtifact{
			Entry: "runtime/llama-server.exe", SourceArchiveSHA256: digest([]byte("archive")),
			Files: map[string]string{"runtime/llama-server.exe": digest(runtime)},
		},
		Legal: LegalArtifacts{Files: legalDigests},
		Space: SpaceDefinition{
			Dimensions: 512, SourceDimensions: 768,
			QueryPrefix: "task: search result | query: ", DocumentPrefix: "title: none | text: ",
			Pooling: "mean", Normalization: "l2", Truncation: "prefix",
		},
	}
	materialsID, err := ComputeLegalMaterialsID(manifest)
	if err != nil {
		t.Fatal(err)
	}
	manifest.Legal.LegalMaterialsID = materialsID
	spaceID, err := ComputeSpaceID(manifest)
	if err != nil {
		t.Fatal(err)
	}
	manifest.Space.ID = spaceID
	encoded, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "manifest.json"), encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	bundle, err := LoadBundle(root)
	if err != nil {
		t.Fatal(err)
	}
	if bundle.Manifest.Space.ID != spaceID || bundle.ModelPath == "" || bundle.RuntimePath == "" {
		t.Fatalf("bundle identity was not preserved: %#v", bundle)
	}
	if !bundle.verified {
		t.Fatal("fully loaded bundle did not retain its integrity verification state")
	}
	if _, err := LoadDistributionBundle(root); err != nil {
		t.Fatal(err)
	}
	inspected, err := InspectBundle(root)
	if err != nil {
		t.Fatal(err)
	}
	if inspected.verified {
		t.Fatal("manifest-only inspection was marked as fully verified")
	}
	if _, err := OpenManagedBundle(inspected); err == nil {
		t.Fatal("runtime accepted a bundle without complete artifact verification")
	}
	legacyConfirmation := filepath.Join(root, "embedding-terms-acceptance.json")
	if err := os.WriteFile(legacyConfirmation, []byte("legacy"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadBundle(root); err != nil {
		t.Fatalf("runtime technical validation depended on an unrelated extra file: %v", err)
	}
	if _, err := LoadDistributionBundle(root); err == nil {
		t.Fatal("distribution validation accepted an undeclared legacy confirmation file")
	}
	if err := os.Remove(legacyConfirmation); err != nil {
		t.Fatal(err)
	}
	legalPath := filepath.Join(root, "legal", "embeddinggemma", "NOTICE")
	if err := os.WriteFile(legalPath, []byte("tampered notice"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadBundle(root); err != nil {
		t.Fatalf("runtime technical validation depended on legal materials: %v", err)
	}
	if _, err := LoadDistributionBundle(root); err == nil {
		t.Fatal("distribution validation accepted tampered legal materials")
	}
	if err := os.WriteFile(bundle.ModelPath, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadBundle(root); err == nil {
		t.Fatal("tampered model was accepted")
	}
	if _, err := OpenVerifiedManaged(inspected, true); err == nil {
		t.Fatal("tampered model was accepted by OpenVerifiedManaged")
	}
}

func TestOpenVerifiedManagedTamperedModelReapsSpawnedRuntime(t *testing.T) {
	root := t.TempDir()
	helperDir := t.TempDir()
	helperSrc := filepath.Join(helperDir, "main.go")
	helperCode := `package main
import (
	"net"
	"os"
	"path/filepath"
	"time"
)
func main() {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		os.Exit(2)
	}
	defer ln.Close()
	addrFile := filepath.Join(filepath.Dir(os.Args[0]), "spawned.addr")
	_ = os.WriteFile(addrFile+".tmp", []byte(ln.Addr().String()), 0o600)
	_ = os.Rename(addrFile+".tmp", addrFile)
	time.Sleep(60 * time.Second)
}
`
	if err := os.WriteFile(helperSrc, []byte(helperCode), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "runtime"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "model"), 0o700); err != nil {
		t.Fatal(err)
	}
	runtimePath := filepath.Join(root, "runtime", "llama-server.exe")
	buildCmd := exec.Command("go", "build", "-o", runtimePath, helperSrc)
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("failed building helper runtime: %v\n%s", err, string(out))
	}
	runtimeBytes, err := os.ReadFile(runtimePath)
	if err != nil {
		t.Fatal(err)
	}
	expectedModel := []byte("expected-authentic-model")
	tamperedModel := []byte("tampered-corrupted-model")
	if err := os.WriteFile(filepath.Join(root, "model", "embedding.gguf"), tamperedModel, 0o600); err != nil {
		t.Fatal(err)
	}
	legal := map[string][]byte{
		"legal/embeddinggemma/GEMMA_TERMS_OF_USE.md":          []byte("terms"),
		"legal/embeddinggemma/GEMMA_PROHIBITED_USE_POLICY.md": []byte("policy"),
		"legal/embeddinggemma/USE_RESTRICTIONS.md":            []byte("restrictions"),
		"legal/embeddinggemma/MODIFICATIONS.md":               []byte("modifications"),
		"legal/embeddinggemma/NOTICE":                         []byte("notice"),
		"legal/llama.cpp/LICENSE":                             []byte("license"),
	}
	legalDigests := make(map[string]string, len(legal))
	for rel, content := range legal {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, content, 0o600); err != nil {
			t.Fatal(err)
		}
		legalDigests[rel] = digest(content)
	}
	manifest := Manifest{
		Schema: ManifestSchema, Capability: "embeddinggemma-300m-q8/llama.cpp-b10488",
		Model: ModelArtifact{Path: "model/embedding.gguf", SHA256: digest(expectedModel)},
		Runtime: RuntimeArtifact{
			Entry: "runtime/llama-server.exe", SourceArchiveSHA256: digest([]byte("archive")),
			Files: map[string]string{"runtime/llama-server.exe": digest(runtimeBytes)},
		},
		Legal: LegalArtifacts{Files: legalDigests},
		Space: SpaceDefinition{
			Dimensions: 512, SourceDimensions: 768,
			QueryPrefix: "task: search result | query: ", DocumentPrefix: "title: none | text: ",
			Pooling: "mean", Normalization: "l2", Truncation: "prefix",
		},
	}
	materialsID, err := ComputeLegalMaterialsID(manifest)
	if err != nil {
		t.Fatal(err)
	}
	manifest.Legal.LegalMaterialsID = materialsID
	spaceID, err := ComputeSpaceID(manifest)
	if err != nil {
		t.Fatal(err)
	}
	manifest.Space.ID = spaceID
	encoded, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "manifest.json"), encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	inspected, err := InspectBundle(root)
	if err != nil {
		t.Fatal(err)
	}

	addrFile := filepath.Join(root, "runtime", "spawned.addr")
	var spawnedAddr string
	testBeforeVerifyModel = func() {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if raw, rErr := os.ReadFile(addrFile); rErr == nil && strings.TrimSpace(string(raw)) != "" {
				addr := strings.TrimSpace(string(raw))
				if conn, dErr := net.DialTimeout("tcp4", addr, 100*time.Millisecond); dErr == nil {
					_ = conn.Close()
					spawnedAddr = addr
					return
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	defer func() { testBeforeVerifyModel = nil }()

	m, openErr := OpenVerifiedManaged(inspected, true)
	if openErr == nil || m != nil {
		t.Fatalf("expected OpenVerifiedManaged error on tampered model, got m=%v err=%v", m, openErr)
	}
	if spawnedAddr == "" {
		t.Fatal("helper runtime process did not start before model verification")
	}
	// Because Close() synchronously awaits warmupDone and command.Wait(), the child's socket MUST be closed now.
	if conn, dErr := net.DialTimeout("tcp4", spawnedAddr, 150*time.Millisecond); dErr == nil {
		_ = conn.Close()
		t.Fatalf("spawned runtime at %s remained alive after OpenVerifiedManaged failed!", spawnedAddr)
	}
}

func digest(value []byte) string {
	result := sha256.Sum256(value)
	return hex.EncodeToString(result[:])
}
