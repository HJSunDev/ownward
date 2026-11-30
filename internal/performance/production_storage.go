package performance

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/candidate"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/semantics"
	_ "modernc.org/sqlite"
)

const (
	ProductionStorageReportSchema = "ownward.production-storage-report/v1"
	ProductionGeneratorVersion    = "ownward.production-storage-generator/v1"
	ModeGate                      = "gate"
	ModeDiagnostic                = "diagnostic"
	ProfileFrozenShort            = "frozen-short"
	ProfileRealistic              = "realistic"

	FrozenShort100kRawAssetBytes = int64(28_068_890)
	FrozenShort100kVectorBytes   = int64(204_800_000)
	FrozenShort100kLogicalSHA256 = "ed28f593bd05f70f327355ac1252968acd7781f768a7e064cd8200e0caae3b8f"

	Realistic20kRawAssetBytes = int64(216_940_560)
	Realistic20kVectorBytes   = int64(40_960_000)
	Realistic20kLogicalSHA256 = "8a3a8fb57ed6d29d2aa3f9a7c621b5fc67df44c7162109c3b70d0c01541bd2d8"
)

type WorkloadDistributionStats struct {
	Records                 int     `json:"records"`
	MeanBodyBytes           float64 `json:"mean_body_bytes"`
	MinBodyBytes            int     `json:"min_body_bytes"`
	P10BodyBytes            int     `json:"p10_body_bytes"`
	P50BodyBytes            int     `json:"p50_body_bytes"`
	P90BodyBytes            int     `json:"p90_body_bytes"`
	P95BodyBytes            int     `json:"p95_body_bytes"`
	P99BodyBytes            int     `json:"p99_body_bytes"`
	MaxBodyBytes            int     `json:"max_body_bytes"`
	MeanUnits               float64 `json:"mean_units"`
	MeanGroundedLinks       float64 `json:"mean_grounded_links"`
	MeanUngroundedRelations float64 `json:"mean_ungrounded_relations"`
}

type WorkloadCalibrationDisclosure struct {
	Generated          WorkloadDistributionStats  `json:"generated"`
	EmpiricalReference *WorkloadDistributionStats `json:"empirical_reference,omitempty"`
}

type ProductionStorageOptions struct {
	Scale         int
	Dimensions    int
	Thresholds    string
	BinaryPath    string
	Candidate     string
	Workspace     string
	Profile       string
	Diagnostic    bool
	RetainDataDir string
}

type ProductionStorageCheck struct {
	Name    string  `json:"name"`
	Passed  bool    `json:"passed"`
	Actual  float64 `json:"actual"`
	Maximum float64 `json:"maximum,omitempty"`
	Unit    string  `json:"unit,omitempty"`
}

type ProductionStorageBreakdown struct {
	RawAssetBytes                int64            `json:"raw_asset_bytes"`
	VectorBytes                  int64            `json:"vector_bytes"`
	ActiveUncompactedSQLiteBytes int64            `json:"active_uncompacted_sqlite_bytes"`
	ActiveFreelistPages          int64            `json:"active_freelist_pages"`
	CompactedFullSQLiteBytes     int64            `json:"compacted_full_sqlite_bytes"`
	AuthorityBackupSQLiteBytes   int64            `json:"authority_backup_sqlite_bytes"`
	DerivedStorageBytes          int64            `json:"derived_storage_bytes"`
	AuxiliaryNonSQLiteBytes      int64            `json:"auxiliary_non_sqlite_bytes"`
	PageSize                     int64            `json:"page_size"`
	CompactedPageCount           int64            `json:"compacted_page_count"`
	DBStatAvailable              bool             `json:"dbstat_available"`
	PostingsBytes                int64            `json:"postings_bytes,omitempty"`
	DerivedObjectBytes           map[string]int64 `json:"derived_object_bytes,omitempty"`
	OverflowPagesByObject        map[string]int64 `json:"overflow_pages_by_object,omitempty"`
	UnusedBytesTotal             int64            `json:"unused_bytes_total,omitempty"`
	LiveAssetCount               int              `json:"live_asset_count"`
	ActiveOrganizationCount      int              `json:"active_organization_count"`
	VectorCount                  int              `json:"vector_count"`
	PackedMemberCount            int              `json:"packed_member_count"`
	VectorBlockCount             int              `json:"vector_block_count"`
	FullVectorBlockCount         int              `json:"full_vector_block_count"`
	TailVectorBlockMembers       int              `json:"tail_vector_block_members"`
	VectorFilterPageCount        int              `json:"vector_filter_page_count"`
	Level0FilterPageCount        int              `json:"level0_filter_page_count"`
	Level1FilterPageCount        int              `json:"level1_filter_page_count"`
	VectorsBTreeDepth            int              `json:"vectors_btree_depth"`
	VectorDeltaCount             int              `json:"vector_delta_count"`
}

type ExecutionTelemetry struct {
	GOMAXPROCS              int     `json:"gomaxprocs"`
	GOMEMLIMITMiB           int     `json:"gomemlimit_mib"`
	PriorityClass           string  `json:"priority_class"`
	DriverPeakWorkingSetMiB float64 `json:"driver_peak_working_set_mib"`
	ChildPeakWorkingSetMiB  float64 `json:"child_peak_working_set_mib"`
	FixtureWriteMs          int64   `json:"fixture_write_ms"`
	SetupMs                 int64   `json:"setup_ms"`
	MaintainMs              int64   `json:"maintain_ms"`
	BackupMs                int64   `json:"backup_ms"`
	CompactAndVerifyMs      int64   `json:"compact_and_verify_ms"`
	TotalMs                 int64   `json:"total_ms"`
}

type ProductionStorageReport struct {
	Schema                 string                         `json:"schema"`
	GeneratorVersion       string                         `json:"generator_version"`
	Mode                   string                         `json:"mode"`
	WorkloadProfile        string                         `json:"workload_profile"`
	Candidate              string                         `json:"candidate"`
	BinarySHA256           string                         `json:"release_binary_sha256"`
	BinaryVersion          string                         `json:"release_binary_version"`
	ThresholdSHA256        string                         `json:"thresholds_sha256"`
	ActiveComposition      string                         `json:"active_composition"`
	ActiveKernelGeneration string                         `json:"active_kernel_generation"`
	SQLiteFormat           int                            `json:"sqlite_format"`
	DerivedLayout          int                            `json:"derived_layout"`
	DerivedSchema          string                         `json:"derived_schema"`
	EmbeddingSpace         string                         `json:"embedding_space"`
	LogicalInputSHA256     string                         `json:"logical_input_sha256"`
	ImportFixtureSHA256    string                         `json:"import_fixture_sha256"`
	MeasuredAt             time.Time                      `json:"measured_at"`
	OS                     string                         `json:"os"`
	Arch                   string                         `json:"arch"`
	Scale                  int                            `json:"scale"`
	Dimensions             int                            `json:"dimensions"`
	RawAssetMiB            float64                        `json:"raw_asset_mib"`
	VectorMiB              float64                        `json:"vector_mib"`
	DerivedMiB             float64                        `json:"derived_storage_mib"`
	StorageMiB             float64                        `json:"storage_mib_at_scale"`
	DerivedRatio           float64                        `json:"derived_storage_over_raw_plus_vectors_ratio"`
	Telemetry              *ExecutionTelemetry            `json:"telemetry,omitempty"`
	WorkloadStats          *WorkloadCalibrationDisclosure `json:"workload_stats,omitempty"`
	Breakdown              *ProductionStorageBreakdown    `json:"breakdown,omitempty"`
	Checks                 []ProductionStorageCheck       `json:"checks"`
	Passed                 bool                           `json:"passed"`
}

