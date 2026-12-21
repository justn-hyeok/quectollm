//go:build darwin && arm64

package main

import _ "embed"

// The archive is the official Node.js macOS arm64 distribution reduced to the
// node binary, npm and their licenses. It is extracted on first use.
//
//go:embed workbuddy-gateway/runtime/node-v26.13.1-darwin-arm64.tar.zst
var workbuddyEmbeddedNodeArchive []byte

const (
	workbuddyEmbeddedNodePlatform      = "darwin-arm64"
	workbuddyEmbeddedNodeVersion       = "v26.13.1"
	workbuddyEmbeddedNodeArchiveSHA256 = "7844c886f00ae773596c2b10ae5f1eaf55d12ac3e938480af24060413108cbe9"
)
