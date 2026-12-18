//go:build !linux

package main

// setNotDumpable has nothing to do outside Linux, where the runner is deployed.
func setNotDumpable() error { return nil }