func RunProductionStorage(ctx context.Context, options ProductionStorageOptions) (ProductionStorageReport, error) {
	if options.Scale <= 0 || options.Dimensions <= 0 {
		return ProductionStorageReport{}, errors.New("生产存储规模和向量维度必须为正数")
	}
	if strings.TrimSpace(options.BinaryPath) == "" || strings.TrimSpace(options.Candidate) == "" || strings.TrimSpace(options.Thresholds) == "" {
		return ProductionStorageReport{}, errors.New("生产存储验收必须绑定候选二进制、提交和阈值")
	}
	profile := strings.TrimSpace(options.Profile)
	if profile == "" {
		profile = ProfileRealistic
	}
	if profile != ProfileFrozenShort && profile != ProfileRealistic {
		return ProductionStorageReport{}, fmt.Errorf("不支持的工作负载档位 %q（仅支持 %s 或 %s）", profile, ProfileFrozenShort, ProfileRealistic)
	}
	mode := ModeGate
	if options.Diagnostic {
		mode = ModeDiagnostic
	}

	binaryAbs, err := filepath.Abs(strings.TrimSpace(options.BinaryPath))
	if err != nil {
		return ProductionStorageReport{}, err
	}
	binaryInfo, err := candidate.Inspect(ctx, binaryAbs, options.Candidate)
	if err != nil {
		return ProductionStorageReport{}, err
	}
	spaceID, err := readCandidateEmbeddingSpace(binaryAbs, options.Dimensions)
	if err != nil {
		return ProductionStorageReport{}, err
	}

	thresholdBytes, err := os.ReadFile(options.Thresholds)
	if err != nil {
		return ProductionStorageReport{}, fmt.Errorf("读取完整交付资源阈值: %w", err)
	}
	var thresholdDocument struct {
		Schema string `json:"schema"`
		Limits struct {
			DerivedRatio float64 `json:"derived_storage_over_raw_plus_vectors_ratio_max"`
		} `json:"limits"`
		Workload struct {
			Scale      int    `json:"production_scale"`
			Dimensions int    `json:"production_dimensions"`
			Profile    string `json:"production_workload_profile"`
		} `json:"workload"`
	}
	if err := json.Unmarshal(thresholdBytes, &thresholdDocument); err != nil {
		return ProductionStorageReport{}, fmt.Errorf("解析完整交付资源阈值: %w", err)
	}
	if thresholdDocument.Schema != "ownward.delivery-resource-thresholds/v1" || thresholdDocument.Limits.DerivedRatio <= 0 {
		return ProductionStorageReport{}, errors.New("完整交付资源阈值格式无效")
	}
	expectedProfile := strings.TrimSpace(thresholdDocument.Workload.Profile)
	if expectedProfile == "" {
		expectedProfile = ProfileRealistic
	}
	if mode == ModeGate {
		if profile != ProfileRealistic || options.Scale != 20_000 || options.Dimensions != 512 ||
			thresholdDocument.Workload.Scale != 20_000 || thresholdDocument.Workload.Dimensions != 512 || expectedProfile != ProfileRealistic {
			return ProductionStorageReport{}, errors.New("正式门禁生产存储工作负载必须严格锁定 20,000 × 512 realistic")
		}
	}

	workspace, err := filepath.Abs(strings.TrimSpace(options.Workspace))
	if err != nil || strings.TrimSpace(options.Workspace) == "" {
		return ProductionStorageReport{}, errors.New("生产存储工作目录无效")
	}
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		return ProductionStorageReport{}, err
	}
	runRoot, err := os.MkdirTemp(workspace, "production-storage-*")
	if err != nil {
		return ProductionStorageReport{}, err
	}
	defer os.RemoveAll(runRoot)

	dataDir := filepath.Join(runRoot, "data")
	envDir := filepath.Join(runRoot, "env")
	driverTmpDir := filepath.Join(envDir, "tmp")
	archiveDir := filepath.Join(runRoot, "archives")
	for _, d := range []string{dataDir, envDir, driverTmpDir, archiveDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return ProductionStorageReport{}, err
		}
	}
	origTMP, hasTMP := os.LookupEnv("TMP")
	origTEMP, hasTEMP := os.LookupEnv("TEMP")
	_ = os.Setenv("TMP", driverTmpDir)
	_ = os.Setenv("TEMP", driverTmpDir)
	defer func() {
		if hasTMP {
			_ = os.Setenv("TMP", origTMP)
		} else {
			_ = os.Unsetenv("TMP")
		}
		if hasTEMP {
			_ = os.Setenv("TEMP", origTEMP)
		} else {
			_ = os.Unsetenv("TEMP")
		}
	}()

	totalStart := time.Now()
	prioClass := ApplyGentleResourcePolicy(2, 192<<20)

	var maxChildPeakBytes int64
	updatePeak := func(b int64) {
		if b > maxChildPeakBytes {
			maxChildPeakBytes = b
		}
	}

	// 1. Initialize authentic empty SQLite deployment & authority via the real candidate binary.
	t1 := time.Now()
	peakSetup, err := runCandidateBinary(ctx, binaryAbs, envDir, "maintain", "-data-dir", dataDir)
	updatePeak(peakSetup)
	if err != nil {
		return ProductionStorageReport{}, fmt.Errorf("候选二进制初始化部署失败: %w", err)
	}
	setupMs := time.Since(t1).Milliseconds()
	fmt.Fprintf(os.Stderr, "[production-storage] stage=setup scale=%d elapsed_ms=%d child_peak_mib=%.2f\n", options.Scale, setupMs, float64(peakSetup)/(1024*1024))

	// 2. Directly populate production-format SQLite tables in bounded prepared-statement batches.
	t0 := time.Now()
	written, err := seedProductionSQLite(ctx, dataDir, options.Scale, options.Dimensions, spaceID, profile)
	if err != nil {
		return ProductionStorageReport{}, err
	}
	fixtureWriteMs := time.Since(t0).Milliseconds()
	fmt.Fprintf(os.Stderr, "[production-storage] stage=sqlite_seed scale=%d profile=%s elapsed_ms=%d\n", options.Scale, profile, fixtureWriteMs)

	// 3. Execute candidate binary maintenance (vector block & two-level filter packing + reclaim).
	t2 := time.Now()
	peakMaintain, err := runCandidateBinary(ctx, binaryAbs, envDir, "maintain", "-data-dir", dataDir)
	updatePeak(peakMaintain)
	if err != nil {
		return ProductionStorageReport{}, fmt.Errorf("候选二进制维护归块失败: %w", err)
	}
	maintainMs := time.Since(t2).Milliseconds()
	fmt.Fprintf(os.Stderr, "[production-storage] stage=maintain scale=%d elapsed_ms=%d child_peak_mib=%.2f\n", options.Scale, maintainMs, float64(peakMaintain)/(1024*1024))

	authorityZipPath := filepath.Join(archiveDir, "authority.zip")
	t3 := time.Now()
	peakBackup, err := runCandidateBinary(ctx, binaryAbs, envDir, "backup", "-data-dir", dataDir, "-output", authorityZipPath)
	updatePeak(peakBackup)
	if err != nil {
		return ProductionStorageReport{}, fmt.Errorf("候选二进制权威备份导出失败: %w", err)
	}
	backupMs := time.Since(t3).Milliseconds()
	fmt.Fprintf(os.Stderr, "[production-storage] stage=backup scale=%d elapsed_ms=%d child_peak_mib=%.2f\n", options.Scale, backupMs, float64(peakBackup)/(1024*1024))

	if _, statErr := os.Stat(filepath.Join(dataDir, "state")); !errors.Is(statErr, os.ErrNotExist) {
		if statErr != nil {
			return ProductionStorageReport{}, statErr
		}
		return ProductionStorageReport{}, errors.New("迁移完成后仍残留旧派生目录 state/，拒绝双重计入存储体积")
	}

	t4 := time.Now()
	measured, err := measureCandidateDeployment(ctx, dataDir, archiveDir, authorityZipPath, options.Scale, spaceID, mode == ModeGate)
	if err != nil {
		return ProductionStorageReport{}, err
	}
	compactAndVerifyMs := time.Since(t4).Milliseconds()
	totalMs := time.Since(totalStart).Milliseconds()
	driverPeakBytes := currentProcessPeakWorkingSetBytes()
	fmt.Fprintf(os.Stderr, "[production-storage] stage=compact_and_verify scale=%d elapsed_ms=%d total_ms=%d driver_peak_mib=%.2f\n",
		options.Scale, compactAndVerifyMs, totalMs, float64(driverPeakBytes)/(1024*1024))
	if mode == ModeGate {
		if written.rawAssetBytes != Realistic20kRawAssetBytes || int64(options.Scale*options.Dimensions*4) != Realistic20kVectorBytes || written.logicalSHA256 != Realistic20kLogicalSHA256 {
			return ProductionStorageReport{}, fmt.Errorf("正式真实工作负载输入摘要或字节偏离冻结契约: raw=%d vec=%d logical=%s", written.rawAssetBytes, int64(options.Scale*options.Dimensions*4), written.logicalSHA256)
		}
	}
	measured.Breakdown.RawAssetBytes = written.rawAssetBytes
	vectorBytes := int64(options.Scale * options.Dimensions * 4)
	measured.Breakdown.VectorBytes = vectorBytes

	derivedBytes := measured.Breakdown.DerivedStorageBytes
	storageBytes := measured.Breakdown.CompactedFullSQLiteBytes + measured.Breakdown.AuxiliaryNonSQLiteBytes
	ratio := float64(derivedBytes) / float64(written.rawAssetBytes+vectorBytes)
	thresholdDigest := sha256.Sum256(thresholdBytes)

	expectedScale := thresholdDocument.Workload.Scale
	if mode == ModeDiagnostic {
		expectedScale = options.Scale
	}
	report := ProductionStorageReport{
		Schema:                 ProductionStorageReportSchema,
		GeneratorVersion:       ProductionGeneratorVersion,
		Mode:                   mode,
		WorkloadProfile:        profile,
		Candidate:              strings.TrimSpace(options.Candidate),
		BinarySHA256:           binaryInfo.SHA256,
		BinaryVersion:          binaryInfo.Version,
		ThresholdSHA256:        fmt.Sprintf("%x", thresholdDigest),
		ActiveComposition:      measured.ActiveComposition,
		ActiveKernelGeneration: measured.ActiveKernelGeneration,
		SQLiteFormat:           measured.SQLiteFormat,
		DerivedLayout:          measured.DerivedLayout,
		DerivedSchema:          measured.DerivedSchema,
		EmbeddingSpace:         measured.ActiveEmbeddingSpace,
		LogicalInputSHA256:     written.logicalSHA256,
		ImportFixtureSHA256:    written.importSHA256,
		MeasuredAt:             time.Now().UTC(),
		OS:                     runtime.GOOS,
		Arch:                   runtime.GOARCH,
		Scale:                  options.Scale,
		Dimensions:             options.Dimensions,
		RawAssetMiB:            float64(written.rawAssetBytes) / (1024 * 1024),
		VectorMiB:              float64(vectorBytes) / (1024 * 1024),
		DerivedMiB:             float64(derivedBytes) / (1024 * 1024),
		StorageMiB:             float64(storageBytes) / (1024 * 1024),
		DerivedRatio:           ratio,
		Telemetry: &ExecutionTelemetry{
			GOMAXPROCS:              2,
			GOMEMLIMITMiB:           192,
			PriorityClass:           prioClass,
			DriverPeakWorkingSetMiB: float64(driverPeakBytes) / (1024 * 1024),
			ChildPeakWorkingSetMiB:  float64(maxChildPeakBytes) / (1024 * 1024),
			FixtureWriteMs:          fixtureWriteMs,
			SetupMs:                 setupMs,
			MaintainMs:              maintainMs,
			BackupMs:                backupMs,
			CompactAndVerifyMs:      compactAndVerifyMs,
			TotalMs:                 totalMs,
		},
		WorkloadStats: written.workloadStats,
		Breakdown:     &measured.Breakdown,
	}
	report.Checks = []ProductionStorageCheck{
		{Name: "production-record-count", Passed: options.Scale == expectedScale, Actual: float64(options.Scale), Maximum: float64(expectedScale), Unit: "items"},
		{Name: "production-vector-dimensions", Passed: options.Dimensions == thresholdDocument.Workload.Dimensions, Actual: float64(options.Dimensions), Maximum: float64(thresholdDocument.Workload.Dimensions), Unit: "dimensions"},
		{Name: "active-sqlite-format", Passed: measured.SQLiteFormat == boundedstore.CurrentSQLiteFormat && measured.DerivedLayout == boundedstore.CurrentDerivedLayout && measured.DerivedSchema == boundedstore.CurrentDerivedSchema, Actual: float64(measured.SQLiteFormat), Maximum: float64(boundedstore.CurrentSQLiteFormat), Unit: "format"},
		{Name: "bounded-derived-storage", Passed: ratio <= thresholdDocument.Limits.DerivedRatio, Actual: ratio, Maximum: thresholdDocument.Limits.DerivedRatio, Unit: "ratio"},
	}
	report.Passed = true
	for _, check := range report.Checks {
		if !check.Passed {
			report.Passed = false
		}
	}
	if strings.TrimSpace(options.RetainDataDir) != "" {
		retainAbs, rErr := filepath.Abs(strings.TrimSpace(options.RetainDataDir))
		if rErr != nil {
			return ProductionStorageReport{}, rErr
		}
		if _, sErr := os.Stat(retainAbs); sErr == nil {
			return ProductionStorageReport{}, fmt.Errorf("retain-data-dir 目标路径已存在: %s", retainAbs)
		}
		if mkErr := os.MkdirAll(filepath.Dir(retainAbs), 0o700); mkErr != nil {
			return ProductionStorageReport{}, mkErr
		}
		if rnErr := os.Rename(dataDir, retainAbs); rnErr != nil {
			return ProductionStorageReport{}, fmt.Errorf("移动已验证生产数据目录至 %s 失败: %w", retainAbs, rnErr)
		}
	}
	return report, nil
}

