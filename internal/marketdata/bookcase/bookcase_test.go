package bookcase

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/mioxin/arb-info/internal/archive"
	"github.com/mioxin/arb-info/internal/marketdata/formats"
)

func cases(t *testing.T) []string {
	t.Helper()
	paths, err := filepath.Glob("../../../testdata/book-replay/*/*/case.json")
	if err != nil || len(paths) < 8 {
		t.Fatalf("native venue cases: %v %v", paths, err)
	}
	return paths
}

// TestCasesPass runs every native venue case, as make qa-book does, and
// requires a case for every registered native format.
func TestCasesPass(t *testing.T) {
	missing := formats.Registry()
	delete(missing, archive.FormatBinanceDepth) // its cases run in internal/book
	for _, path := range cases(t) {
		c, lines, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Run(c, lines); err != nil {
			t.Error(err)
		}
		delete(missing, c.Format)
	}
	for name := range missing {
		t.Errorf("format %s has no case", name)
	}
}

// TestRestoreOfSaveContinuesIdentically is the checkpoint property for
// every native format: at every point of every case, a reducer restored
// from its JSON checkpoint ends each later line in the same saved state.
func TestRestoreOfSaveContinuesIdentically(t *testing.T) {
	registry := formats.Registry()
	for _, path := range cases(t) {
		c, lines, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		for k := 0; k <= len(lines); k++ {
			orig, err := formats.NewReducer(c.Format, c.Config)
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range lines[:k] {
				rec, _ := orig.Decode(line)
				_ = orig.Apply(rec)
			}
			raw, err := json.Marshal(orig.Save().Value)
			if err != nil {
				t.Fatal(err)
			}
			restored, err := registry[c.Format].Restore(raw)
			if err != nil {
				t.Fatalf("%s prefix %d: restore: %v", c.Name, k, err)
			}
			for i, line := range lines[k:] {
				a, errA := orig.Decode(line)
				b, errB := restored.Decode(line)
				if errA == nil {
					errA = orig.Apply(a)
				}
				if errB == nil {
					errB = restored.Apply(b)
				}
				if (errA == nil) != (errB == nil) {
					t.Fatalf("%s prefix %d line %d: errors differ: %v vs %v", c.Name, k, k+i, errA, errB)
				}
				if got, want := restored.Save(), orig.Save(); !reflect.DeepEqual(got, want) {
					t.Fatalf("%s prefix %d line %d: diverged:\n got %+v\nwant %+v", c.Name, k, k+i, got, want)
				}
			}
		}
	}
}
