package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const desktopSchema = "ownward.desktop/v1"

type Config struct {
	DataDir string
	System  string
}

type desktopBinding struct {
	System string `json:"system"`
	Data   string `json:"data"`
}

type desktopState struct {
	Revision   uint64          `json:"revision,omitempty"`
	Schema     string          `json:"schema"`
	Release    string          `json:"release"`
	Executable string          `json:"executable"`
	Binding    *desktopBinding `json:"binding,omitempty"`
	Desktop    bool            `json:"desktop"`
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

// DesktopStatePath returns the read-only discovery path for legacy desktop.json
// bindings created by prior installations.
func DesktopStatePath() (string, error) {
	account, err := AccountRoot()
	if err != nil {
		return "", err
	}
	path := filepath.Join(account, "desktop.json")
	if _, err := os.Stat(path); err == nil {
		return path, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	legacy := filepath.Join(base, "Ownward", "desktop.json")
	if _, err := os.Stat(legacy); err == nil {
		if e := validateSharedDirectory(filepath.Dir(legacy)); e != nil {
			return "", e
		}
		return legacy, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return path, nil
}

func loadDesktopState(path string) (desktopState, error) {
	f, err := os.Open(path)
	if err != nil {
		return desktopState{}, err
	}
	defer f.Close()
	var state desktopState
	d := json.NewDecoder(io.LimitReader(f, 16<<10))
	d.DisallowUnknownFields()
	if err = d.Decode(&state); err != nil {
		return state, fmt.Errorf("安装记录不可读: %w", err)
	}
	if state.Schema != desktopSchema || !filepath.IsAbs(state.Executable) || state.Release == "" {
		return state, errors.New("安装记录无效")
	}
	if state.Binding != nil && (state.Binding.System == "" || !filepath.IsAbs(state.Binding.Data)) {
		return state, errors.New("资料位置记录无效")
	}
	if err = d.Decode(new(any)); err != io.EOF {
		return state, errors.New("安装记录包含多余内容")
	}
	return state, nil
}

func Load(override string) (Config, error) {
	dir := strings.TrimSpace(override)
	if dir == "" {
		dir = strings.TrimSpace(os.Getenv("OWNWARD_DATA_DIR"))
	}
	if dir == "" {
		path, err := DesktopStatePath()
		if err != nil {
			return Config{}, err
		}
		state, err := loadDesktopState(path)
		if err == nil && state.Binding != nil {
			return Config{DataDir: state.Binding.Data, System: state.Binding.System}, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return Config{}, fmt.Errorf("日常入口记录需要修复: %w", err)
		}
	}
	if dir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return Config{}, fmt.Errorf("确定默认数据目录: %w", err)
		}
		dir = filepath.Join(base, "Ownward")
		// Retain an existing pre-entry library. New data uses the independent
		// account location rather than a host's virtualized AppData directory.
		if _, err := os.Stat(filepath.Join(dir, "storage.json")); errors.Is(err, os.ErrNotExist) {
			if _, err := os.Stat(filepath.Join(dir, "authority", "control.json")); errors.Is(err, os.ErrNotExist) {
				account, e := AccountRoot()
				if e != nil {
					return Config{}, e
				}
				dir = filepath.Join(account, "Library")
			}
		}
	}
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return Config{}, fmt.Errorf("解析数据目录: %w", err)
	}
	return Config{DataDir: absolute}, nil
}