func readCandidateEmbeddingSpace(binaryAbs string, expectedDims int) (string, error) {
	manifestPath := filepath.Join(filepath.Dir(binaryAbs), "embedding", "manifest.json")
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return "", fmt.Errorf("读取候选二进制相邻向量清单 (%s): %w", manifestPath, err)
	}
	var doc struct {
		Schema string `json:"schema"`
		Space  struct {
			ID         string `json:"id"`
			Dimensions int    `json:"dimensions"`
		} `json:"space"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", fmt.Errorf("解析候选向量清单: %w", err)
	}
	if doc.Schema != "ownward.embedding-bundle/v3" || strings.TrimSpace(doc.Space.ID) == "" {
		return "", errors.New("候选向量清单契约或空间标识无效")
	}
	if doc.Space.Dimensions != expectedDims {
		return "", fmt.Errorf("候选向量空间维度 (%d) 与工作负载维度 (%d) 不一致", doc.Space.Dimensions, expectedDims)
	}
	return strings.TrimSpace(doc.Space.ID), nil
}

func runCandidateBinary(ctx context.Context, binaryAbs, envDir string, args ...string) (int64, error) {
	profileDir := filepath.Join(envDir, "profile")
	appDataDir := filepath.Join(envDir, "appdata")
	localAppDataDir := filepath.Join(envDir, "localappdata")
	cfgDir := filepath.Join(envDir, "ownward-config")
	tmpDir := filepath.Join(envDir, "tmp")
	for _, d := range []string{profileDir, appDataDir, localAppDataDir, cfgDir, tmpDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return 0, err
		}
	}
	cmd := exec.CommandContext(ctx, binaryAbs, args...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	var filteredEnv []string
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(key) {
		case "OWNWARD_CONFIG_DIR", "OWNWARD_DATA_DIR", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "HOME", "XDG_CONFIG_HOME", "TMP", "TEMP", "GOMAXPROCS", "GOMEMLIMIT":
			continue
		default:
			filteredEnv = append(filteredEnv, kv)
		}
	}
	filteredEnv = append(filteredEnv,
		"OWNWARD_CONFIG_DIR="+cfgDir,
		"USERPROFILE="+profileDir,
		"APPDATA="+appDataDir,
		"LOCALAPPDATA="+localAppDataDir,
		"HOME="+profileDir,
		"XDG_CONFIG_HOME="+cfgDir,
		"TMP="+tmpDir,
		"TEMP="+tmpDir,
		"GOMAXPROCS=2",
		"GOMEMLIMIT=192MiB",
	)
	cmd.Env = filteredEnv
	peakBytes, err := runGentleChildAndMeasurePeakRSS(cmd)
	if err != nil {
		return peakBytes, fmt.Errorf("%v (stderr=%s)", err, strings.TrimSpace(errBuf.String()))
	}
	return peakBytes, nil
}

type fixtureWriteSummary struct {
	rawAssetBytes int64
	logicalSHA256 string
	importSHA256  string
	workloadStats *WorkloadCalibrationDisclosure
}

func computeDistributionStats(bodyLengths []int, totalUnits, totalGroundedLinks, totalUngrounded int) WorkloadDistributionStats {
	n := len(bodyLengths)
	if n == 0 {
		return WorkloadDistributionStats{}
	}
	sorted := append([]int(nil), bodyLengths...)
	sort.Ints(sorted)
	var sum int64
	for _, v := range sorted {
		sum += int64(v)
	}
	qRank := func(q float64) int {
		idx := int(math.Ceil(q*float64(n))) - 1
		if idx < 0 {
			idx = 0
		}
		if idx >= n {
			idx = n - 1
		}
		return sorted[idx]
	}
	return WorkloadDistributionStats{
		Records:                 n,
		MeanBodyBytes:           float64(sum) / float64(n),
		MinBodyBytes:            sorted[0],
		P10BodyBytes:            qRank(0.10),
		P50BodyBytes:            qRank(0.50),
		P90BodyBytes:            qRank(0.90),
		P95BodyBytes:            qRank(0.95),
		P99BodyBytes:            qRank(0.99),
		MaxBodyBytes:            sorted[n-1],
		MeanUnits:               float64(totalUnits) / float64(n),
		MeanGroundedLinks:       float64(totalGroundedLinks) / float64(n),
		MeanUngroundedRelations: float64(totalUngrounded) / float64(n),
	}
}

// ComputeProfileDigests computes the exact canonical logical and space-bound
// input digests of a synthetic production corpus without touching disk.
func ComputeProfileDigests(ctx context.Context, scale, dimensions int, spaceID, profile string) (int64, string, string, error) {
	generatedAt := time.Date(2026, 8, 18, 0, 0, 0, 0, time.UTC)
	logicalHasher := sha256.New()
	importHasher := sha256.New()
	var rawAssetBytes int64
	vecBuf := make([]byte, dimensions*4)
	for index := 0; index < scale; index++ {
		if err := ctx.Err(); err != nil {
			return 0, "", "", err
		}
		var asset domain.Information
		var record derived.Record
		if profile == ProfileRealistic {
			asset, record = realisticPerformanceValues(index, dimensions, spaceID, generatedAt)
		} else {
			asset, record = performanceValues(index, dimensions, spaceID, generatedAt)
		}
		encodedAsset, err := json.Marshal(asset)
		if err != nil {
			return 0, "", "", err
		}
		rawAssetBytes += int64(len(encodedAsset) + 1)
		_, _ = logicalHasher.Write(encodedAsset)
		_, _ = logicalHasher.Write([]byte{'\n'})
		_, _ = importHasher.Write(encodedAsset)
		_, _ = importHasher.Write([]byte{'\n'})

		vectors := record.Embedding
		record.Schema = boundedstore.CurrentDerivedSchema
		record.Embedding = nil
		for i, v := range vectors {
			binary.LittleEndian.PutUint32(vecBuf[i*4:], math.Float32bits(v))
		}
		canonRec := record
		canonRec.EmbeddingSpace = ""
		canonMeta, err := json.Marshal(canonRec)
		if err != nil {
			return 0, "", "", err
		}
		_, _ = logicalHasher.Write(canonMeta)
		_, _ = logicalHasher.Write(vecBuf)

		metaBytes, err := json.Marshal(record)
		if err != nil {
			return 0, "", "", err
		}
		_, _ = importHasher.Write(metaBytes)
		_, _ = importHasher.Write(vecBuf)
	}
	return rawAssetBytes, hex.EncodeToString(logicalHasher.Sum(nil)), hex.EncodeToString(importHasher.Sum(nil)), nil
}

// ComputeFrozenShortDigests computes the exact canonical logical and space-bound
// digests of the frozen short synthetic corpus without touching disk.
func ComputeFrozenShortDigests(ctx context.Context, scale, dimensions int, spaceID string) (int64, string, string, error) {
	return ComputeProfileDigests(ctx, scale, dimensions, spaceID, ProfileFrozenShort)
}

// ComputeRealisticDigests computes the exact canonical logical and space-bound
// digests of the empirical LongMemEval-calibrated realistic corpus without touching disk.
func ComputeRealisticDigests(ctx context.Context, scale, dimensions int, spaceID string) (int64, string, string, error) {
	return ComputeProfileDigests(ctx, scale, dimensions, spaceID, ProfileRealistic)
}

func seedProductionSQLite(ctx context.Context, dataDir string, scale, dimensions int, spaceID, profile string) (fixtureWriteSummary, error) {
	if dimensions != 512 {
		return fixtureWriteSummary{}, errors.New("现役 SQLite 生产存储仅支持 512 维向量")
	}
	generatedAt := time.Date(2026, 8, 18, 0, 0, 0, 0, time.UTC)
	logicalHasher := sha256.New()
	importHasher := sha256.New()
	var rawAssetBytes int64
	bodyLengths := make([]int, 0, scale)
	var totalUnits, totalGroundedLinks, totalUngrounded int
	vecBuf := make([]byte, dimensions*4)

	err := boundedstore.SeedProductionItems(ctx, dataDir, spaceID, scale, func(index int) (domain.Information, derived.Record) {
		var asset domain.Information
		var record derived.Record
		if profile == ProfileRealistic {
			asset, record = realisticPerformanceValues(index, dimensions, spaceID, generatedAt)
		} else {
			asset, record = performanceValues(index, dimensions, spaceID, generatedAt)
		}
		bodyLengths = append(bodyLengths, len(asset.Content))
		if record.Analysis.Organization != nil {
			totalUnits += len(record.Analysis.Organization.Units)
			totalGroundedLinks += len(record.Analysis.Organization.Links)
		}
		totalUngrounded += len(record.Analysis.Relations)

		encodedAsset, _ := json.Marshal(asset)
		rawAssetBytes += int64(len(encodedAsset) + 1)
		_, _ = logicalHasher.Write(encodedAsset)
		_, _ = logicalHasher.Write([]byte{'\n'})
		_, _ = importHasher.Write(encodedAsset)
		_, _ = importHasher.Write([]byte{'\n'})

		for i, v := range record.Embedding {
			binary.LittleEndian.PutUint32(vecBuf[i*4:], math.Float32bits(v))
		}
		metaRec := record
		metaRec.Schema = boundedstore.CurrentDerivedSchema
		metaRec.Embedding = nil

		canonRec := metaRec
		canonRec.EmbeddingSpace = ""
		canonMeta, _ := json.Marshal(canonRec)
		_, _ = logicalHasher.Write(canonMeta)
		_, _ = logicalHasher.Write(vecBuf)

		metaBytes, _ := json.Marshal(metaRec)
		_, _ = importHasher.Write(metaBytes)
		_, _ = importHasher.Write(vecBuf)
		return asset, record
	})
	if err != nil {
		return fixtureWriteSummary{}, err
	}

	disclosure := &WorkloadCalibrationDisclosure{
		Generated: computeDistributionStats(bodyLengths, totalUnits, totalGroundedLinks, totalUngrounded),
	}
	if profile == ProfileRealistic {
		disclosure.EmpiricalReference = &WorkloadDistributionStats{
			Records:                 4734,
			MeanBodyBytes:           10531.05,
			MinBodyBytes:            117,
			P10BodyBytes:            3393,
			P50BodyBytes:            10665,
			P90BodyBytes:            17244,
			P95BodyBytes:            18579,
			P99BodyBytes:            21019,
			MaxBodyBytes:            40848,
			MeanUnits:               1.82,
			MeanGroundedLinks:       2.71,
			MeanUngroundedRelations: 0,
		}
	}

	return fixtureWriteSummary{
		rawAssetBytes: rawAssetBytes,
		logicalSHA256: hex.EncodeToString(logicalHasher.Sum(nil)),
		importSHA256:  hex.EncodeToString(importHasher.Sum(nil)),
		workloadStats: disclosure,
	}, nil
}

type measuredDeployment struct {
	SQLiteFormat           int
	DerivedLayout          int
	DerivedSchema          string
	ActiveComposition      string
	ActiveKernelGeneration string
	ActiveEmbeddingSpace   string
	Breakdown              ProductionStorageBreakdown
}

func measureCandidateDeployment(ctx context.Context, dataDir, archiveDir, authorityZipPath string, expectedScale int, expectedSpace string, strictGate bool) (measuredDeployment, error) {
	var out measuredDeployment
	ptrBytes, err := os.ReadFile(filepath.Join(dataDir, "storage.json"))
	if err != nil {
		return out, fmt.Errorf("读取候选部署活动指针: %w", err)
	}
	var ptr struct {
		Format string `json:"format"`
		ID     string `json:"id"`
	}
	if err := json.Unmarshal(ptrBytes, &ptr); err != nil || strings.TrimSpace(ptr.ID) == "" {
		return out, errors.New("候选部署活动指针无效")
	}
	activeDBPath := filepath.Join(dataDir, "stores", ptr.ID, "ownward.sqlite")
	activeInfo, err := os.Stat(activeDBPath)
	if err != nil {
		return out, err
	}
	uncompactedBytes := activeInfo.Size()
	if walInfo, wErr := os.Stat(activeDBPath + "-wal"); wErr == nil {
		uncompactedBytes += walInfo.Size()
	}

	compactedPath := filepath.Join(archiveDir, "deployment-compacted.sqlite")
	if err := copySQLiteForCompaction(activeDBPath, compactedPath); err != nil {
		return out, err
	}
	db, err := sql.Open("sqlite", compactedPath)
	if err != nil {
		return out, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	var activeFreelist int64
	_ = db.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&activeFreelist)
	if _, err := db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE); VACUUM; PRAGMA wal_checkpoint(TRUNCATE);"); err != nil {
		return out, err
	}

	var sqliteFmt int
	if err := db.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='format'").Scan(&sqliteFmt); err != nil {
		return out, fmt.Errorf("读取活动数据库格式失败: %w", err)
	}
	// Read derived_layout and derived_schema strictly from store_compat without any constant fallback!
	var layoutStr, derivedSchema string
	if err := db.QueryRowContext(ctx, "SELECT value FROM store_compat WHERE key='derived_layout'").Scan(&layoutStr); err != nil {
		return out, fmt.Errorf("活动数据库缺少 store_compat.derived_layout 契约记录: %w", err)
	}
	derivedLayout, err := strconv.Atoi(strings.TrimSpace(layoutStr))
	if err != nil || derivedLayout <= 0 {
		return out, fmt.Errorf("活动数据库 store_compat.derived_layout 无效: %q", layoutStr)
	}
	if err := db.QueryRowContext(ctx, "SELECT value FROM store_compat WHERE key='derived_schema'").Scan(&derivedSchema); err != nil || strings.TrimSpace(derivedSchema) == "" {
		return out, fmt.Errorf("活动数据库缺少有效 store_compat.derived_schema: %w", err)
	}

	var authHeaderBytes []byte
	if err := db.QueryRowContext(ctx, "SELECT data FROM authority_header WHERE singleton=1").Scan(&authHeaderBytes); err != nil {
		return out, fmt.Errorf("读取活动数据库权威控制头失败: %w", err)
	}
	var ctrl contract.ControlState
	if err := json.Unmarshal(authHeaderBytes, &ctrl); err != nil {
		return out, fmt.Errorf("解析活动数据库权威控制头失败: %w", err)
	}
	if strings.TrimSpace(ctrl.ActiveComposition) == "" || strings.TrimSpace(ctrl.ActiveKernelGeneration) == "" {
		return out, errors.New("活动数据库权威控制头缺少组合或内核代次身份")
	}

	var activeSpace string
	if err := db.QueryRowContext(ctx, "SELECT g.space FROM derived_state d JOIN generations g ON g.id=d.generation WHERE d.singleton=1").Scan(&activeSpace); err != nil {
		return out, fmt.Errorf("读取活动数据库向量空间失败: %w", err)
	}
	if strings.TrimSpace(activeSpace) == "" || activeSpace != expectedSpace {
		return out, fmt.Errorf("活动数据库向量空间 (%q) 与候选制品向量空间 (%q) 不一致", activeSpace, expectedSpace)
	}

	var pageSize, pageCount int64
	_ = db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize)
	_ = db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pageCount)

	var liveAssets, activeOrgs, vecCount, memberCount, blockCount, filterPageCount, deltaCount int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM live_assets WHERE deleted=0").Scan(&liveAssets); err != nil {
		return out, err
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM derived_state d JOIN generations g ON g.id=d.generation JOIN organizations o ON o.gen_id=g.seq AND o.state='active' WHERE d.singleton=1`).Scan(&activeOrgs); err != nil {
		return out, err
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM vectors").Scan(&vecCount); err != nil {
		return out, err
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM vector_members m JOIN vector_blocks b ON b.id=m.block WHERE b.state='active'").Scan(&memberCount); err != nil {
		return out, err
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM vector_blocks WHERE state='active'").Scan(&blockCount); err != nil {
		return out, err
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM vector_filter_pages").Scan(&filterPageCount); err != nil {
		return out, err
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM vector_delta").Scan(&deltaCount); err != nil {
		return out, err
	}
	if liveAssets != expectedScale || activeOrgs != expectedScale || vecCount != expectedScale || memberCount != expectedScale || deltaCount != 0 {
		return out, fmt.Errorf("候选库派生完整性计数异常: expected=%d live=%d active_orgs=%d vectors=%d packed_members=%d delta=%d",
			expectedScale, liveAssets, activeOrgs, vecCount, memberCount, deltaCount)
	}

	var fullBlockCount, tailBlockCount, tailBlockMembers int
	bRows, bErr := db.QueryContext(ctx, `SELECT b.id, b.members, count(m.ordinal)
 FROM vector_blocks b LEFT JOIN vector_members m ON m.block=b.id
 WHERE b.state='active' GROUP BY b.id, b.members ORDER BY b.id`)
	if bErr != nil {
		return out, bErr
	}
	for bRows.Next() {
		var bid int64
		var mcnt, actualMembers int
		if sErr := bRows.Scan(&bid, &mcnt, &actualMembers); sErr != nil {
			bRows.Close()
			return out, sErr
		}
		if mcnt <= 0 || mcnt > 992 || actualMembers != mcnt {
			bRows.Close()
			return out, fmt.Errorf("向量块 %d 成员数无效或不一致 (declared=%d actual=%d)", bid, mcnt, actualMembers)
		}
		if mcnt == 992 {
			fullBlockCount++
		} else {
			tailBlockCount++
			tailBlockMembers = mcnt
		}
	}
	if err := bRows.Err(); err != nil {
		bRows.Close()
		return out, err
	}
	bRows.Close()

	expectedFullBlocks := expectedScale / 992
	expectedTailMembers := expectedScale % 992
	expectedTailBlocks := 0
	if expectedTailMembers > 0 {
		expectedTailBlocks = 1
	}
	expectedBlockCount := expectedFullBlocks + expectedTailBlocks
	if blockCount != expectedBlockCount || fullBlockCount != expectedFullBlocks || tailBlockCount != expectedTailBlocks || tailBlockMembers != expectedTailMembers {
		return out, fmt.Errorf("向量分块稳态结构不符: blocks=%d(want %d) full=%d(want %d) tail_blocks=%d(want %d) tail_members=%d(want %d)",
			blockCount, expectedBlockCount, fullBlockCount, expectedFullBlocks, tailBlockCount, expectedTailBlocks, tailBlockMembers, expectedTailMembers)
	}

	var level0Pages, level1Pages int
	fRows, fErr := db.QueryContext(ctx, `SELECT (key >> 15) & 1 AS lvl, count(*) FROM vector_filter_pages
 WHERE (key >> 16) IN (SELECT id FROM vector_blocks WHERE state='active') GROUP BY lvl`)
	if fErr != nil {
		return out, fErr
	}
	for fRows.Next() {
		var lvl, cnt int
		if sErr := fRows.Scan(&lvl, &cnt); sErr != nil {
			fRows.Close()
			return out, sErr
		}
		if lvl == 0 {
			level0Pages = cnt
		} else if lvl == 1 {
			level1Pages = cnt
		}
	}
	if err := fRows.Err(); err != nil {
		fRows.Close()
		return out, err
	}
	fRows.Close()

	expectedPerLevelPages := expectedFullBlocks*16 + (expectedTailMembers+61)/62
	if level0Pages != expectedPerLevelPages || level1Pages != expectedPerLevelPages || filterPageCount != 2*expectedPerLevelPages {
		return out, fmt.Errorf("两级向量筛选页结构不符: level0=%d level1=%d total=%d (want %d per level, %d total)",
			level0Pages, level1Pages, filterPageCount, expectedPerLevelPages, 2*expectedPerLevelPages)
	}

	var vectorsRootPage int64
	if err := db.QueryRowContext(ctx, "SELECT rootpage FROM sqlite_master WHERE type='table' AND name='vectors'").Scan(&vectorsRootPage); err != nil {
		return out, fmt.Errorf("查询主向量表根页失败: %w", err)
	}

	derivedObjects := map[string]int64{}
	overflowByObject := map[string]int64{}
	var postingsBytes, unusedTotal int64
	dbstatOK := false
	rows, qErr := db.QueryContext(ctx, `SELECT name,pagetype,count(*),coalesce(sum(unused),0) FROM dbstat GROUP BY name,pagetype`)
	if qErr == nil {
		dbstatOK = true
		derivedSet := map[string]bool{
			"generations": true, "derived_state": true, "organizations": true, "organizations_active": true,
			"organization_state": true, "organization_headers": true, "organization_chunks": true,
			"dependencies": true, "dependencies_input": true, "organization_contexts": true,
			"vectors": true, "vector_delta": true, "vector_delta_space": true,
			"vector_blocks": true, "vector_blocks_space": true, "block_state": true,
			"vector_members": true, "vector_member_owner": true, "vector_filter_pages": true,
			"derived_reclaim": true, "graph_links": true, "graph_forward": true, "graph_reverse": true,
			"graph_explicit": true, "graph_units": true, "graph_unit_fingerprint": true,
			"graph_names": true, "navigation_cursors": true, "cursor_expiry": true, "organization_heads": true,
		}
		for rows.Next() {
			var name, ptype string
			var cnt, unused int64
			if sErr := rows.Scan(&name, &ptype, &cnt, &unused); sErr != nil {
				rows.Close()
				return out, sErr
			}
			unusedTotal += unused
			bytesUsed := cnt * pageSize
			if name == "postings" || name == "postings_document" {
				postingsBytes += bytesUsed
			}
			if derivedSet[name] || strings.HasPrefix(name, "sqlite_autoindex_organization") || strings.HasPrefix(name, "sqlite_autoindex_generations") {
				derivedObjects[name] += bytesUsed
			}
			if ptype == "overflow" {
				overflowByObject[name] += cnt
			}
		}
		rows.Close()
		if overflowByObject["vector_blocks"] > 0 || overflowByObject["vector_filter_pages"] > 0 {
			return out, fmt.Errorf("定长派生表出现溢出页: vector_blocks=%d vector_filter_pages=%d",
				overflowByObject["vector_blocks"], overflowByObject["vector_filter_pages"])
		}
	} else if strictGate {
		return out, fmt.Errorf("正式门禁计量要求 SQLite dbstat 可用: %w", qErr)
	} else {
		// Fallback logical payload breakdown if dbstat virtual table is disabled in build.
		for _, item := range []struct {
			name, expr string
		}{
			{"vectors_payload", "coalesce(sum(length(data)+length(digest)),0) FROM vectors"},
			{"vector_blocks_payload", "coalesce(sum(length(header)+length(digest)),0) FROM vector_blocks"},
			{"vector_filter_pages_payload", "coalesce(sum(length(data)+length(digest)),0) FROM vector_filter_pages"},
			{"organization_headers_payload", "coalesce(sum(length(data)),0) FROM organization_headers"},
			{"organization_chunks_payload", "coalesce(sum(length(bytes)),0) FROM organization_chunks"},
			{"graph_links_payload", "coalesce(sum(length(source)+length(target)+length(type)+length(data)),0) FROM graph_links"},
			{"graph_units_payload", "coalesce(sum(length(id)+length(fingerprint)+length(data)),0) FROM graph_units"},
		} {
			var v int64
			_ = db.QueryRowContext(ctx, "SELECT "+item.expr).Scan(&v)
			derivedObjects[item.name] = v
		}
	}
	if err := db.Close(); err != nil {
		return out, err
	}

	vectorsBTreeDepth, err := measureSQLiteBTreeDepth(compactedPath, pageSize, vectorsRootPage, pageCount)
	if err != nil {
		return out, err
	}
	if strictGate && expectedScale == 20_000 && vectorsBTreeDepth < 3 {
		return out, fmt.Errorf("20,000 条正式门禁主向量表 B 树未达 3 层稳态 (depth=%d)", vectorsBTreeDepth)
	}

	compactedInfo, err := os.Stat(compactedPath)
	if err != nil {
		return out, err
	}
	compactedFullBytes := compactedInfo.Size()
	if pageSize != 16384 || pageCount <= 0 || compactedFullBytes != pageSize*pageCount {
		return out, fmt.Errorf("压实数据库页计量不一致: file=%d page_size=%d page_count=%d", compactedFullBytes, pageSize, pageCount)
	}
	authorityBytes, err := archiveSQLiteBytes(authorityZipPath)
	if err != nil {
		return out, err
	}
	if authorityBytes <= 0 || authorityBytes >= compactedFullBytes {
		return out, fmt.Errorf("权威备份体积异常: authority=%d compacted_full=%d", authorityBytes, compactedFullBytes)
	}
	auxBytes, err := nonSQLiteDirectorySize(dataDir)
	if err != nil {
		return out, err
	}
	derivedBytes := compactedFullBytes - authorityBytes

	out.SQLiteFormat = sqliteFmt
	out.DerivedLayout = derivedLayout
	out.DerivedSchema = derivedSchema
	out.ActiveComposition = ctrl.ActiveComposition
	out.ActiveKernelGeneration = ctrl.ActiveKernelGeneration
	out.ActiveEmbeddingSpace = activeSpace
	out.Breakdown = ProductionStorageBreakdown{
		ActiveUncompactedSQLiteBytes: uncompactedBytes,
		ActiveFreelistPages:          activeFreelist,
		CompactedFullSQLiteBytes:     compactedFullBytes,
		AuthorityBackupSQLiteBytes:   authorityBytes,
		DerivedStorageBytes:          derivedBytes,
		AuxiliaryNonSQLiteBytes:      auxBytes,
		PageSize:                     pageSize,
		CompactedPageCount:           pageCount,
		DBStatAvailable:              dbstatOK,
		PostingsBytes:                postingsBytes,
		DerivedObjectBytes:           derivedObjects,
		OverflowPagesByObject:        overflowByObject,
		UnusedBytesTotal:             unusedTotal,
		LiveAssetCount:               liveAssets,
		ActiveOrganizationCount:      activeOrgs,
		VectorCount:                  vecCount,
		PackedMemberCount:            memberCount,
		VectorBlockCount:             blockCount,
		FullVectorBlockCount:         fullBlockCount,
		TailVectorBlockMembers:       tailBlockMembers,
		VectorFilterPageCount:        filterPageCount,
		Level0FilterPageCount:        level0Pages,
		Level1FilterPageCount:        level1Pages,
		VectorsBTreeDepth:            vectorsBTreeDepth,
		VectorDeltaCount:             deltaCount,
	}
	return out, nil
}

