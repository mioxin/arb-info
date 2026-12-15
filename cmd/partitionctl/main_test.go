package main

import (
	"io"
	"strings"
	"testing"
)

// TestRunRejectsBadInvocations covers the paths that fail before any
// query: the pool connects lazily, so a syntactically valid DSN to an
// unused port never dials.
func TestRunRejectsBadInvocations(t *testing.T) {
	const dsn = "postgres://nobody@127.0.0.1:1/none?sslmode=disable"
	for name, tc := range map[string]struct {
		dsn  string
		args []string
		want string
	}{
		"no args":              {dsn, nil, "usage"},
		"missing dsn":          {"", []string{"list"}, "POSTGRES_DSN"},
		"unknown command":      {dsn, []string{"drop"}, "unknown command"},
		"handover arity":       {dsn, []string{"handover", "p", "a"}, "usage"},
		"force after operands": {dsn, []string{"handover", "p", "a", "b", "-force"}, "usage"},
		"bump arity":           {dsn, []string{"bump"}, "usage"},
	} {
		t.Setenv("POSTGRES_DSN", tc.dsn)
		err := run(tc.args, io.Discard)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want an error containing %q", name, err, tc.want)
		}
	}
}
