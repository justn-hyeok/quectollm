# Embedded Node.js runtime

QuectoLLM embeds a minimal Node.js runtime so the WorkBuddy gateway sidecar and
the official CLI package installer can run without a system Node.js or npm.

- Archive: `node-v26.13.1-darwin-arm64.tar.zst`
- Source: official `node-v26.13.1-darwin-arm64.tar.xz` from
  <https://nodejs.org/dist/v26.13.1/> (SHA-256
  `af6202f5370a3a5209e85dc543758dfd9f44c8726626a236730cd603a67a8559`)
- Archive SHA-256:
  `7844c886f00ae773596c2b10ae5f1eaf55d12ac3e938480af24060413108cbe9`
- Contents: `bin/node`, small `bin/npm` and `bin/npx` wrappers, npm without
  `man` pages, and `LICENSE` (also copied to `NODE-LICENSE`).

The archive is compressed with zstd and is extracted once to the OS config
directory under `QuectoLLM/workbuddy-node/<version>-<platform>` on first use.
The Go source verifies the archive SHA-256 in tests and checks the extracted
`node --version` before using it.

To regenerate the archive from the official distribution:

1. Download and verify `node-v26.13.1-darwin-arm64.tar.xz` and
   `SHASUMS256.txt` from <https://nodejs.org/dist/v26.13.1/>.
2. Extract it and create a tar archive containing `bin/node`, `LICENSE`, and
   `lib/node_modules/npm` without `man` directories or symlinks. Add executable
   `bin/npm` and `bin/npx` shell wrappers that run npm's `npm-cli.js` and
   `npx-cli.js` with the sibling `bin/node`.
3. Compress the tar with `zstd -19 --long=27`, then update the archive name,
   SHA-256, and version constants in `workbuddy_node_darwin_arm64.go`.
