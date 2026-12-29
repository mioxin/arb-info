// Package metricscheck holds the catalog of every metric the services may
// show, with all label values, and compares the output of a service with
// it. A label value outside the catalog is an error, so a user, a key, an
// address or a path can never become one unnoticed.
package metricscheck

import (
	"slices"

	dto "github.com/prometheus/client_model/go"

	"github.com/mioxin/arb-info/internal/marketdata"
	"github.com/mioxin/arb-info/internal/partition"
	"github.com/mioxin/arb-info/internal/signals"
	"github.com/mioxin/arb-info/internal/topology"
)

// The services, as cmd names them.
const (
	marketData = "market-data"
	engine     = "arbitrage-engine"
	api        = "api"
	notifier   = "notifier"
)

const (
	counter   = dto.MetricType_COUNTER
	gauge     = dto.MetricType_GAUGE
	histogram = dto.MetricType_HISTOGRAM
)

// values are the allowed values of each label, for each service that shows
// the metric.
type values map[string][]string

type metric struct {
	kind dto.MetricType
	// labels has an entry, maybe empty, for each service that has the metric.
	labels map[string]values
	// optional: not there in every configuration or state of the service.
	optional bool
}

// routes are the patterns under /v1/ of each service with an App.
var routes = map[string][]string{
	marketData: {"GET /v1/archive/status"},
	engine:     {"GET /v1/partitions"},
	api: {
		"GET /v1/signals", "GET /v1/stream", "GET /v1/presets", "GET /v1/markets", "GET /v1/history", "GET /v1/clock",
		"POST /v1/auth/register", "POST /v1/auth/login", "POST /v1/auth/logout", "GET /v1/me",
		"GET /v1/keys", "POST /v1/keys", "DELETE /v1/keys/{id}", "POST /v1/keys/{id}/rotate",
		"GET /v1/settings", "PUT /v1/settings",
		"GET /v1/admin/invitations", "POST /v1/admin/invitations", "DELETE /v1/admin/invitations/{id}",
		"GET /v1/admin/users", "PUT /v1/admin/users/{id}/grants/{scope}", "DELETE /v1/admin/users/{id}/grants/{scope}",
		"POST /v1/admin/users/{id}/disable", "DELETE /v1/admin/keys/{id}",
		"GET /v1/telegram/binding", "POST /v1/telegram/binding", "DELETE /v1/telegram/binding",
		"GET /v1/telegram/channel/join", "POST /v1/telegram/channel/join",
		"GET /v1/rules", "POST /v1/rules", "PUT /v1/rules/{id}", "DELETE /v1/rules/{id}", "GET /v1/deliveries",
		"GET /v1/admin/rules", "POST /v1/admin/rules", "PUT /v1/admin/rules/{id}", "DELETE /v1/admin/rules/{id}",
		"GET /v1/admin/telegram/channel", "PUT /v1/admin/telegram/channel", "GET /v1/admin/telegram/members",
		"GET /v1/admin/deliveries", "DELETE /v1/admin/users/{id}/telegram",
	},
}

// codes are the HTTP statuses that the services answer with.
var codes = []string{"101", "200", "201", "204", "400", "401", "403", "404", "405", "409", "426", "429", "500", "503"}

// Catalog lists the allowed metrics of a deployment: the markets and the
// partitions come from its files.
type Catalog map[string]metric

// NewCatalog reads the feeds file and the topology file of the deployment.
func NewCatalog(feedsFile, topologyFile string) (Catalog, error) {
	feeds, err := marketdata.LoadFeeds(feedsFile)
	if err != nil {
		return nil, err
	}
	topo, err := topology.Load(topologyFile)
	if err != nil {
		return nil, err
	}
	var exchanges, instruments []string
	for _, m := range feeds.Markets {
		exchanges = append(exchanges, m.Exchange)
		instruments = append(instruments, m.Instrument)
	}
	partitions := []string{partition.Consumers}
	for _, a := range topo.Assets {
		p, err := signals.Partition(a.AssetID)
		if err != nil {
			return nil, err
		}
		partitions = append(partitions, p)
	}
	return catalog(exchanges, instruments, partitions), nil
}