func measureSQLiteBTreeDepth(dbPath string, pageSize, rootPage, totalPages int64) (int, error) {
	if pageSize < 512 || rootPage <= 0 || rootPage > totalPages {
		return 0, fmt.Errorf("无效的 B 树根页参数: page_size=%d root_page=%d total_pages=%d", pageSize, rootPage, totalPages)
	}
	f, err := os.Open(dbPath)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	pageBuf := make([]byte, pageSize)
	curPage := rootPage
	for depth := 1; depth <= 32; depth++ {
		if curPage <= 0 || curPage > totalPages {
			return 0, fmt.Errorf("B 树子页号越界: page=%d total=%d", curPage, totalPages)
		}
		if _, err := f.ReadAt(pageBuf, (curPage-1)*pageSize); err != nil {
			return 0, fmt.Errorf("读取 B 树页 %d 失败: %w", curPage, err)
		}
		hdrOff := 0
		if curPage == 1 {
			hdrOff = 100
		}
		if hdrOff+12 > len(pageBuf) {
			return 0, fmt.Errorf("B 树页头越界: page=%d", curPage)
		}
		flag := pageBuf[hdrOff]
		switch flag {
		case 0x0a, 0x0d: // index leaf (WITHOUT ROWID) or table leaf
			return depth, nil
		case 0x02, 0x05: // index interior or table interior
			cellCount := int(binary.BigEndian.Uint16(pageBuf[hdrOff+3 : hdrOff+5]))
			var nextPage uint32
			if cellCount == 0 {
				nextPage = binary.BigEndian.Uint32(pageBuf[hdrOff+8 : hdrOff+12])
			} else {
				if hdrOff+14 > len(pageBuf) {
					return 0, fmt.Errorf("B 树单元指针越界: page=%d", curPage)
				}
				cellOff := int(binary.BigEndian.Uint16(pageBuf[hdrOff+12 : hdrOff+14]))
				if cellOff == 0 {
					cellOff = 65536
				}
				if cellOff < hdrOff+12 || cellOff+4 > len(pageBuf) {
					return 0, fmt.Errorf("B 树内部页首单元偏移无效: page=%d offset=%d", curPage, cellOff)
				}
				nextPage = binary.BigEndian.Uint32(pageBuf[cellOff : cellOff+4])
			}
			curPage = int64(nextPage)
		default:
			return 0, fmt.Errorf("未知的 SQLite B 树页类型 0x%02x (page=%d)", flag, curPage)
		}
	}
	return 0, errors.New("SQLite B 树深度超过安全上限 32（疑似环路）")
}

