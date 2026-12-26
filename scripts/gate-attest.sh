#!/bin/bash
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"
root=$PWD
git_dir=$(git rev-parse --absolute-git-dir)
commit=$(git rev-parse HEAD)
tree=$(git rev-parse 'HEAD^{tree}')

check_checkout() {
    local status current_tree
    status=$(git status --porcelain --untracked-files=all)
    current_tree=$(git rev-parse 'HEAD^{tree}')
    if [[ -n "$status" || "$current_tree" != "$tree" ]]; then
        echo "make gate needs a clean, unchanged checkout. Commit changes and rerun it." >&2
        return 1
    fi
}

check_checkout

scratch_parent=${TMPDIR:-/tmp}
if command -v scratch-root >/dev/null 2>&1; then
    scratch_parent=$(scratch-root)
fi
scratch=$(mktemp -d "${scratch_parent%/}/sawmill-gate.XXXXXXXX")
case "$scratch" in
    "${scratch_parent%/}"/sawmill-gate.????????) ;;
    *) echo "make gate: unexpected scratch directory: $scratch" >&2; exit 1 ;;
esac
# Keep the test checkout and its temporary files out of the release checkout.
trap 'rm -rf -- "$scratch"' EXIT
git clone --quiet --no-hardlinks --no-checkout -- "$root" "$scratch/source"
git -C "$scratch/source" checkout --quiet --detach "$commit"
printf 'make gate: testing %s (tree %s)\n' "$commit" "$tree"
env -u MAKEFLAGS -u MAKEFILES -u MFLAGS -u MAKEOVERRIDES -u MAKELEVEL \
    SAWMILL_TEST_OTHER_TMPDIR="${SAWMILL_TEST_OTHER_TMPDIR:-${TMPDIR:-/tmp}}" \
    TMPDIR="$scratch" GOFLAGS=-mod=readonly make -C "$scratch/source" test
(cd "$scratch/source" && check_checkout)
check_checkout

# Replace the record atomically so pre-push never sees a partial write.
record=$(mktemp "$git_dir/gate-attestation.XXXXXXXX")
trap 'rm -f -- "$record"; rm -rf -- "$scratch"' EXIT
at=$(date -u '+%Y-%m-%dT%H:%M:%SZ')
printf 'tree=%s\ndirty=0\nat=%s\n' "$tree" "$at" > "$record"
mv -f -- "$record" "$git_dir/gate-attestation"
printf 'Gate attested tree %s at %s\n' "$tree" "$at"
