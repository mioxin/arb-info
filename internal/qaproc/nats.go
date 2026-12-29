package qaproc

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/nats-io/nats.go"

	"github.com/mioxin/arb-info/internal/natsconn"
)

// The users of deploy/nats/nats.conf that are no service, and the user of the
// test programs, which may do everything and exists only in their stacks.
const (
	Operator = "operator"
	Verifier = "verifier"
)

// NATS is the server of a stack with the keys of its users.
type NATS struct {
	url   string
	seeds map[string]string // by user
}

// shipped are the files of deploy/nats/create-keys.sh.
var shipped = map[string]string{
	natsconn.Engine: "nats-engine.env", natsconn.MarketData: "nats-market-data.env", natsconn.Notifier: "nats-notifier.env",
	Operator: "nats-operator.seed",
}

// LoadNATS reads NATS_URL and the keys that qa/nats.sh wrote to QA_NATS_KEYS.
func LoadNATS() (NATS, error) {
	url, dir := os.Getenv("NATS_URL"), os.Getenv("QA_NATS_KEYS")
	if url == "" || dir == "" {
		return NATS{}, errors.New("NATS_URL and QA_NATS_KEYS are required")
	}
	files := maps.Clone(shipped)
	files[Verifier] = "nats-verifier.env"
	return loadNATS(url, dir, files)
}

func loadNATS(url, dir string, files map[string]string) (NATS, error) {
	n := NATS{url: url, seeds: map[string]string{}}
	for user, file := range files {
		raw, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			return NATS{}, err
		}
		n.seeds[user] = strings.TrimPrefix(strings.TrimSpace(string(raw)), "NATS_NKEY_SEED=")
	}
	return n, nil
}

// Env is the environment with which a service logs in as user. Each service
// gets its own key, so that a run also tests the rights of deploy/nats/nats.conf.
func (n NATS) Env(user string) []string {
	return []string{"NATS_URL=" + n.url, "NATS_NKEY_SEED=" + n.seeds[user]}
}

// Login is the same for a service inside a test.
func (n NATS) Login(user string) (url, seed string) { return n.url, n.seeds[user] }

// ConnectAs connects as one of the users.
func (n NATS) ConnectAs(ctx context.Context, user string, options ...nats.Option) (*natsconn.Conn, error) {
	return natsconn.Connect(ctx, n.url, natsconn.Login{User: user, Seed: n.seeds[user]}, options...)
}

// Connect connects the test program itself.
func (n NATS) Connect(ctx context.Context, options ...nats.Option) (*nats.Conn, error) {
	c, err := n.ConnectAs(ctx, Verifier, options...)
	if err != nil {
		return nil, err
	}
	return c.Conn, nil
}
