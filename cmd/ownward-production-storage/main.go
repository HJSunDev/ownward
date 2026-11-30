package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/HJSunDev/ownward/internal/performance"
)

func main() {
	performance.ApplyGentleResourcePolicy(2, 192<<20)
	binary := flag.String("binary", "", "候选发布二进制")
	candidate := flag.String("candidate", "", "完整候选提交哈希")
	scale := flag.Int("scale", 20_000, "生产信息数量")
	dimensions := flag.Int("dimensions", 512, "第一版向量维度")
	thresholds := flag.String("thresholds", "benchmarks/acceptance/suite/adapters/product_resource/thresholds.json", "完整交付资源阈值")
	workspace := flag.String("workspace", "", "位于非系统盘的临时工作目录")
	profile := flag.String("profile", performance.ProfileRealistic, "工作负载档位（realistic 或 frozen-short）")
	diagnostic := flag.Bool("diagnostic", false, "启用快速诊断样本模式（不作为正式门禁报告）")
	retainDataDir := flag.String("retain-data-dir", "", "可选：在门禁测量完成后将已验证的空目录路径接收完整生产数据目录（供后续只读复制基准复用）")
	timeout := flag.Duration("timeout", 0, "硬超时上限（默认 realistic 为 15m，frozen-short 为 3m）")
	output := flag.String("output", "", "报告输出文件")
	flag.Parse()
	if *output == "" {
		fmt.Fprintln(os.Stderr, "ownward-production-storage: 必须提供 --output")
		os.Exit(2)
	}
	maxTimeout := 15 * time.Minute
	if *profile == performance.ProfileFrozenShort {
		maxTimeout = 3 * time.Minute
	}
	effectiveTimeout := *timeout
	if effectiveTimeout < 0 || effectiveTimeout > maxTimeout {
		fmt.Fprintf(os.Stderr, "ownward-production-storage: --timeout (%s) 无效或超出当前档位硬上限 (%s)\n", effectiveTimeout, maxTimeout)
		os.Exit(2)
	}
	if effectiveTimeout == 0 {
		effectiveTimeout = maxTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), effectiveTimeout)
	defer cancel()
	report, err := performance.RunProductionStorage(ctx, performance.ProductionStorageOptions{
		Scale:         *scale,
		Dimensions:    *dimensions,
		Thresholds:    *thresholds,
		BinaryPath:    *binary,
		Candidate:     *candidate,
		Workspace:     *workspace,
		Profile:       *profile,
		Diagnostic:    *diagnostic,
		RetainDataDir: *retainDataDir,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "ownward-production-storage:", err)
		os.Exit(2)
	}
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "ownward-production-storage:", err)
		os.Exit(2)
	}
	encoded = append(encoded, '\n')
	temporary := *output + ".tmp"
	if err := os.WriteFile(temporary, encoded, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "ownward-production-storage:", err)
		os.Exit(2)
	}
	if err := os.Rename(temporary, *output); err != nil {
		fmt.Fprintln(os.Stderr, "ownward-production-storage:", err)
		os.Exit(2)
	}
	fmt.Print(string(encoded))
	if !report.Passed {
		os.Exit(1)
	}
}
