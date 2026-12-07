package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type Config struct {
	DataDir string
}

// AccountRoot stays outside Windows package AppData virtualization so CLI, MCP
// hosts, and user terminals see the same default account directory.
func AccountRoot() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if strings.EqualFold(filepath.Clean(base), filepath.Join(home, "AppData", "Roaming")) {
			return filepath.Join(home, ".ownward"), nil
		}
	}
	return filepath.Join(base, "Ownward"), nil
}

func Load(override string) (Config, error) {
	dir := strings.TrimSpace(override)
	if dir == "" {
		dir = strings.TrimSpace(os.Getenv("OWNWARD_DATA_DIR"))
	}
	if dir == "" {
		account, err := AccountRoot()
		if err != nil {
			return Config{}, fmt.Errorf("确定默认数据目录: %w", err)
		}
		dir = filepath.Join(account, "Library")
	}
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return Config{}, fmt.Errorf("解析数据目录: %w", err)
	}
	return Config{DataDir: absolute}, nil
}