func copySQLiteForCompaction(srcDB, dstDB string) error {
	if err := copySimpleFile(srcDB, dstDB); err != nil {
		return err
	}
	if info, err := os.Stat(srcDB + "-wal"); err == nil && info.Size() > 0 {
		if err := copySimpleFile(srcDB+"-wal", dstDB+"-wal"); err != nil {
			return err
		}
	}
	return nil
}

func copySimpleFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, cErr := io.Copy(out, in)
	return errors.Join(cErr, out.Sync(), out.Close())
}

// prepareReleaseFixture 直接构造现役 boundedstore SQLite 生产格式部署（512 维），
// 供包内单元测试快速校验格式转换、块封装与对称容量计量。
func prepareReleaseFixture(ctx context.Context, dataDir string, scale, dimensions int) (int64, int64, int64, error) {
	const spaceID = "production-storage-space"
	budget, err := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
	if err != nil {
		return 0, 0, 0, err
	}
	initControl := contract.ControlState{
		Schema: contract.ControlStateSchema, Revision: 1,
		ActiveComposition: "production-storage-fixture", ActiveKernelGeneration: "production-storage-kernel",
	}
	initStore, err := boundedstore.OpenDeployment(ctx, dataDir, boundedstore.DeploymentOptions{
		Options:     boundedstore.Options{Budget: budget},
		VectorSpace: spaceID,
		Initialize: func(ctx context.Context, s *boundedstore.Store, _ string) error {
			if _, err := s.OpenControlAuthority(ctx, initControl); err != nil {
				return err
			}
			return s.InitializeDeploymentSpace(ctx, spaceID)
		},
	})
	if err != nil {
		return 0, 0, 0, err
	}
	if err := initStore.Close(); err != nil {
		return 0, 0, 0, err
	}
	written, err := seedProductionSQLite(ctx, dataDir, scale, dimensions, spaceID, ProfileFrozenShort)
	if err != nil {
		return 0, 0, 0, err
	}
	store, err := boundedstore.OpenDeployment(ctx, dataDir, boundedstore.DeploymentOptions{
		Options:     boundedstore.Options{Budget: budget},
		VectorSpace: spaceID,
	})
	if err != nil {
		return 0, 0, 0, err
	}
	if _, statErr := os.Stat(filepath.Join(dataDir, "state")); !errors.Is(statErr, os.ErrNotExist) {
		_ = store.Close()
		if statErr != nil {
			return 0, 0, 0, statErr
		}
		return 0, 0, 0, errors.New("迁移完成后仍残留旧派生目录 state/，拒绝双重计入存储体积")
	}
	if err := store.PackAllVectors(ctx); err != nil {
		_ = store.Close()
		return 0, 0, 0, err
	}
	if err := store.DrainMaintenance(ctx); err != nil {
		_ = store.Close()
		return 0, 0, 0, err
	}
	archiveDir, err := os.MkdirTemp(filepath.Dir(dataDir), "production-storage-authority-*")
	if err != nil {
		_ = store.Close()
		return 0, 0, 0, err
	}
	defer os.RemoveAll(archiveDir)
	storeID := store.StoreID()
	archivePath := filepath.Join(archiveDir, "authority.zip")
	if err := store.ExportArchive(ctx, archivePath); err != nil {
		_ = store.Close()
		return 0, 0, 0, err
	}
	if err := store.Close(); err != nil {
		return 0, 0, 0, err
	}
	fullSQLiteBytes, err := compactedDeploymentSQLiteBytes(ctx, filepath.Join(dataDir, "stores", storeID, "ownward.sqlite"), filepath.Join(archiveDir, "deployment-compacted.sqlite"))
	if err != nil {
		return 0, 0, 0, err
	}
	authorityBytes, err := archiveSQLiteBytes(archivePath)
	if err != nil {
		return 0, 0, 0, err
	}
	auxBytes, err := nonSQLiteDirectorySize(dataDir)
	if err != nil {
		return 0, 0, 0, err
	}
	storageBytes := fullSQLiteBytes + auxBytes
	derivedBytes := fullSQLiteBytes - authorityBytes
	if derivedBytes < 0 {
		derivedBytes = 0
	}
	return written.rawAssetBytes, derivedBytes, storageBytes, nil
}

