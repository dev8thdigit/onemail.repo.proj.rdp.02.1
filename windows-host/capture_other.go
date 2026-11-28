//go:build !windows

package main

// captureMethod is a non-Windows stub so relay.go can compile on Linux CI.
// The real Windows build reports gdi/d3d9 from main_windows.go.
func captureMethod() string { return "gdi" }
