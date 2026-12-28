package metricscheck

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

// runtimeLabels are the labels of the Go and process metrics, which come
// from the client library: a quantile, and the version of Go.
var runtimeLabels = []string{"quantile", "version"}

// Check compares the text that service served at /metrics with the catalog
// and returns every difference: a metric, a label or a value that the
// catalog does not have, and a metric that is missing.
func (c Catalog) Check(service string, output io.Reader) error {
	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(output)
	if err != nil {
		return fmt.Errorf("%s: not Prometheus text: %w", service, err)
	}
	var errs []error
	fail := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf(service+": "+format, args...))
	}
	for _, name := range slices.Sorted(maps.Keys(families)) {
		family := families[name]
		if strings.HasPrefix(name, "go_") || strings.HasPrefix(name, "process_") {
			for _, m := range family.GetMetric() {
				for _, l := range m.GetLabel() {
					if !slices.Contains(runtimeLabels, l.GetName()) {
						fail("%s: unknown label %q", name, l.GetName())
					}
				}
			}
			continue
		}
		want, known := c[name]
		allowed, shown := want.labels[service]
		if !known || !shown {
			fail("unknown metric %s", name)
			continue
		}
		if family.GetType() != want.kind {
			fail("%s: type %s, want %s", name, family.GetType(), want.kind)
		}
		for _, m := range family.GetMetric() {
			for _, problem := range checkLabels(m.GetLabel(), allowed) {
				fail("%s: %s", name, problem)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c)) {
		if _, shown := c[name].labels[service]; shown && !c[name].optional && families[name] == nil {
			fail("missing metric %s", name)
		}
	}
	if families["go_goroutines"] == nil || families["process_start_time_seconds"] == nil {
		fail("missing the Go or the process metrics")
	}
	return errors.Join(errs...)
}

func checkLabels(got []*dto.LabelPair, allowed values) []string {
	var problems []string
	seen := map[string]bool{}
	for _, l := range got {
		seen[l.GetName()] = true
		vs, ok := allowed[l.GetName()]
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("unknown label %q", l.GetName()))
		case !slices.Contains(vs, l.GetValue()):
			problems = append(problems, fmt.Sprintf("label %s has the unknown value %q", l.GetName(), l.GetValue()))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(allowed)) {
		if !seen[name] {
			problems = append(problems, fmt.Sprintf("missing label %q", name))
		}
	}
	return problems
}
