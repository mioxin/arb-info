// Package natsconntest makes keys for the tests that need no server which
// knows them.
package natsconntest

import (
	"testing"

	"github.com/nats-io/nkeys"
)

// Seed is a new secret key of a user.
func Seed(t testing.TB) string {
	t.Helper()
	key, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	seed, err := key.Seed()
	if err != nil {
		t.Fatal(err)
	}
	return string(seed)
}
