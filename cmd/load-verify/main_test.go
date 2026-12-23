package main

import (
	"encoding/json"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestEnvironmentIdentifiesNothing records the environment with tools that
// also print names and addresses, and searches the result for them.
func TestEnvironmentIdentifiesNothing(t *testing.T) {
	bin := t.TempDir()
	fake := func(name, script string) {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	fake("docker", `case "$1" in
ps) printf 'secret-container-1\nsecret-container-2\n' ;;
compose) exit 1 ;;
*) echo "Docker version 29.1.2 on secret-host 192.0.2.7 /home/secret-user" ;;
esac`)
	fake("k3d", `echo "k3d from /home/secret-user"`)
	fake("timedatectl", `echo yes`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Chdir("../..")

	// Not t.TempDir: it may be in memory, which env refuses.
	if err := os.MkdirAll("build", 0o755); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("build", "load-verify-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	out := filepath.Join(dir, "environment.json")
	if err := run([]string{"env", "-out", out}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var env environment
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	if env.Tools["docker"] != "29.1.2" || env.Tools["docker compose"] != "failed" || env.Tools["k3d"] != "failed" {
		t.Errorf("tools: %v", env.Tools)
	}
	if env.OtherContainers == nil || *env.OtherContainers != 2 || env.ClockSynchronized != "yes" {
		t.Errorf("containers %v, clock %s; want 2 and yes", env.OtherContainers, env.ClockSynchronized)
	}
	if env.Threads < 1 || env.MemoryMB < 1 || env.Disk.SyncWriteMS <= 0 || env.Disk.FileSystem == "" || len(env.Revision) != 40 || len(env.Digests) != 4 {
		t.Errorf("incomplete record: %s", raw)
	}

	private := []string{"secret", filepath.Dir(out)}
	if host, err := os.Hostname(); err == nil {
		private = append(private, host)
	}
	if u, err := user.Current(); err == nil {
		private = append(private, u.Username, u.HomeDir)
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		private = append(private, strings.Split(a.String(), "/")[0])
	}
	for _, p := range private {
		// Whole words: a user may be called "go".
		if regexp.MustCompile(`(^|\W)` + regexp.QuoteMeta(p) + `($|\W)`).Match(raw) {
			t.Errorf("the record contains %q", p)
		}
	}
}

func TestDiskInMemoryIsRefused(t *testing.T) {
	const shm = "/dev/shm"
	if _, err := os.Stat(shm); err != nil {
		t.Skip("no in-memory file system: ", err)
	}
	if _, err := measureDisk(shm); err == nil || !strings.Contains(err.Error(), "in memory (tmpfs)") {
		t.Errorf("got %v, want a refusal", err)
	}
	t.Chdir("../..")
	err := run([]string{"env", "-disk", shm, "-out", "build/environment.json"})
	if err == nil || !strings.Contains(err.Error(), "in memory (tmpfs)") {
		t.Errorf("env -disk: got %v, want a refusal", err)
	}
}

func TestAbsentToolIsRecorded(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if got := toolVersion(t.Context(), []string{"k3d", "version"}); got != "absent" {
		t.Errorf("a missing tool is recorded as %q", got)
	}
}

func TestRenderCommand(t *testing.T) {
	t.Chdir("../..")
	dir := t.TempDir()
	if err := run([]string{"render", "-run", "steady", "-rate", "2", "-out", dir}); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(files) != 6 {
		t.Fatalf("rendered %v (%v), want 6 files", files, err)
	}
	for name, args := range map[string][]string{
		"no command": nil, "unknown command": {"report"},
		"no output": {"render", "-run", "steady", "-rate", "2"},
		"no rate":   {"render", "-run", "steady", "-out", dir},
		"soak":      {"render", "-run", "soak", "-out", dir},
	} {
		if err := run(args); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
