// Command metrics-verify reads /metrics of running services and fails when
// one shows a metric, a label or a label value that the catalog does not
// have, or misses one (internal/metrics/metricscheck).
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mioxin/arb-info/internal/metrics/metricscheck"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "metrics-verify:", err)
		os.Exit(1)
	}
}

func run() error {
	feeds := flag.String("feeds", "", "feeds file of the deployment")
	topology := flag.String("topology", "", "topology file of the deployment")
	report := flag.String("report", "", "directory that keeps the output of each service")
	flag.Parse()
	if flag.NArg() == 0 || *report == "" {
		return errors.New("usage: metrics-verify -feeds FILE -topology FILE -report DIR service=http://host:port ...")
	}
	catalog, err := metricscheck.NewCatalog(*feeds, *topology)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 5 * time.Second}
	var errs []error
	for _, target := range flag.Args() {
		service, base, ok := strings.Cut(target, "=")
		if !ok {
			return fmt.Errorf("target %q: want service=URL", target)
		}
		output, err := scrape(client, base+"/metrics")
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", service, err))
			continue
		}
		if err := os.WriteFile(filepath.Join(*report, "metrics-"+service+".txt"), output, 0o600); err != nil {
			return err
		}
		if err := catalog.Check(service, bytes.NewReader(output)); err != nil {
			errs = append(errs, err)
			continue
		}
		fmt.Printf("%s: %d bytes of metrics, all in the catalog\n", service, len(output))
	}
	return errors.Join(errs...)
}

func scrape(client *http.Client, url string) ([]byte, error) {
	resp, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return io.ReadAll(resp.Body)
}
