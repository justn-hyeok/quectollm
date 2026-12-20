//go:build !darwin || !cgo

package main

import "log"

func localSetup(*catalogStore) *setupService { return nil }
func menu(string)                            { log.Fatal("tray requires macOS with cgo") }
