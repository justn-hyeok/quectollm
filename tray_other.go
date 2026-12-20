//go:build !darwin || !cgo

package main

import "log"

func localSetup(*catalogStore) *setupService { return nil }
func menu(string)                            { log.Fatal("tray requires macOS with cgo") }

func readProviderKey(string, bool) (string, bool) { return "", true }
func saveProviderKey(string, string) bool         { return false }
