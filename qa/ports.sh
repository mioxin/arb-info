# shellcheck shell=bash
# Host ports for the stands of qa/*/run.sh, which source this file.
#
# The ports are below Linux's default ephemeral range (32768-60999), so the
# kernel gives none of them to another socket before its service binds it or
# while its container restarts. Each stand starts at one of 500 blocks of 20
# picked by its PID, so stands that run at the same time rarely meet, and a
# port in use is skipped.
next_port=$((20000 + $$ % 500 * 20))

# take_ports NAME... exports each variable with the next port that nothing
# listens on.
take_ports() {
    local name
    for name in "$@"; do
        while (exec 3<> "/dev/tcp/127.0.0.1/$next_port") 2> /dev/null; do
            next_port=$((next_port + 1))
        done
        export "$name=$next_port"
        next_port=$((next_port + 1))
    done
}