func catalog(exchanges, instruments, partitions []string) Catalog {
	only := func(service string, v values) map[string]values { return map[string]values{service: v} }
	market := values{"exchange": exchanges, "instrument": instruments}
	segments := values{"exchange": exchanges, "instrument": instruments, "result": {"written", "failed", "dropped"}}
	requests := map[string]values{}
	for service, patterns := range routes {
		requests[service] = values{"route": append(slices.Clone(patterns), "unmatched"), "code": codes}
	}
	// The environment decides which of them a service has.
	check := values{"check": {"application", "http", "postgres", "redis", "s3"}}
	checks := map[string]values{marketData: check, engine: check, api: check, notifier: check}
	connections := map[string]values{
		marketData: {"connection": {"market-data"}},
		engine:     {"connection": {"publisher", "consumers"}},
		notifier:   {"connection": {"notifier"}},
	}
	pools := map[string]values{
		engine:   {"pool": {"engine"}},
		api:      {"pool": {"requests", "streams", "history"}},
		notifier: {"pool": {"notifier"}},
	}
	everywhere := map[string]values{marketData: nil, engine: nil, api: nil, notifier: nil}
	return Catalog{
		"arb_clock_timestamp_seconds":       {kind: gauge, labels: everywhere},
		"arb_expected_processes":            {kind: gauge, labels: everywhere},
		"arb_http_request_duration_seconds": {kind: histogram, labels: requests},
		"arb_readiness_check_up":            {kind: gauge, labels: checks},
		"arb_nats_connected":                {kind: gauge, labels: connections},
		"arb_nats_reconnects_total":         {kind: counter, labels: connections},
		"arb_nats_refused_total":            {kind: counter, labels: connections},
		"arb_db_pool_connections_in_use":    {kind: gauge, labels: pools},
		"arb_db_pool_connections_max":       {kind: gauge, labels: pools},
		"arb_db_pool_wait_seconds_total":    {kind: counter, labels: pools},
		"arb_consumer_pending_messages": {kind: gauge, labels: map[string]values{
			engine: {"consumer": {"history", "projection"}}, notifier: {"consumer": {"notifier"}},
		}},

		"arb_market_last_record_timestamp_seconds":   {kind: gauge, labels: only(marketData, market)},
		"arb_market_rejected_records_total":          {kind: counter, labels: only(marketData, market)},
		"arb_market_book_states_total":               {kind: counter, labels: only(marketData, market)},
		"arb_archive_segments_total":                 {kind: counter, labels: only(marketData, segments)},
		"arb_archive_incomplete_seconds_total":       {kind: counter, labels: only(marketData, market)},
		"arb_archive_last_success_timestamp_seconds": {kind: gauge, labels: only(marketData, market)},
		"arb_archive_prune_failures_total":           {kind: counter, labels: only(marketData, nil)},
		"arb_metric_samples_dropped_total":           {kind: counter, labels: only(marketData, nil)},
		"arb_metric_pushes_failed_total":             {kind: counter, labels: only(marketData, nil)},

		"arb_partition_serving":                     {kind: gauge, labels: only(engine, values{"partition": partitions})},
		"arb_ownership_last_poll_timestamp_seconds": {kind: gauge, labels: only(engine, nil)},
		"arb_engine_merged_books_total":             {kind: counter, labels: only(engine, nil)},
		"arb_engine_late_books_total":               {kind: counter, labels: only(engine, nil)},
		"arb_engine_book_delay_seconds":             {kind: histogram, labels: only(engine, nil)},
		"arb_engine_mutations_total": {kind: counter, labels: only(engine,
			values{"result": {"acked", "duplicate", "dropped", "failed"}})},
		"arb_signal_projection_delay_seconds": {kind: histogram, labels: only(engine, nil)},
		"arb_history_prune_failures_total":    {kind: counter, labels: only(engine, nil)},

		"arb_api_streams_open":         {kind: gauge, labels: only(api, nil)},
		"arb_api_streams_closed_total": {kind: counter, labels: only(api, values{"reason": {"slow", "revoked", "unverifiable"}})},
		"arb_api_refused_total": {kind: counter, labels: only(api,
			values{"reason": {"requests", "account_streams", "all_streams", "password_checks"}})},

		"arb_notifier_leader":                               {kind: gauge, labels: only(notifier, nil)},
		"arb_notifier_oldest_due_age_seconds":               {kind: gauge, labels: only(notifier, nil)},
		"arb_notifier_sender_halted":                        {kind: gauge, labels: only(notifier, nil)},
		"arb_notifier_channel_rights_ok":                    {kind: gauge, labels: only(notifier, nil), optional: true},
		"arb_notifier_last_telegram_poll_timestamp_seconds": {kind: gauge, labels: only(notifier, nil), optional: true},
		"arb_notifier_deliveries_total": {kind: counter, labels: only(notifier,
			values{"state": {"sent", "failed", "blocked", "unknown", "expired", "revoked"}})},
		"arb_notifier_delivery_delay_seconds": {kind: histogram, labels: only(notifier, nil)},
	}
}
