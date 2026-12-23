package qaproc

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/service"
)

// childEnv makes the test binary run a bare service instead of the tests.
const childEnv = "ARB_QAPROC_TEST_CHILD"

func TestMain(m *testing.M) {
	if os.Getenv(childEnv) == "1" {
		service.Main("child")
		return
	}
	os.Exit(m.Run())
}

func start(t *testing.T, env ...string) (*Process, string, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "child.log")
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	p, err := Start(ctx, "child", os.Args[0], append(env, childEnv+"=1"), out)
	t.Cleanup(p.Stop)
	return p, path, err
}

func TestStartReadsThePortBack(t *testing.T) {
	first, path, err := start(t)
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := start(t)
	if err != nil {
		t.Fatal(err)
	}
	if first.Base == second.Base || strings.HasSuffix(first.Base, ":0") {
		t.Fatalf("bases %q and %q", first.Base, second.Base)
	}
	if _, ended := first.Exited(0); ended {
		t.Fatal("the service ended")
	}
	first.Stop()
	if err, ended := first.Exited(0); !ended || err != nil {
		t.Fatalf("after Stop: ended %t, %v", ended, err)
	}
	log, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "address="+strings.TrimPrefix(first.Base, "http://")) {
		t.Fatalf("log: %s", log)
	}
}

func TestStartReturnsACrashedProcess(t *testing.T) {
	p, _, err := start(t, "HTTP_ADDR=invalid")
	if p == nil || err == nil || !strings.Contains(err.Error(), "exited while it started") {
		t.Fatalf("process %v, error %v", p, err)
	}
	if exitErr, ended := p.Exited(0); !ended || exitErr == nil {
		t.Fatalf("ended %t, exit error %v", ended, exitErr)
	}
}
