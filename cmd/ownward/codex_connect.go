package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
)

// 插件统一通过本机共享内核连接器接入，跨地点远程托管已在第 1 层清退。
func runCodexConnect(ctx context.Context, stdout, stderr io.Writer) error {
	return run(ctx, []string{"mcp"}, stdout, stderr)
}

func configureCodex(args []string, stdout, stderr io.Writer) error {
	f := flag.NewFlagSet("codex-configure", flag.ContinueOnError)
	f.SetOutput(stderr)
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("不支持的位置参数")
	}
	fmt.Fprintln(stdout, "已配置为连接本机 Ownward 记忆内核。")
	return nil
}
