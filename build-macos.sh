#!/bin/sh
# Run in the logged-in macOS session so codesign can use the login keychain.
set -eu
cd "$(dirname "$0")"
identity=${QUECTO_SIGN_IDENTITY:-$(git config --local --get quecto.signingIdentity || true)}
if [ -z "$identity" ] || [ "$identity" = "-" ]; then
    echo "Set QUECTO_SIGN_IDENTITY or git config quecto.signingIdentity to a signing certificate." >&2
    exit 1
fi

tmp=$(mktemp -d ./.quecto-build.XXXXXXXX)
trap 'rm -f "$tmp/quectollm"; rmdir "$tmp"' EXIT
CGO_ENABLED=1 go build -o "$tmp/quectollm" .
codesign --force --options runtime --timestamp=none --identifier me.justn.quectollm --sign "$identity" "$tmp/quectollm"
codesign --verify --strict --requirement='=identifier "me.justn.quectollm" and anchor apple generic' "$tmp/quectollm"
mv -f "$tmp/quectollm" ./quectollm
