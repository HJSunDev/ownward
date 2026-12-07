//go:build !windows && !linux

package boundedstore

import "errors"

func publishNoOverwriteFallback(_, _ string) error {
	return errors.New("当前卷不支持硬链接或同卷原子防覆盖发布，请先导出至本地卷再拷贝")
}
