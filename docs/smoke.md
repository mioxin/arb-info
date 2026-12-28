# Stage 2 smoke acceptance

On a Linux Docker host with Compose, Bash, GNU coreutils, GNU Make, curl, jq and OpenSSL, use the Go, Node and npm versions in the [build instructions](build.md). Install govulncheck v1.9.0 and Trivy 0.74.0 on PATH; CI pins these tools in the stage 2 workflow. The Go vulnerability database, npm advisory service, container registries and Trivy database must be reachable for the complete check.

From a clean checkout run `make qa-smoke`. It compiles all four Linux binaries, tests the Go module, installs the frontend lockfile and builds its static assets. The database check verifies an empty PostgreSQL instance, migrations and a repeat application after PostgreSQL container replacement on the same named volume. The smoke project builds five local images, starts the full stack, probes every backend and frontend over loopback HTTP, compares `/metrics` of every backend with the list of allowed metrics and label values, and stops and restores real dependencies. It then records one running container ID per Go service and stops those exact containers with SIGTERM. Within the shared ten-second observation window, each ID must have matching Docker signal, `die` and `stop` events and an inspected state of `exited` with exit code zero and no OOM kill. Cleanup removes this run's containers, project volumes, locally built images and temporary credentials.

The stack uses `compose.yaml`, `deploy/compose/apps.yaml` and `deploy/compose/monitoring.yaml`, in that order. Of the monitoring, the run checks that VictoriaMetrics collects from all four services and the probe; [`make qa-alerts`](reference/make-targets.md) tests the rest. PostgreSQL migrations and Redis PING gate startup for the relevant consumers. The baseline Go processes monitor HTTP dependencies, PostgreSQL and Redis on each readiness request. Losing PostgreSQL makes arbitrage-engine, api and notifier return 503; losing Redis makes arbitrage-engine and api return 503. Losing S3 or VictoriaMetrics leaves market-data ready: since stage 7 the L2 archive and the metric push degrade without blocking collection and report on `/v1/archive/status` ([archive decision](decisions/archive.md)). Losing NATS makes all four return 503. Each outage leaves `/health` at 200, and each restore returns the affected `/ready` endpoints to 200. The shipped overlay uses HTTP for these probes; for HTTPS deployments, see the read-only CA bundle example in the [build instructions](build.md).

Each attempt writes a new directory under `.omo/evidence/qa-smoke/`. Set `SMOKE_EVIDENCE` to change its parent. The report includes the revision, binary checksums, npm dependency tree, Go package/module graph, Compose service dependencies, image references and actual local IDs, HTTP and shutdown observations, `shutdown-events.jsonl`, scan results and command exit code. The Go module graph records the pinned pgx, go-redis and AWS SDK dependencies used by the native probes. CI retains these files in the `stage-2-smoke` artifact. Review advisory and image findings against their exact versions when deciding remediation; a scanner transport or database error fails the run.

## Vulnerability policy

Completing the scans does not mean the stack is vulnerability-free. After
collecting the Go and npm reports and the Trivy report of every service, smoke applies a
separate policy. It fails on any govulncheck `finding` message (not `osv`
inventory metadata), any high or critical npm audit finding, or any high or
critical Trivy finding without a current, reviewed exception. The original
reports are retained unchanged even when the policy fails. A pass only covers
the findings reported by these scans and dispositions allowed by this policy.

Reviewed exceptions live in `qa/smoke/vulnerability-exceptions.json`;
`scan.sh` loads and validates that file and fails closed if it is missing.
Each approved entry must
specify `service`, `image` (the full `sha256:` image ID from `images.txt`),
`package`, `advisory`, `version` (installed), `rationale` (why the affected code
is not applicable to this deployment), and `recheck_on` (`YYYY-MM-DD`, UTC).
Match the package, advisory and version exactly as shown by Trivy. The entry
stops applying on the recheck date itself or if any key field changes. From
seven days before that date a passing run prints a warning, which GitHub shows
on the pull request; the warning does not fail the run. Do not
use wildcards, exceptions for a whole image, or the absence of an upstream fix
as a substitute for an applicability review.

### Deterministic policy check without Docker

Run this from the repository root with Bash and jq:

```bash
(
    set -eu
    fixture=$(mktemp -d)
    trap 'rm -rf "$fixture"' EXIT
    printf -v image 'sha256:%064d' 1
    approved='[{"service":"example","image":"'"$image"'","package":"tls",
        "advisory":"TEST-1","version":"1.0","rationale":"Fixture: feature disabled.",
        "recheck_on":"2026-12-08"}]'
    printf 'example fixture:1 %s\n' "$image" > "$fixture/images.txt"
    check() {
        jq -n --arg today "$1" --argjson exceptions "$2" \
            --rawfile inventory "$fixture/images.txt" \
            --slurpfile go "$fixture/go.json" --slurpfile npm "$fixture/npm.json" \
            -f qa/smoke/vulnerability-policy.jq "$fixture/image-example.json"
    }
    reject() {
        if message=$(check "$@" 2>&1); then
            echo 'Expected policy rejection' >&2
            return 1
        fi
        [[ "$message" == *"$reason"* ]] || { printf '%s\n' "$message" >&2; return 1; }
    }
    printf '%s\n' '{"osv":{"id":"GO-TEST"}}' > "$fixture/go.json"
    printf '%s\n' '{"metadata":{"vulnerabilities":{"high":0,"critical":0}}}' > "$fixture/npm.json"
    printf '{"Metadata":{"ImageID":"%s"},"Results":[{}]}\n' "$image" > "$fixture/image-example.json"
    check 2026-12-07 '[]'
    printf '%s\n' '{"finding":{"osv":"GO-TEST"}}' >> "$fixture/go.json"
    reason='govulncheck finding: GO-TEST' reject 2026-12-07 '[]'
    printf '%s\n' '{"osv":{"id":"GO-TEST"}}' > "$fixture/go.json"
    for counts in '"high":1,"critical":0' '"high":0,"critical":1'; do
        printf '{"metadata":{"vulnerabilities":{%s}}}\n' "$counts" > "$fixture/npm.json"
        reason='npm audit:' reject 2026-12-07 '[]'
    done
    printf '%s\n' '{"metadata":{"vulnerabilities":{"high":0,"critical":0}}}' > "$fixture/npm.json"
    printf '{"Metadata":{"ImageID":"%s"},"Results":[{"Vulnerabilities":[
        {"Severity":"CRITICAL","PkgName":"tls","VulnerabilityID":"TEST-1",
        "InstalledVersion":"1.0"}]}]}\n' "$image" > "$fixture/image-example.json"
    reason='tls@1.0 TEST-1' reject 2026-12-07 '[]'
    reason='tls@1.0 TEST-1' reject 2026-12-07 "${approved/1.0/2.0}"
    reason='tls@1.0 TEST-1' reject 2026-12-08 "$approved"
    check 2026-12-07 "$approved"
)
```
