package metricscheck

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func testCatalog(t *testing.T) Catalog {
	t.Helper()
	c, err := NewCatalog("../../../deploy/feeds/demo.json", "../../../deploy/topology/demo.json")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

const apiOutput = `# TYPE go_goroutines gauge
go_goroutines 9
# TYPE go_info gauge
go_info{version="go1"} 1
# TYPE process_start_time_seconds gauge
process_start_time_seconds 1
# TYPE arb_clock_timestamp_seconds gauge
arb_clock_timestamp_seconds 1.7e+09
# TYPE arb_expected_processes gauge
arb_expected_processes 1
# TYPE arb_http_request_duration_seconds histogram
arb_http_request_duration_seconds_bucket{code="204",route="DELETE /v1/keys/{id}",le="+Inf"} 1
arb_http_request_duration_seconds_sum{code="204",route="DELETE /v1/keys/{id}"} 1
arb_http_request_duration_seconds_count{code="204",route="DELETE /v1/keys/{id}"} 1
# TYPE arb_readiness_check_up gauge
arb_readiness_check_up{check="redis"} 1
# TYPE arb_db_pool_connections_in_use gauge
arb_db_pool_connections_in_use{pool="requests"} 1
# TYPE arb_db_pool_connections_max gauge
arb_db_pool_connections_max{pool="requests"} 1
# TYPE arb_db_pool_wait_seconds_total counter
arb_db_pool_wait_seconds_total{pool="requests"} 1
# TYPE arb_api_streams_open gauge
arb_api_streams_open 1
# TYPE arb_api_streams_closed_total counter
arb_api_streams_closed_total{reason="slow"} 1
# TYPE arb_api_refused_total counter
arb_api_refused_total{reason="requests"} 1
`

// The check accepts the catalog's own metrics and refuses each kind of
// difference, first of all what would leak or grow without bound.
func TestCheck(t *testing.T) {
	c := testCatalog(t)
	if err := c.Check(api, strings.NewReader(apiOutput)); err != nil {
		t.Fatalf("valid output refused: %v", err)
	}
	for name, tc := range map[string]struct{ old, new, want string }{
		"unknown metric": {"arb_api_streams_open 1", "arb_api_streams_open 1\narb_new_total 1", "unknown metric arb_new_total"},
		"metric of another service": {"arb_api_streams_open 1", "arb_api_streams_open 1\narb_notifier_leader 1",
			"unknown metric arb_notifier_leader"},
		"unknown label":        {"arb_api_streams_open 1", `arb_api_streams_open{user="u1"} 1`, `unknown label "user"`},
		"path as a route":      {"DELETE /v1/keys/{id}", "DELETE /v1/keys/7b0c", `label route has the unknown value "DELETE /v1/keys/7b0c"`},
		"unknown value":        {`reason="slow"`, `reason="other"`, `label reason has the unknown value "other"`},
		"missing label":        {`{reason="slow"}`, "", `missing label "reason"`},
		"label of the runtime": {`go_goroutines 9`, `go_goroutines{host="h"} 9`, `go_goroutines: unknown label "host"`},
		"wrong type":           {"# TYPE arb_api_streams_open gauge", "# TYPE arb_api_streams_open counter", "type COUNTER, want GAUGE"},
		"missing metric":       {"# TYPE arb_api_streams_open gauge\narb_api_streams_open 1\n", "", "missing metric arb_api_streams_open"},
		"no metrics at all":    {apiOutput, "<html></html>", "not Prometheus text"},
	} {
		t.Run(name, func(t *testing.T) {
			changed := strings.ReplaceAll(apiOutput, tc.old, tc.new)
			if changed == apiOutput {
				t.Fatal("the case changes nothing")
			}
			err := c.Check(api, strings.NewReader(changed))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

// The catalog's routes are the patterns in the source, so a new route needs
// an entry here before a gate happens to call it.
func TestRoutesMatchSource(t *testing.T) {
	pattern := regexp.MustCompile(`"((?:GET|HEAD|POST|PUT|PATCH|DELETE) /v1/[^"]*)"`)
	for service, dirs := range map[string][]string{
		marketData: {"marketdata"},
		engine:     {"lifecycle"},
		api:        {"access", "api", "notify/notifyapi"},
	} {
		found := map[string]bool{}
		for _, dir := range dirs {
			files, err := filepath.Glob(filepath.Join("../..", dir, "*.go"))
			if err != nil || len(files) == 0 {
				t.Fatalf("no source in %s: %v", dir, err)
			}
			for _, file := range files {
				if strings.HasSuffix(file, "_test.go") {
					continue
				}
				raw, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				for _, m := range pattern.FindAllStringSubmatch(string(raw), -1) {
					found[m[1]] = true
				}
			}
		}
		got, want := slices.Sorted(maps.Keys(found)), slices.Sorted(slices.Values(routes[service]))
		if !slices.Equal(got, want) {
			t.Errorf("%s: routes in the source\n%s\nin the catalog\n%s", service, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
}

// The reference page has one table row for each metric, with its type and
// labels, and no row for a metric that does not exist.
func TestReferencePage(t *testing.T) {
	raw, err := os.ReadFile("../../../docs/reference/metrics.md")
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]string{}
	for _, m := range regexp.MustCompile("(?m)^\\| `(arb_[a-z_]+)` \\|(.*)$").FindAllStringSubmatch(string(raw), -1) {
		rows[m[1]] = m[2]
	}
	for name, m := range testCatalog(t) {
		row, ok := rows[name]
		if !ok {
			t.Errorf("no row for %s", name)
			continue
		}
		delete(rows, name)
		labels := map[string]bool{}
		for _, v := range m.labels {
			for l := range v {
				labels["`"+l+"`"] = true
			}
		}
		cells := strings.Split(row, "|")
		if got := strings.TrimSpace(cells[0]); got != strings.ToLower(m.kind.String()) {
			t.Errorf("%s: type %q", name, got)
		}
		if got, want := strings.TrimSpace(cells[1]), strings.Join(slices.Sorted(maps.Keys(labels)), ", "); got != want {
			t.Errorf("%s: labels %q, want %q", name, got, want)
		}
	}
	// The per-second market series are pushed, not scraped.
	for name := range rows {
		if !strings.HasPrefix(name, "arb_l2_") {
			t.Errorf("row for the unknown metric %s", name)
		}
	}
}