func nonSQLiteDirectorySize(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		base := entry.Name()
		if base == "ownward.sqlite" || base == "ownward.sqlite-wal" || base == "ownward.sqlite-shm" {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	return total, err
}

func compactedDeploymentSQLiteBytes(ctx context.Context, sourceDBPath, scratchDBPath string) (int64, error) {
	in, err := os.Open(sourceDBPath)
	if err != nil {
		return 0, err
	}
	out, err := os.OpenFile(scratchDBPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		_ = in.Close()
		return 0, err
	}
	_, copyErr := io.Copy(out, in)
	if err := errors.Join(copyErr, in.Close(), out.Sync(), out.Close()); err != nil {
		return 0, err
	}
	db, err := sql.Open("sqlite", scratchDBPath)
	if err != nil {
		return 0, err
	}
	db.SetMaxOpenConns(1)
	_, execErr := db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE); VACUUM; PRAGMA wal_checkpoint(TRUNCATE);")
	closeErr := db.Close()
	if err := errors.Join(execErr, closeErr); err != nil {
		return 0, err
	}
	info, err := os.Stat(scratchDBPath)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

func archiveSQLiteBytes(path string) (int64, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return 0, err
	}
	defer zr.Close()
	for _, f := range zr.File {
		if f.Name == "ownward.sqlite" {
			return int64(f.UncompressedSize64), nil
		}
	}
	return 0, errors.New("权威备份缺少 SQLite 数据文件")
}

