//go:build !darwin || !cgo

package main

import "log"

func menu(string) { log.Fatal("tray requires macOS with cgo") }
