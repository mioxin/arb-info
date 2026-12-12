FROM nats:2.15.3@sha256:6d7d130826bfe0aab94096ad635de3475b963b128e0a5788ba84fe9f76c51961 AS nats
FROM alpine:3.22@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f

RUN apk upgrade --no-cache
COPY --from=nats /nats-server /nats-server

ENTRYPOINT ["/nats-server"]
