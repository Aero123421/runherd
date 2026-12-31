//go:build !linux

package cli

func validateAgentDirs([]string) error { return nil }
