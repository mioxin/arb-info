package partition

import (
	"testing"

	"github.com/mioxin/arb-info/internal/topology"
)

func TestOwnersValidatesTheFile(t *testing.T) {
	good := File{Consumers: "engine-a", Assets: map[string]string{"synthetic:BTC": "engine-a", "synthetic:ETH": "engine-b"}}
	owners, err := good.Owners()
	if err != nil {
		t.Fatal(err)
	}
	if owners[Consumers] != "engine-a" || owners["synthetic_BTC"] != "engine-a" || owners["synthetic_ETH"] != "engine-b" || len(owners) != 3 {
		t.Fatalf("owners %v", owners)
	}
	for name, f := range map[string]File{
		"no consumers":       {Assets: map[string]string{"a": "x"}},
		"no assets":          {Consumers: "x"},
		"empty owner":        {Consumers: "x", Assets: map[string]string{"a": ""}},
		"shared token":       {Consumers: "x", Assets: map[string]string{"synthetic:BTC": "x", "synthetic/BTC": "y"}},
		"reserved partition": {Consumers: "x", Assets: map[string]string{Consumers: "x"}},
	} {
		if _, err := f.Owners(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestDemoFileCoversTheDemoTopology(t *testing.T) {
	f, err := LoadFile("../../deploy/partitions/demo.json")
	if err != nil {
		t.Fatal(err)
	}
	topo, err := topology.Load("../../deploy/topology/demo.json")
	if err != nil {
		t.Fatal(err)
	}
	var assets []string
	for _, a := range topo.Assets {
		assets = append(assets, a.AssetID)
	}
	if err := f.Covers(assets); err != nil {
		t.Fatal(err)
	}
	if err := f.Covers(append(assets, "synthetic:NOPE")); err == nil {
		t.Fatal("topology asset without an owner accepted")
	}
	f.Assets["synthetic:EXTRA"] = "engine-a"
	if err := f.Covers(assets); err == nil {
		t.Fatal("asset outside the topology accepted")
	}
}
