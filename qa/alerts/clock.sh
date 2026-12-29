#!/bin/sh
# Answers one request for /metrics like a service whose clock is 5 s behind.
while read -r line && [ "$line" != "$(printf '\r')" ]; do :; done
printf 'HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nConnection: close\r\n\r\n'
printf 'arb_clock_timestamp_seconds %s\n' "$(($(date +%s) - 5))"