func performanceValues(index, dimensions int, spaceID string, generatedAt time.Time) (domain.Information, derived.Record) {
	id := fmt.Sprintf("I%06d", index)
	contexts := []domain.Context(nil)
	if index%10 == 0 {
		platform := "windows"
		if index%20 == 0 {
			platform = "linux"
		}
		contexts = []domain.Context{{Key: "platform", Value: platform}}
	}
	asset := domain.Information{
		Schema: domain.AssetSchema, ID: id, Revision: 1, CreatedAt: generatedAt, UpdatedAt: generatedAt, Kind: domain.KindKnowledge,
		Content: fmt.Sprintf("长期个人信息 %d，主题 bucket%d，包含可复用的经验、方法和解决路径。", index, index%100), Contexts: contexts,
	}
	inferredContexts := make([]semantics.InferredContext, 0, len(contexts))
	for _, context := range contexts {
		inferredContexts = append(inferredContexts, semantics.InferredContext{Key: context.Key, Value: context.Value, Confidence: 1, Evidence: "performance fixture"})
	}
	analysis := semantics.Analysis{Contexts: inferredContexts}
	if index > 0 {
		analysis.Relations = []semantics.Relation{{Type: "related_to", TargetID: fmt.Sprintf("I%06d", index-1), Confidence: 0.95, Evidence: "performance fixture"}}
	}
	record := derived.Record{
		AssetID: id, AssetRevision: 1, GeneratedAt: generatedAt, Provider: "performance-fixture", Status: "ready",
		InputsKnown: true, Analysis: analysis, EmbeddingSpace: spaceID, Embedding: deterministicVector(index, dimensions),
	}
	return asset, record
}

func realisticTargetBodyBytes(index int) int {
	// Low-discrepancy golden-ratio stratification so every prefix N >= 100 reproduces
	// the empirical 4,734-document LongMemEval quantiles (P10=3393, P50=10665, P90=17244, mean≈10531).
	u := math.Mod((float64(index)+0.5)*0.6180339887498949, 1.0)
	knots := [...]struct {
		q float64
		b float64
	}{
		{0.000, 160},
		{0.010, 512},
		{0.047, 2048},
		{0.100, 3393},
		{0.250, 6400},
		{0.360, 8192},
		{0.500, 10665},
		{0.700, 13650},
		{0.900, 17244},
		{0.950, 18579},
		{0.990, 21019},
		{1.000, 34000},
	}
	for k := 1; k < len(knots); k++ {
		if u <= knots[k].q {
			t := (u - knots[k-1].q) / (knots[k].q - knots[k-1].q)
			return int(math.Round(knots[k-1].b + t*(knots[k].b-knots[k-1].b)))
		}
	}
	return 34000
}

func realisticUnitCount(index int) int {
	// Calibrated to empirical mean = 1.82 units/document (40*1 + 42*2 + 14*3 + 4*4 = 182 / 100).
	b := (index * 37) % 100
	switch {
	case b < 40:
		return 1
	case b < 82:
		return 2
	case b < 96:
		return 3
	default:
		return 4
	}
}

func realisticGroundedLinkBudget(index int) int {
	// Calibrated to empirical mean ≈ 2.71 grounded links/document.
	b := (index * 53) % 100
	switch {
	case b < 8:
		return 1
	case b < 41:
		return 2
	case b < 76:
		return 3
	case b < 95:
		return 4
	default:
		return 5
	}
}

var realisticRelationTypes = [...]string{"supports", "derived_from", "applies_in", "related_to"}

type realisticInvCacheEntry struct {
	valid       bool
	index       int
	generatedAt time.Time
	asset       domain.Information
	org         *semantics.Organization
}

var (
	realisticInvCacheMu sync.Mutex
	realisticInvCache   [32]realisticInvCacheEntry
)

