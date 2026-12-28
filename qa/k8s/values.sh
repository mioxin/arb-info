# shellcheck shell=bash
# The values that are not in the values files. Sourced from the root of the
# repository, after cluster.sh.

# chart_values STORES|SERVICES TAG fills the array $values for the test
# cluster: local images and the files of its two assets and three venues.
chart_values() {
    local image=arb-qa.invalid name
    case $1 in
    arb-stores) values=(--set-string "images.nats=$image/nats:$2") ;;
    arb)
        values=(
            --set-string "images.api=$image/api:$2"
            --set-string "images.engine=$image/arbitrage-engine:$2"
            --set-string "images.marketData=$image/market-data:$2"
            --set-string "images.notifier=$image/notifier:$2"
            --set-string "images.frontend=$image/frontend:$2"
            --set-file topology=qa/channels/topology.json
            --set-file partitions=qa/k8s/partitions.json
        )
        for name in binance bybit okx; do
            values+=(--set-file "feeds.$name=qa/channels/feeds-$name.json")
        done
        ;;
    esac
}
