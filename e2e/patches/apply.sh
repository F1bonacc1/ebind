#!/usr/bin/env bash
# Makes a copy of nats-server with every e2e/patches/*.patch applied, and
# prints the path of an alternate go.mod that replaces nats-server with it:
#
#   go test -modfile="$(e2e/patches/apply.sh)" ...
#
# `make test-e2e-patched` (the nightly) does exactly that. ebind's own go.mod,
# `make test`, PR CI and every ebind user keep the stock server: a patch here
# only keeps the nightly's -race from reporting a race that is nats-server's
# own. Each patch names its upstream issue.
#
# A patch that does not apply fails the run. After a nats-server bump: if the
# upstream issue is fixed, delete the patch; otherwise regenerate it against
# the new version.
set -euo pipefail

GO=${GO:-go}
module=github.com/nats-io/nats-server/v2
patches_dir=$(cd "$(dirname "$0")" && pwd)

cd "$patches_dir/../.."

shopt -s nullglob
patches=("$patches_dir"/*.patch)
if [ ${#patches[@]} -eq 0 ]; then
	echo "error: no patches in $patches_dir: run the nightly with make test-e2e and delete $0" >&2
	exit 1
fi

command -v patch >/dev/null || { echo "error: patch(1) is not installed" >&2; exit 1; }

"$GO" mod download "$module"
src=$("$GO" list -m -f '{{.Dir}}' "$module")
version=$("$GO" list -m -f '{{.Version}}' "$module")

# A fresh directory per run, so parallel runs never share a copy. It is left
# behind (about 16 MB) for the OS to clean up with the rest of TMPDIR.
work=$(mktemp -d "${TMPDIR:-/tmp}/ebind-e2e-patched.XXXXXX")
cp -R "$src" "$work/nats-server"
chmod -R u+w "$work/nats-server"

for p in "${patches[@]}"; do
	name=$(basename "$p")
	if ! patch -d "$work/nats-server" -p1 --forward --batch --dry-run --silent < "$p" >&2; then
		echo "error: $name does not apply to $module $version." >&2
		echo "If the upstream issue it names is fixed in $version, delete $name; otherwise regenerate it." >&2
		exit 1
	fi
	patch -d "$work/nats-server" -p1 --forward --batch --silent < "$p" >&2
	echo "applied $name to $module $version" >&2
done

cp go.mod "$work/e2e.mod"
cp go.sum "$work/e2e.sum"
"$GO" mod edit -replace "$module=$work/nats-server" "$work/e2e.mod"

# The tests must really build against the copy, not the module cache.
got=$("$GO" list -modfile="$work/e2e.mod" -m -f '{{with .Replace}}{{.Path}}{{end}}' "$module")
if [ "$got" != "$work/nats-server" ]; then
	echo "error: $module resolves to '$got' under $work/e2e.mod, not the patched copy" >&2
	exit 1
fi

echo "$work/e2e.mod"
