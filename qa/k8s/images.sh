# shellcheck shell=bash
# Published images for the cluster, and their copies from earlier runs, about
# 1 GB. Sourced from run.sh; uses $node, $report and retry.

# Outside the checkout, so that the next one finds them. Empty: no copies.
image_cache=${K8S_IMAGE_CACHE-${XDG_CACHE_HOME:-$HOME/.cache}/arb-qa-k8s}

# image_copy IMAGE prints the file for the copy of an image. The digest names
# it, or the tag: k3s names its own images only by tag.
image_copy() {
    case $1 in
    *@sha256:*) echo "$image_cache/${1##*@sha256:}.tar" ;;
    *) echo "$image_cache/tag-${1//[^a-zA-Z0-9.-]/_}.tar" ;;
    esac
}

# load_copy FILE loads a copy into the cluster. It deletes one that does not
# load, because it may be damaged.
load_copy() {
    [[ -n $image_cache && -f $1 ]] || return
    docker exec -i "$node" ctr image import - < "$1" >> "$report/image-copies.log" 2>&1 && return
    echo "NOTE: ${1##*/} could not be loaded; the image is downloaded again" | tee -a "$report/image-copies.log"
    rm -f -- "$1"
    return 1
}

# load_system_images loads those that k3s starts by itself. The cluster
# downloads what is missing.
load_system_images() {
    local file
    for file in "$image_cache"/tag-*.tar; do load_copy "$file" & done
    wait
}

# fetch IMAGE brings an image into the cluster. It asks the registry also after
# a copy was loaded, so whatever the copy lacks is downloaded.
fetch() {
    local from=registry
    ! load_copy "$(image_copy "$1")" || from=copy
    retry "$1" docker exec "$node" crictl pull "$1" < /dev/null
    echo "$from $1" >> "$report/images.txt"
}

# export_image NAME FILE writes an image of the cluster to a file. A download
# leaves out a layer that a local image already brought along, for example the
# base of Redis and of our NATS, and then the export fails until it is fetched.
export_image() {
    docker exec "$node" ctr image export - "$1" < /dev/null > "$2" 2>> "$report/image-copies.log" && return
    docker exec "$node" ctr content fetch "$1" < /dev/null >> "$report/image-copies.log" 2>&1 &&
        docker exec "$node" ctr image export - "$1" < /dev/null > "$2" 2>> "$report/image-copies.log"
}

# save_copies keeps the images of this run and deletes the copies of others. It
# touches only files with the names that it gives itself, as the directory may
# hold more. A copy gets its name only when it is complete. When one image fails,
# the others are saved all the same, nothing is deleted, and it returns 1.
save_copies() {
    local names name file keep=() part failed=0
    [[ -n $image_cache ]] || return 0
    names=$(docker exec "$node" ctr image ls -q | grep -E '^docker\.io/rancher/[^@]*$|^[^/]+/.*@sha256:' | grep -v '^docker\.io/rancher/.*@') || return
    mkdir -p "$image_cache" || return
    part=$image_cache/part.$$
    while read -r name; do
        file=$(image_copy "$name")
        keep+=("${file##*/}")
        [[ ! -f $file ]] || continue
        if export_image "$name" "$part"; then
            mv -- "$part" "$file" || return
        else
            echo "not saved: $name" >> "$report/image-copies.log"
            rm -f -- "$part"
            failed=1
        fi
    done <<< "$names"
    ((failed == 0)) || return 1
    while read -r file; do
        [[ " ${keep[*]} " == *" $file "* ]] || rm -f -- "$image_cache/$file" || return
    done < <(find "$image_cache" -maxdepth 1 -type f -regextype posix-extended -regex '.*/([0-9a-f]{64}|tag-[^/]*)\.tar' -printf '%f\n')
    # What a run left that was cut off. A new one may belong to a run of now.
    find "$image_cache" -maxdepth 1 -type f -regextype posix-extended -regex '.*/part\.[0-9]+' -mmin +1440 -delete
}
