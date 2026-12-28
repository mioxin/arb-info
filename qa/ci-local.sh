#!/usr/bin/env bash
# Runs the pull request checks locally, in sequence, stopping at the first
# failure.
#   qa/ci-local.sh quick   vet, race unit tests, govulncheck, whitespace
#   qa/ci-local.sh full    everything .github/workflows/*.yml runs on a PR
# CI_SKIP="step ..." skips full-mode steps by name (ignored in quick mode);
# CI_BASE (default origin/dev) is the branch the whitespace check diffs
# against. Tool versions are read from the workflows so that they cannot drift
# from CI. The checks run on the working tree, while CI checks the pushed
# commit; the script warns when tracked files have uncommitted changes.
set -euo pipefail
cd "$(dirname "$0")/.."

mode=${1:?usage: qa/ci-local.sh quick|full}
workflows=.github/workflows

die() { printf 'ci-local: %s\n' "$*" >&2; exit 1; }
warn() { printf 'ci-local: WARNING: %s\n' "$*" >&2; }

# pin PERL_REGEX FILE... prints the single version the workflows pin.
pin() {
    local regex=$1 values
    shift
    values=$(grep -ohP "$regex" "$@" | sort -u)
    [[ -n $values && $values != *$'\n'* ]] ||
        die "expected exactly one version for /$regex/ in $*, found: ${values:-none}"
    printf '%s\n' "$values"
}

need() {
    command -v "$1" >/dev/null || die "$1 is not installed; $2"
}

