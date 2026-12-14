package topology

import (
	"errors"
	"strings"
	"testing"
)

func demo(t *testing.T) Config {
	t.Helper()
	c, err := Load("../../deploy/topology/demo.json")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestResolveCanonicalizesAndRejectsUnknownViews(t *testing.T) {
	c := demo(t)
	cases := []struct {
		preset, size, want string
		err                bool
	}{
		{"", "", "demo-preset-1|100", false},
		{"", "100.00", "demo-preset-1|100", false},
		{"demo-preset-1", "1000", "demo-preset-1|1000", false},
		{"demo-preset-2", "500.0", "demo-preset-2|500", false},
		{"demo-preset-2", "", "", true}, // the default size is not offered by preset 2
		{"", "250", "", true},
		{"unknown", "100", "", true},
		{"", "-1", "", true},
		{"", "abc", "", true},
	}
	for _, tc := range cases {
		v, err := c.Resolve(tc.preset, tc.size)
		if tc.err {
			if !errors.Is(err, ErrUnknownView) {
				t.Errorf("Resolve(%q, %q) = %v, %v; want ErrUnknownView", tc.preset, tc.size, v, err)
			}
			continue
		}
		if err != nil || v.Key() != tc.want {
			t.Errorf("Resolve(%q, %q) = %q, %v; want %q", tc.preset, tc.size, v.Key(), err, tc.want)
		}
	}
}

func TestInstancesExpandEveryAssetPresetAndSize(t *testing.T) {
	c := demo(t)
	ins, err := c.Instances("ep1", func() int64 { return 0 })
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, in := range ins {
		keys = append(keys, in.View.Key())
		if in.Partition != "synthetic_BTC" || !strings.HasPrefix(in.Config.EpisodePrefix, "ep1.synthetic_BTC."+in.View.PresetVersion+"."+in.View.RequestedQuote) {
			t.Errorf("instance %+v has partition %s prefix %s", in.View, in.Partition, in.Config.EpisodePrefix)
		}
	}
	if got := strings.Join(keys, ","); got != "demo-preset-1|100,demo-preset-1|1000,demo-preset-2|500" {
		t.Fatalf("views %s", got)
	}
	if _, err := c.Instances("", func() int64 { return 0 }); err == nil {
		t.Fatal("an empty epoch must be rejected")
	}
}

func TestLoadRejectsUnknownFieldsAndBadDefaults(t *testing.T) {
	c := demo(t)
	c.Default = View{PresetVersion: "demo-preset-1", RequestedQuote: "7"}
	if err := c.normalize(); err == nil {
		t.Fatal("a default view outside the presets must be rejected")
	}
	c = demo(t)
	c.Presets[0].Sizes = []string{"100", "100.0"}
	if err := c.normalize(); err == nil {
		t.Fatal("sizes equal in canonical form must be rejected")
	}
	c = demo(t)
	second := c.Assets[0]
	second.AssetID = "synthetic_BTC"
	c.Assets = append(c.Assets, second)
	if err := c.normalize(); err == nil {
		t.Fatal("assets sharing a subject partition must be rejected")
	}
}
