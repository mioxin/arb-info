#!/usr/bin/env bash
# Downloads the pinned tools of the Kubernetes checks into build/tools and
# prints that directory. Installed copies are never used. A file is made
# executable only after its checksum matched.
set -euo pipefail
cd "$(dirname "$0")/../.."

[[ $(uname -sm) == "Linux x86_64" ]] || { echo "tools.sh: only Linux on x86_64 is supported" >&2; exit 1; }
dir=$PWD/build/tools
mkdir -p "$dir"
work=$(mktemp -d "$dir/.download.XXXXXXXX")
trap 'rm -rf -- "$work"' EXIT

# fetch NAME VERSION SHA256 URL [MEMBER] installs MEMBER of an archive, or the
# file itself.
fetch() {
    local name=$1 version=$2 sum=$3 url=$4 member=${5:-}
    [[ ! -x $dir/$name-$version ]] || { ln -sfn "$name-$version" "$dir/$name"; return 0; }
    curl -fsSL --retry 3 --retry-all-errors --max-time 300 -o "$work/file" "$url"
    echo "$sum  $work/file" | sha256sum --check --quiet >&2
    if [[ -n $member ]]; then
        tar -xzf "$work/file" -C "$work" "$member"
        mv "$work/$member" "$work/file"
    fi
    chmod 0755 "$work/file"
    mv "$work/file" "$dir/$name-$version"
    ln -sfn "$name-$version" "$dir/$name"
}

fetch helm 4.3.3 6cdf79e68da335e67f615c89c9ff090ff4733dbfef5ee8fd5f93ffbdd7460656 \
    https://get.helm.sh/helm-v4.3.3-linux-amd64.tar.gz linux-amd64/helm
fetch kubectl 1.36.8 ce77dd448bc306a1dee7b5913fa805b2dd1d6039340b8032b17be1b1c0c79f4d \
    https://dl.k8s.io/release/v1.36.8/bin/linux/amd64/kubectl
fetch k3d 5.9.0 06d8f25bc3a971c4eb29e0ff08429b180402db0f4dec838c9eac427e296800a0 \
    https://github.com/k3d-io/k3d/releases/download/v5.9.0/k3d-linux-amd64
fetch kubeconform 0.8.0 9bc2bffbf71f261128533edaf912153948b7ff238f9a531ae6d34466ec287883 \
    https://github.com/yannh/kubeconform/releases/download/v0.8.0/kubeconform-linux-amd64.tar.gz kubeconform
fetch yq 4.55.1 6e92be74575f4a03255b0aff9f7fcba37071a26c955387d4f62ca21ed4e190e9 \
    https://github.com/mikefarah/yq/releases/download/v4.55.1/yq_linux_amd64
echo "$dir"
