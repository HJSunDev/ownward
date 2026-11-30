//go:build !windows

package config

func validateSharedDirectory(string) error {
	return nil
}
