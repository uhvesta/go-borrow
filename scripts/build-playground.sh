#!/usr/bin/env bash
# Builds the generated assets of the docs playground (docs/playground.md) into
# docs/playground/. None of them are committed; the Docs workflow runs this
# before `mkdocs build`.
#
#   go-borrow.wasm      the checker (cmd/go-borrow-wasm)
#   exports.zip         host export data the checker type-checks imports against
#   wasm_exec.js        the Go runtime glue, matching the Go that built the wasm
#   compile.wasm.gz     cmd/compile built for js/wasm   } the in-browser Go
#   link.wasm.gz        cmd/link built for js/wasm      } toolchain behind Run
#   gopkg.bin.gz        PACKAGES and their dependencies precompiled for js/wasm
#   sizes.json          byte size of each download, for the progress bars
#
# Go comes from Bazel's registered SDK (@rules_go//go), so the playground is
# built by the same Go as everything else. Set GO to use another go binary.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUT="${REPO_ROOT}/docs/playground"
cd "${REPO_ROOT}"

# The packages playground programs may import. Keep in sync with the import
# note in docs/playground.md.
PACKAGES=(
  bufio bytes context errors fmt io os slices sort strconv strings sync
  sync/atomic time
)
OWN=github.com/uhvesta/go-borrow/own

if [[ -n "${GO:-}" ]]; then
  go() { "${GO}" "$@"; }
else
  go() { "${REPO_ROOT}/scripts/bazel" run --ui_event_filters=-info,-stdout,-stderr --noshow_progress @rules_go//go -- "$@"; }
fi

tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT

echo "build-playground: checker" >&2
GOOS=js GOARCH=wasm go build -trimpath -ldflags=-s -o "${OUT}/go-borrow.wasm" ./cmd/go-borrow-wasm
cp "$(go env GOROOT)/lib/wasm/wasm_exec.js" "${OUT}/wasm_exec.js"
chmod 644 "${OUT}/wasm_exec.js"

echo "build-playground: host export data" >&2
go list -export -f '{{.ImportPath}}={{.Export}}' "${PACKAGES[@]}" ./own >"${tmp}/host.txt"
python3 - "${tmp}/host.txt" "${OUT}/exports.zip" <<'EOF'
import sys, zipfile
with zipfile.ZipFile(sys.argv[2], "w", zipfile.ZIP_DEFLATED) as z:
    for line in open(sys.argv[1]):
        path, export = line.strip().split("=", 1)
        z.write(export, path + ".a")
EOF

echo "build-playground: Go toolchain for js/wasm" >&2
GOOS=js GOARCH=wasm go build -trimpath -ldflags=-s -o "${tmp}/compile.wasm" cmd/compile
GOOS=js GOARCH=wasm go build -trimpath -ldflags=-s -o "${tmp}/link.wasm" cmd/link
GOOS=js GOARCH=wasm go list -deps -export -f '{{if .Export}}{{.ImportPath}}={{.Export}}{{end}}' \
  "${PACKAGES[@]}" ./own >"${tmp}/js.txt"
# gopkg.bin: little-endian uint32 header length, JSON [[importPath, size], ...],
# then the archives in order (see unpackPackages in gorun.js).
python3 - "${tmp}/js.txt" "${tmp}/gopkg.bin" "${OWN}" <<'EOF'
import json, struct, sys
items = [line.strip().split("=", 1) for line in open(sys.argv[1]) if line.strip()]
blobs = [open(path, "rb").read() for _, path in items]
header = json.dumps([[ip, len(b)] for (ip, _), b in zip(items, blobs)], separators=(",", ":")).encode()
if sys.argv[3] not in (ip for ip, _ in items):
    sys.exit(f"gopkg.bin: {sys.argv[3]} missing")
with open(sys.argv[2], "wb") as f:
    f.write(struct.pack("<I", len(header)))
    f.write(header)
    for b in blobs:
        f.write(b)
EOF

for f in compile.wasm link.wasm gopkg.bin; do
  gzip -9 -n -c "${tmp}/${f}" >"${OUT}/${f}.gz"
done
python3 - "${OUT}" <<'EOF'
import json, os, sys
out = sys.argv[1]
# Servers may compress files in transit (GitHub Pages gzips .wasm), so the
# page can't rely on Content-Length for progress.
files = ["go-borrow.wasm", "exports.zip", "compile.wasm.gz", "link.wasm.gz", "gopkg.bin.gz"]
with open(os.path.join(out, "sizes.json"), "w") as f:
    json.dump({name: os.path.getsize(os.path.join(out, name)) for name in files}, f)
    f.write("\n")
EOF

ls -l "${OUT}"/{go-borrow.wasm,exports.zip,wasm_exec.js,compile.wasm.gz,link.wasm.gz,gopkg.bin.gz,sizes.json} >&2
