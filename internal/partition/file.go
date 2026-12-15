package partition

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/mioxin/arb-info/internal/signals"
)

// File is the static assignment (PARTITIONS_FILE): which engine instance
// owns each canonical asset's calculation partition, and which one hosts
// the history/projection consumers.
type File struct {
	Consumers string            `json:"consumers"`
	Assets    map[string]string `json:"assets"`
}

// LoadFile reads and validates a partitions file.
func LoadFile(path string) (File, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return File{}, err
	}
	var f File
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return File{}, fmt.Errorf("partitions %s: %w", path, err)
	}
	if _, err := f.Owners(); err != nil {
		return File{}, fmt.Errorf("partitions %s: %w", path, err)
	}
	return f, nil
}

// Owners maps every partition token, and the consumer role, to its owner.
// Two assets that share a token, an asset whose token is the reserved
// consumer row, and empty names are errors.
func (f File) Owners() (map[string]string, error) {
	if f.Consumers == "" {
		return nil, fmt.Errorf("consumers instance is required")
	}
	if len(f.Assets) == 0 {
		return nil, fmt.Errorf("at least one asset is required")
	}
	owners := map[string]string{Consumers: f.Consumers}
	assetOf := map[string]string{}
	for asset, owner := range f.Assets {
		if owner == "" {
			return nil, fmt.Errorf("asset %q has no owner", asset)
		}
		p, err := signals.Partition(asset)
		if err != nil {
			return nil, err
		}
		// Tokens starting with "__" are reserved for rows like Consumers;
		// the topology rejects them too.
		if strings.HasPrefix(p, "__") {
			return nil, fmt.Errorf("asset %q maps to the reserved partition %s", asset, p)
		}
		if other, dup := assetOf[p]; dup {
			return nil, fmt.Errorf("assets %q and %q share partition %s", other, asset, p)
		}
		assetOf[p] = asset
		owners[p] = owner
	}
	return owners, nil
}

// Covers checks that the file assigns exactly the topology's assets: an
// unassigned asset would never be calculated, and an asset the topology
// lacks would be a partition nobody calculates.
func (f File) Covers(assets []string) error {
	inTopology := make(map[string]bool, len(assets))
	for _, a := range assets {
		inTopology[a] = true
		if _, ok := f.Assets[a]; !ok {
			return fmt.Errorf("partitions: topology asset %q has no owner", a)
		}
	}
	for a := range f.Assets {
		if !inTopology[a] {
			return fmt.Errorf("partitions: asset %q is not in the topology", a)
		}
	}
	return nil
}
