#!/usr/bin/env bash
# Checks without a cluster what images.sh does with the directory of the copies:
# it must never delete a file that it did not make. A stand-in for docker plays
# the node.
set -euo pipefail
cd "$(dirname "$0")/../.."
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
export K8S_IMAGE_CACHE=$work/cache
source qa/k8s/images.sh
node=node report=$work
failed=0
pass() { echo "PASS copies: $1"; }
fail() { echo "FAIL copies: $1"; failed=1; }

# digest CHARACTER prints 64 of it.
digest() { printf "%064d" 0 | tr 0 "$1"; }
new=docker.io/library/new:1@sha256:$(digest a)
system=docker.io/rancher/system:1
export_works=1 refused=none
# An export that works only after a layer was fetched.
fetched=1
# shellcheck disable=SC2329 # images.sh calls it
docker() {
    case $* in
    *' image ls -q') printf '%s\n' "$new" "$system" "$system@sha256:$(digest b)" "sha256:$(digest c)" ;;
    *' image export - '*) echo "content of ${*: -1}"; ((export_works && fetched)) && [[ ${*: -1} != "$refused" ]] ;;
    *' content fetch '*) fetched=1 ;;
    *' image import -') grep -q '^content' ;;
    *) return 1 ;;
    esac
}
files() { find "$image_cache" -mindepth 1 -printf '%P\n' | sort; }

# Ours, but of an earlier version or a run that was cut off long ago.
old=("$(digest d).tar" tag-docker.io_rancher_system_0.tar part.1)
# Not ours, or perhaps in use.
others=(notes.txt backup.tar abc.tar "$(digest E).tar" "x$(digest d).tar" "$(digest d).tar.gz" tag-list.txt part.2 part.old
    "a b.tar" .hidden "$(digest f).tar/inside" directory/"$(digest d).tar")
fill() {
    local name
    rm -rf -- "$image_cache"
    for name in "${old[@]}" "${others[@]}"; do
        mkdir -p "$(dirname "$image_cache/$name")"
        echo other > "$image_cache/$name"
    done
    touch -d '2 days ago' "$image_cache"/{part.1,part.old,notes.txt}
}

fill
files > "$work/before"
export_works=0
if save_copies; then fail "a copy that is cut off is no error"; fi
if files | diff "$work/before" -; then pass "a failed save changes nothing"; else fail "a failed save changes the directory"; fi

export_works=1 refused=$new
if save_copies; then fail "an image that is not saved is no error"; fi
if files | diff <({ cat "$work/before"; echo tag-docker.io_rancher_system_1.tar; } | sort) -; then
    pass "one that fails does not stop the others, and nothing is deleted"
else
    fail "one that fails stops the others, or something was deleted"
fi

fill
refused=none fetched=0
save_copies || fail "saving ends with an error"
{ grep -vxF "$(printf '%s\n' "${old[@]}")" "$work/before"; echo "$(digest a).tar"; echo tag-docker.io_rancher_system_1.tar; } | sort > "$work/wanted"
if files | diff "$work/wanted" -; then
    pass "only files of its own names are deleted"
else
    fail "other files are left (>) than should be (<)"
fi
[[ $(< "$(image_copy "$new")") == "content of $new" ]] || fail "the copy holds something else"

image_cache=$K8S_IMAGE_CACHE//
save_copies || fail "saving again ends with an error"
if files | diff "$work/wanted" -; then pass "slashes at the end of the directory change nothing"; else fail "slashes at the end of the directory delete copies"; fi
image_cache=$K8S_IMAGE_CACHE

if load_copy "$(image_copy "$new")" && [[ -f $(image_copy "$new") ]]; then pass "a good copy loads and stays"; else fail "a good copy does not load"; fi
echo broken > "$(image_copy "$new")"
if ! load_copy "$(image_copy "$new")" > "$work/note" && [[ ! -e $(image_copy "$new") ]] && grep -q 'could not be loaded' "$work/note"; then
    pass "one that does not load is deleted, with a note"
else
    fail "a copy that does not load is kept, or without a note"
fi

files > "$work/before"
image_cache=''
if save_copies && ! load_copy "$(image_copy "$new")"; then pass "without a directory nothing is saved or loaded"; else fail "copies are used although they are switched off"; fi
image_cache=$K8S_IMAGE_CACHE
files | diff "$work/before" - || fail "the directory changed although copies are switched off"
exit "$failed"
