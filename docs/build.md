# Stage 2 local build

Use Go 1.27.5, Node.js 22.22.1 and npm 9.2.0. From a fresh checkout run:

```sh
CGO_ENABLED=0 go build -trimpath -o build/ ./cmd/...
go test ./...
(cd frontend && npm ci && npm run build)
```

The four standalone Linux binaries are market-data, arbitrage-engine, api and notifier. Set GOOS and GOARCH when cross-compiling for a container host. The frontend build type-checks its sources and emits static HTML, CSS and JavaScript in frontend/dist.

Start each process without arguments. Set HTTP_ADDR to a distinct address when sharing a host (default :8080). GET /health reports process liveness. GET /ready returns 200 when the process can serve its baseline function and all configured checks pass, or 503 during dependency failure or shutdown. Set READINESS_URLS to a comma-separated list of HTTP(S) health endpoints for the service's critical dependencies. Set POSTGRES_DSN and REDIS_URL for native database probes. Set S3_BUCKET and S3_ENDPOINT together with AWS_REGION and the AWS credential environment for a signed HeadBucket probe; the S3 client uses path-style addressing. All checks run concurrently with a shared one-second deadline, HTTP endpoints require 2xx, and empty configuration enables standalone operation. SIGTERM and SIGINT start a drain bounded to five seconds.

To package locally compiled Linux artifacts and the frontend:

```sh
for service in market-data arbitrage-engine api notifier; do
  docker build --build-arg SERVICE="$service" -t "arb-$service:stage2" .
done
docker build -t arb-frontend:stage2 frontend
```

Backend images start /service as UID 65532 on port 8080. Use /service health and /service ready for container probes. The static frontend image runs BusyBox httpd on port 8080 as the same unprivileged UID. The workspace calls the API at `/v1` on its own origin, so serve both behind one HTTPS ingress; [docs/decisions/web.md](decisions/web.md) describes it.

The scratch backend images do not contain a system CA bundle. For HTTPS readiness probes, place a PEM bundle containing the trusted root certificates on the Docker host, make it readable by container UID 65532, and mount it read-only:

```sh
docker run --rm \
  --mount "type=bind,source=$PWD/probe-ca-bundle.pem,target=/etc/ssl/certs/probe-ca-bundle.pem,readonly" \
  --env SSL_CERT_FILE=/etc/ssl/certs/probe-ca-bundle.pem \
  --env READINESS_URLS=https://dependency.example.com/health \
  arb-api:stage2
```

Replace the example URL with a reachable endpoint whose hostname matches its certificate. The same bundle is used for an HTTPS `S3_ENDPOINT`. Certificate-chain and hostname verification stay enabled.

Run the [stage 2 smoke acceptance](smoke.md) to exercise the complete stack and record dependency and image scans.