# CI runs every Go job with the workflows' GOTOOLCHAIN; mirror it.
GOTOOLCHAIN=$(pin 'GOTOOLCHAIN: \K\S+' "$workflows"/*.yml)
export GOTOOLCHAIN

check_govulncheck() {
    local want
    want=$(pin 'govulncheck@v\K[0-9.]+' "$workflows/stage-2.yml")
    need govulncheck "install it with: go install golang.org/x/vuln/cmd/govulncheck@v$want"
    [[ $(govulncheck -version) == *"Scanner: govulncheck@v$want"* ]] ||
        warn "govulncheck is not v$want as pinned in stage-2.yml; results may differ from CI" \
            "(go install golang.org/x/vuln/cmd/govulncheck@v$want)"
}

check_trivy() {
    local want
    want=$(pin 'trivy_\K[0-9.]+(?=_Linux)' "$workflows/stage-2.yml")
    need trivy "download v$want from https://github.com/aquasecurity/trivy/releases/tag/v$want"
    [[ $(trivy --version) == *"Version: $want"* ]] ||
        warn "trivy is not $want as pinned in stage-2.yml; results may differ from CI" \
            "(https://github.com/aquasecurity/trivy/releases/tag/v$want)"
}

step_tools() {
    need docker "see https://docs.docker.com/engine/install/"
    need jq "install it with your package manager"
    need python3 "Python 3.10 or later with venv is required"
    need node "install the version in frontend/package.json engines.node"
    need npm "install the version in frontend/package.json engines.npm"
    local want
    want=$(pin 'node-version: \K\S+' "$workflows"/*.yml)
    [[ $(node -p process.versions.node) == "$want" ]] ||
        warn "node is not $want as pinned in the workflows; qa-slice and qa-smoke may fail"
    want=$(pin 'npm@\K[0-9.]+' "$workflows"/*.yml)
    [[ $(npm --version) == "$want" ]] ||
        warn "npm is not $want as pinned in stage-2.yml; qa-smoke may fail"
    check_govulncheck
    check_trivy
}

step_whitespace() {
    local base
    base=$(git merge-base "${CI_BASE:-origin/dev}" HEAD) ||
        die "no merge base with ${CI_BASE:-origin/dev}; run git fetch origin dev or set CI_BASE"
    # Without HEAD the diff also covers uncommitted (but not untracked) changes.
    git diff --check "$base"
}

step_actionlint() {
    local version
    version=$(pin 'rhysd/actionlint@[0-9a-f]{40} # v\K[0-9.]+' "$workflows/stage-1.yml")
    # CI builds the action's Dockerfile with a floating shellcheck:stable; the
    # release image bundles the tools current at release, so shellcheck
    # findings can differ. The image is tag-pinned, so it gets no network.
    docker run --rm --network none --user "$(id -u):$(id -g)" --volume "$PWD:/repo:ro" \
        --workdir /repo "rhysd/actionlint:$version" -color
}

# Steps run in subshells, so the Stage 1 venv they share is created here.
venv=$(mktemp -d)
trap 'rm -rf -- "$venv"' EXIT
ensure_venv() {
    [[ ! -x $venv/bin/python ]] || return 0
    local ruamel
    ruamel=$(pin 'ruamel\.yaml==\K[0-9.]+' "$workflows/stage-1.yml")
    python3 -m venv "$venv"
    "$venv/bin/pip" install --quiet --only-binary=:all: --no-deps "ruamel.yaml==$ruamel"
    "$venv/bin/pip" install --quiet --only-binary=:all: -r qa/contracts/requirements.txt
}

step_syntax() {
    ensure_venv
    "$venv/bin/python" qa/syntax.py
}
step_qa-contracts() {
    ensure_venv
    PATH="$venv/bin:$PATH" make --no-print-directory qa-contracts
}

# Stage 6: regenerating must not change the generated packages in the tree.
step_sqlc() {
    local outs before
    mapfile -t outs < <(grep -oP '^\s*out:\s*\K\S+' sqlc.yaml)
    ((${#outs[@]})) || die "no out: directories in sqlc.yaml"
    before=$(find "${outs[@]}" -type f -print0 | sort -z | xargs -0 sha256sum)
    make --no-print-directory sqlc
    if [[ $before != "$(find "${outs[@]}" -type f -print0 | sort -z | xargs -0 sha256sum)" ]]; then
        git status --short -- "${outs[@]}" >&2
        die "make sqlc changed the generated code; the working tree now holds the regenerated files: review and commit them"
    fi
}

step_vet() { go vet ./...; }
# Database-backed tests skip unless ARB_TEST_* variables are set.
step_test() { go test -race ./...; }
step_govulncheck() {
    check_govulncheck
    govulncheck ./...
}

case $mode in
quick) steps=(whitespace vet test govulncheck) ;;
# Cheap checks first; the Docker stacks last, the image build and scan at the end.
# qa-smoke runs without CI's SMOKE_REQUIRE_CLEAN=1 on purpose: local edits and
# untracked files would always make a developer tree "dirty".
full) steps=(tools whitespace actionlint syntax helm-check qa-contracts sqlc
    qa-book qa-pricing qa-lifecycle qa-access qa-replay qa-coverage qa-slice qa-channels qa-load
    qa-alerts qa-k8s qa-smoke) ;;
*) die "unknown mode $mode; use quick or full" ;;
esac

skip=()
if [[ $mode == full ]]; then
    # Every make target a workflow runs must be a step here, or it would be
    # skipped silently.
    mapfile -t targets < <(grep -ohP '\bmake \K[\w-]+' "$workflows"/*.yml | sort -u)
    for target in "${targets[@]}"; do
        [[ " ${steps[*]} " == *" $target "* ]] ||
            die "the workflows run make $target, which is not a ci-local step; add it to the full step list"
    done
    for name in ${CI_SKIP:-}; do
        [[ " ${steps[*]} " == *" $name "* ]] || die "CI_SKIP names unknown step $name; steps: ${steps[*]}"
    done
    read -ra skip <<<"${CI_SKIP:-}"
fi

[[ -z $(git status --porcelain --untracked-files=no) ]] ||
    warn "tracked files have uncommitted changes; the result applies to the working tree, not to HEAD"

# Containers and volumes left behind by a QA stack are reported, not removed:
# a concurrent session on this machine may own them. Only full mode uses
# Docker; an unreachable daemon must not abort the run here.
docker_inventory() {
    command -v docker >/dev/null || return 0
    { docker ps -aq --no-trunc; docker volume ls -q; } 2>/dev/null | sort || true
}
inventory=""
[[ $mode != full ]] || inventory=$(docker_inventory)

print_summary() {
    printf '\nci-local %s summary:\n' "$mode"
    printf '  %s\n' "${summary[@]}"
}

summary=()
for step in "${steps[@]}"; do
    if [[ " ${skip[*]} " == *" $step "* ]]; then
        summary+=("$(printf '%-14s skipped' "$step")")
        continue
    fi
    printf '\n==> %s\n' "$step"
    start=$SECONDS
    # Each step runs in a subshell with errexit on; calling it from an || list
    # would silently disable errexit inside it.
    set +e
    (
        set -e
        if declare -F "step_$step" >/dev/null; then
            "step_$step"
        else
            make --no-print-directory "$step"
        fi
    )
    rc=$?
    set -e
    summary+=("$(printf '%-14s %4ds %s' "$step" $((SECONDS - start)) "$( ((rc)) && echo "FAILED ($rc)" || echo ok)")")
    if [[ $step == qa-* ]]; then
        leftover=$(comm -13 <(printf '%s\n' "$inventory") <(docker_inventory))
        if [[ -n $leftover ]]; then
            warn "new containers or volumes exist after $step (possibly from another session):"$'\n'"$leftover"
        fi
    fi
    if ((rc)); then
        print_summary
        printf 'ci-local: step %s FAILED with exit code %d\n' "$step" "$rc" >&2
        exit "$rc"
    fi
done
print_summary
printf 'ci-local: all %s checks passed\n' "$mode"
