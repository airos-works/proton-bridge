#!/usr/bin/env bash
# Build the engine helper of a mail client (cmd/mail-engine) alone: no
# launcher, no GUI. Source env.sh first, or provide native Haiku Go/CC/CXX.
set -euo pipefail
ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)
cd "$ROOT"
[[ $(go env GOOS) == haiku ]] || { echo 'Use a Haiku-capable Go toolchain and GOOS=haiku' >&2; exit 1; }
OUT=${BRIDGE_BUILD_DIR:-$ROOT/build-haiku}
mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)
go mod vendor
python3 tools/haiku/prepare-vendor.py
make gofiles
version=${BRIDGE_APP_VERSION:-$(utils/bridge_app_version.sh)}
revision=${BRIDGE_REVISION:-$(git describe --always --dirty --match "")}
prefix=github.com/ProtonMail/proton-bridge/v3/internal/constants
ldflags="-s -w -X $prefix.Version=$version -X $prefix.Revision=$revision -X $prefix.BuildEnv=dev -X '$prefix.FullAppName=Proton Mail Bridge'"
go build -p "${JOBS:-8}" -trimpath -ldflags "$ldflags" -o "$OUT/mail-engine" ./cmd/mail-engine
printf 'Built the mail engine helper %s (%s) in %s\n' "$version" "$revision" "$OUT"
