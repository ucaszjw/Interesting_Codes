//go:build !darwin && !windows

package main

// notifyDesktop is a no-op on platforms without a desktop notification path.
func notifyDesktop(title, message string) error { return nil }