func buildRealisticAssetAndInventory(index int, generatedAt time.Time) (domain.Information, *semantics.Organization) {
	if index >= 0 {
		slot := index & (len(realisticInvCache) - 1)
		realisticInvCacheMu.Lock()
		cached := realisticInvCache[slot]
		realisticInvCacheMu.Unlock()
		if cached.valid && cached.index == index && cached.generatedAt.Equal(generatedAt) {
			return cached.asset, cached.org
		}
	}
	id := fmt.Sprintf("I%06d", index)
	bucket := index % 250
	targetBytes := realisticTargetBodyBytes(index)
	unitCount := realisticUnitCount(index)
	if targetBytes < 420 && unitCount > 1 {
		unitCount = 1
	}

	var b strings.Builder
	b.Grow(targetBytes + 256)
	lead := fmt.Sprintf("专题记录 %s [dom_%03d]：复盘工程决策与约束依据。", id, bucket)
	b.WriteString(lead)
	b.WriteByte('\n')

	anchors := make([]string, unitCount)
	rawUnits := make([]semantics.SemanticUnit, 0, unitCount)
	for u := 0; u < unitCount; u++ {
		anchor := fmt.Sprintf("依据单元 %s-U%d：验证模块 tok_%04x 与状态不变量 inv_%04x 的边界行为。", id, u+1, (index*17+u*31)%65536, (index*29+u*43)%65536)
		anchors[u] = anchor
		b.WriteString(anchor)
		b.WriteByte('\n')
		mentionName := fmt.Sprintf("inv_%04x", (index*29+u*43)%65536)
		rawUnits = append(rawUnits, semantics.SemanticUnit{
			ID:        fmt.Sprintf("u%d", u+1),
			Statement: fmt.Sprintf("资产 %s 第 %d 项核心事实与可执行验证判据（分组 %03d）", id, u+1, bucket),
			Selector:  domain.TextSelector{Exact: anchor},
			Mentions: []semantics.Mention{{
				ID:       fmt.Sprintf("m%d", u+1),
				Name:     mentionName,
				Role:     "invariant",
				Selector: domain.TextSelector{Exact: mentionName},
			}},
		})
	}

	for para := 0; b.Len()+180 < targetBytes; para++ {
		fmt.Fprintf(&b, "P%03d [kw_%04x / vocab_%04x / sec_%03d]：记录对话上下文、测量结果、存储页利用率与故障恢复步骤（批次 %d-%d）。\n",
			para+1, (index*31+para*97)%32768, (index*59+para*131)%65536, (bucket+para)%128, index, para)
	}
	if rem := targetBytes - b.Len(); rem > 6 {
		b.WriteString("TAG:")
		b.WriteString(strings.Repeat("x", rem-5))
		b.WriteByte('\n')
	}
	content := b.String()

	contexts := []domain.Context{{Key: "domain", Value: fmt.Sprintf("group-%02d", index%16)}}
	if index%5 == 0 {
		contexts = append(contexts, domain.Context{Key: "platform", Value: "windows"})
	}
	asset := domain.Information{
		Schema: domain.AssetSchema, ID: id, Revision: 1, CreatedAt: generatedAt, UpdatedAt: generatedAt, Kind: domain.KindKnowledge,
		Content: content, Contexts: contexts,
	}
	invOrg, err := semantics.NormalizeOrganization(asset, &semantics.Organization{
		Schema: semantics.OrganizationSchema,
		Units:  rawUnits,
	}, nil)
	if err != nil {
		panic(fmt.Sprintf("realistic inventory normalization failed for %s: %v", id, err))
	}
	if index >= 0 {
		slot := index & (len(realisticInvCache) - 1)
		realisticInvCacheMu.Lock()
		realisticInvCache[slot] = realisticInvCacheEntry{
			valid:       true,
			index:       index,
			generatedAt: generatedAt,
			asset:       asset,
			org:         invOrg,
		}
		realisticInvCacheMu.Unlock()
	}
	return asset, invOrg
}

// realisticPerformanceValues synthesizes a deterministic multi-scale personal
// document with grounded semantic units and grounded cross-unit/cross-asset
// links calibrated to the empirical 4,734-document LongMemEval corpus.
func realisticPerformanceValues(index, dimensions int, spaceID string, generatedAt time.Time) (domain.Information, derived.Record) {
	asset, baseOrg := buildRealisticAssetAndInventory(index, generatedAt)
	id := asset.ID
	bucket := index % 250

	linkBudget := realisticGroundedLinkBudget(index)
	var links []semantics.GroundedLink
	var peers []semantics.Candidate
	var inputRefs []semantics.CandidateReference

	// 1. Intra-document grounded links between distinct units when unitCount >= 2.
	for u := 0; u+1 < len(baseOrg.Units) && len(links) < linkBudget; u++ {
		relType := realisticRelationTypes[(index+u)%len(realisticRelationTypes)]
		links = append(links, semantics.GroundedLink{
			Type:    relType,
			Meaning: fmt.Sprintf("文档 %s 内部单元 %d 对单元 %d 提供直接实证支撑与推演衔接。", id, u+1, u+2),
			Source:  semantics.GraphEndpoint{AssetID: id, Revision: 1, UnitID: baseOrg.Units[u].ID},
			Target:  semantics.GraphEndpoint{AssetID: id, Revision: 1, UnitID: baseOrg.Units[u+1].ID},
		})
	}

	// 2. Cross-document grounded links referencing published units of earlier assets (< index).
	prevSteps := [...]int{1, 2, 5, 11, 23}
	seenPeer := map[int]bool{}
	for _, step := range prevSteps {
		if len(links) >= linkBudget {
			break
		}
		prevIdx := index - step
		if prevIdx < 0 || seenPeer[prevIdx] {
			continue
		}
		seenPeer[prevIdx] = true
		pAsset, pOrg := buildRealisticAssetAndInventory(prevIdx, generatedAt)
		peers = append(peers, semantics.Candidate{
			ID:           pAsset.ID,
			Revision:     1,
			Content:      pAsset.Content,
			Organization: pOrg,
		})
		inputRefs = append(inputRefs, semantics.CandidateReference{
			ID:                   pAsset.ID,
			Revision:             1,
			OrganizationSnapshot: pOrg.Snapshot,
		})
		for pu := 0; pu < len(pOrg.Units) && len(links) < linkBudget; pu++ {
			srcUnit := baseOrg.Units[(len(links))%len(baseOrg.Units)]
			relType := realisticRelationTypes[(index+len(links))%len(realisticRelationTypes)]
			links = append(links, semantics.GroundedLink{
				Type:    relType,
				Meaning: fmt.Sprintf("资产 %s 的单元与前序资料 %s 第 %d 单元构成跨文档有据关联与证据演进。", id, pAsset.ID, pu+1),
				Source:  semantics.GraphEndpoint{AssetID: id, Revision: 1, UnitID: srcUnit.ID},
				Target:  semantics.GraphEndpoint{AssetID: pAsset.ID, Revision: 1, UnitID: pOrg.Units[pu].ID},
			})
		}
	}

	fullOrg, err := semantics.NormalizeOrganization(asset, &semantics.Organization{
		Schema: semantics.OrganizationSchema,
		Units:  baseOrg.Units,
		Links:  links,
	}, peers)
	if err != nil {
		panic(fmt.Sprintf("realistic organization normalization failed for %s: %v", id, err))
	}

	inferredContexts := make([]semantics.InferredContext, 0, len(asset.Contexts))
	for _, c := range asset.Contexts {
		inferredContexts = append(inferredContexts, semantics.InferredContext{Key: c.Key, Value: c.Value, Confidence: 0.98, Evidence: "realistic profile"})
	}
	leadLine, _, _ := strings.Cut(asset.Content, "\n")
	analysis := semantics.Analysis{
		Summary:      leadLine,
		Cues:         []semantics.Cue{{Text: fmt.Sprintf("dom_%03d 工程约束", bucket), Kind: "intent"}},
		Topics:       []string{fmt.Sprintf("dom_%03d", bucket), "storage-architecture"},
		Contexts:     inferredContexts,
		Organization: fullOrg,
	}
	record := derived.Record{
		AssetID: id, AssetRevision: 1, GeneratedAt: generatedAt, Provider: "realistic-profile-fixture", Status: "ready",
		InputsKnown: true, InputAssets: inputRefs, Analysis: analysis, EmbeddingSpace: spaceID, Embedding: deterministicVector(index, dimensions),
	}
	return asset, record
}

func deterministicVector(seed, dimensions int) []float32 {
	vector := make([]float32, dimensions)
	state := uint64(seed + 1)
	length := float64(0)
	for index := range vector {
		state ^= state << 13
		state ^= state >> 7
		state ^= state << 17
		value := float32(int64(state%2_000_001)-1_000_000) / 1_000_000
		vector[index] = value
		length += float64(value * value)
	}
	divisor := float32(math.Sqrt(length))
	for index := range vector {
		vector[index] /= divisor
	}
	return vector
}
