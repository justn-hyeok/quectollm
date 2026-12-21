package main

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

// workbuddyNodeRuntime describes the Node.js runtime used to run the
// workbuddy-cli-gateway sidecar and install the official CLI package.
type workbuddyNodeRuntime struct {
	Node   string
	Npm    string
	BinDir string
	Source string
}

func workbuddyNodeRuntimeRoot() string {
	config, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(config, "QuectoLLM", "workbuddy-node")
}

func executableFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0
}

func resolveWorkbuddyNodeRuntime() (workbuddyNodeRuntime, error) {
	if len(workbuddyEmbeddedNodeArchive) > 0 {
		rt, err := embeddedWorkbuddyNodeRuntime()
		if err == nil {
			return rt, nil
		}
		log.Print("workbuddy gateway: embedded Node.js runtime unavailable, falling back to system node: ", err)
	}
	return systemWorkbuddyNodeRuntime()
}

func embeddedWorkbuddyNodeRuntime() (workbuddyNodeRuntime, error) {
	root := workbuddyNodeRuntimeRoot()
	if root == "" {
		return workbuddyNodeRuntime{}, errors.New("cannot resolve config directory")
	}
	dir := filepath.Join(root, workbuddyEmbeddedNodeVersion+"-"+workbuddyEmbeddedNodePlatform)
	node := filepath.Join(dir, "bin", "node")
	npm := filepath.Join(dir, "bin", "npm")
	marker := filepath.Join(dir, ".quecto-node-runtime")
	expected := workbuddyEmbeddedNodeVersion + " " + workbuddyEmbeddedNodePlatform + " " + workbuddyEmbeddedNodeArchiveSHA256
	if data, err := os.ReadFile(marker); err == nil && strings.TrimSpace(string(data)) == expected && executableFile(node) && executableFile(npm) {
		return workbuddyNodeRuntime{Node: node, Npm: npm, BinDir: filepath.Dir(node), Source: "embedded"}, nil
	}
	log.Print("workbuddy gateway: extracting embedded Node.js ", workbuddyEmbeddedNodeVersion, " runtime (one time)")
	if err := extractWorkbuddyNodeRuntime(root, dir, marker, expected, workbuddyEmbeddedNodeArchive, workbuddyEmbeddedNodeVersion); err != nil {
		return workbuddyNodeRuntime{}, err
	}
	return workbuddyNodeRuntime{Node: node, Npm: npm, BinDir: filepath.Dir(node), Source: "embedded"}, nil
}

func extractWorkbuddyNodeRuntime(root, target, marker, markerValue string, archive []byte, version string) error {
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(root, ".extract-")
	if err != nil {
		return err
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(tmp)
		}
	}()
	if err := extractWorkbuddyNodeArchive(tmp, archive); err != nil {
		return err
	}
	node := filepath.Join(tmp, "bin", "node")
	got, major, err := workbuddyNodeVersion(node)
	if err != nil {
		return err
	}
	if version != "" {
		if got != version {
			return fmt.Errorf("embedded node version mismatch: got %s, want %s", got, version)
		}
	} else if major < 22 {
		return fmt.Errorf("node >=22 required (found %s)", got)
	}
	if !executableFile(filepath.Join(tmp, "bin", "npm")) {
		return errors.New("embedded node runtime is missing bin/npm")
	}
	if err := os.WriteFile(filepath.Join(tmp, filepath.Base(marker)), []byte(markerValue+"\n"), 0600); err != nil {
		return err
	}
	if err := os.RemoveAll(target); err != nil {
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		return err
	}
	keep = true
	return nil
}

func extractWorkbuddyNodeArchive(dir string, archive []byte) error {
	decoder, err := zstd.NewReader(bytes.NewReader(archive))
	if err != nil {
		return fmt.Errorf("cannot open embedded node archive: %w", err)
	}
	defer decoder.Close()
	tr := tar.NewReader(decoder)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("cannot read embedded node archive: %w", err)
		}
		name := filepath.Clean(filepath.FromSlash(hdr.Name))
		if name == "." || name == "" || filepath.IsAbs(name) || name == ".." || strings.HasPrefix(name, ".."+string(filepath.Separator)) {
			return fmt.Errorf("invalid path in embedded node archive: %q", hdr.Name)
		}
		target := filepath.Join(dir, name)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0700); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
				return err
			}
			mode := os.FileMode(0600)
			if hdr.Mode&0111 != 0 {
				mode = 0700
			}
			file, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(file, tr)
			closeErr := file.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			if err := os.Chmod(target, mode); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported entry type in embedded node archive: %q", hdr.Name)
		}
	}
}

var workbuddyNodeVersionPattern = regexp.MustCompile(`^v(\d+)\.`)

func parseWorkbuddyNodeVersion(output string) (string, int, error) {
	version := strings.TrimSpace(output)
	match := workbuddyNodeVersionPattern.FindStringSubmatch(version)
	if match == nil {
		return version, 0, fmt.Errorf("unrecognized node version %q", version)
	}
	major, err := strconv.Atoi(match[1])
	if err != nil {
		return version, 0, err
	}
	return version, major, nil
}

func workbuddyNodeVersion(node string) (string, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, node, "--version").Output()
	if err != nil {
		return "", 0, fmt.Errorf("cannot run node: %w", err)
	}
	return parseWorkbuddyNodeVersion(string(output))
}

func systemWorkbuddyNodeRuntime() (workbuddyNodeRuntime, error) {
	node, err := exec.LookPath("node")
	if err != nil {
		return workbuddyNodeRuntime{}, errors.New("embedded Node.js runtime is not available for this platform and node (>=22) was not found")
	}
	version, major, err := workbuddyNodeVersion(node)
	if err != nil {
		return workbuddyNodeRuntime{}, err
	}
	if major < 22 {
		return workbuddyNodeRuntime{}, fmt.Errorf("node >=22 is required for the workbuddy gateway sidecar (found %s)", version)
	}
	npm, _ := exec.LookPath("npm")
	return workbuddyNodeRuntime{Node: node, Npm: npm, BinDir: filepath.Dir(node), Source: "system"}, nil
}

func workbuddyPathWith(binDir string) string {
	current := os.Getenv("PATH")
	if binDir == "" {
		return current
	}
	dir := filepath.Clean(binDir)
	parts := make([]string, 0, len(filepath.SplitList(current))+1)
	parts = append(parts, dir)
	for _, entry := range filepath.SplitList(current) {
		if entry == "" || filepath.Clean(entry) == dir {
			continue
		}
		parts = append(parts, entry)
	}
	return strings.Join(parts, string(os.PathListSeparator))
}
