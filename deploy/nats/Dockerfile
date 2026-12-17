FROM nats:2.15.4@sha256:a12897667ebef56d372cf2d3cc18bdea3491c1af362e641e28668f71e83fe23d AS nats
FROM alpine:3.22@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f

RUN apk upgrade --no-cache
COPY --from=nats /nats-server /nats-server

ENTRYPOINT ["/nats-server"]
