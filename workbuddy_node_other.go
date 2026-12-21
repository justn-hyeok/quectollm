//go:build !darwin || !arm64

package main

var workbuddyEmbeddedNodeArchive []byte

const (
	workbuddyEmbeddedNodePlatform      = ""
	workbuddyEmbeddedNodeVersion       = ""
	workbuddyEmbeddedNodeArchiveSHA256 = ""
)
