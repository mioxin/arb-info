package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// environment is environment.json: what a measured number depends on. It
// holds no host, user, container or path names and no addresses, because it
// is published with the results. Values the machine does not tell are
// "unknown".
type environment struct {
	RecordedAt string `json:"recorded_at"`
	CPU        string `json:"cpu"`
	Threads    int    `json:"threads"`
	MemoryMB   int64  `json:"memory_mb"`
	Disk       disk   `json:"disk"`
	Kernel     string `json:"kernel"`
	// Tools maps each tool to its version, "absent" or "failed".
	Tools map[string]string `json:"tools"`
	// ClockSynchronized is yes, no or unknown.
	ClockSynchronized string `json:"clock_synchronized"`
	Revision          string `json:"revision"`
	Tree              string `json:"tree"` // clean or dirty
	// Digests are the SHA-256 sums of the files that define the load, by
	// their path in the repository.
	Digests map[string]string `json:"digests"`
	// OtherContainers is the number of containers running before the stack
	// under test starts, or null without a container engine.
	OtherContainers *int `json:"other_containers"`
}

// disk describes the file system of the record itself, which must be the
// one that holds the database volumes.
type disk struct {
	FileSystem  string  `json:"file_system"`
	Type        string  `json:"type"` // solid-state, rotational or unknown
	FreeMB      int64   `json:"free_mb"`
	SyncWriteMS float64 `json:"sync_write_ms"` // median of a synced 4 KiB write
}

const unknown = "unknown"

// fileSystems names the file system types of statfs(2) that are likely
// under a database, and the two that keep files in memory.
var fileSystems = map[uint32]string{
	0xEF53:     "ext",
	0x58465342: "xfs",
	0x9123683E: "btrfs",
	0x2FC12FC1: "zfs",
	0x794C7630: "overlay",
	0x01021994: "tmpfs",
	0x858458F6: "ramfs",
}

// tools are the programs a load run uses, with the arguments that print
// their versions.
var tools = map[string][]string{
	"go":             {"go", "version"},
	"docker":         {"docker", "--version"},
	"docker compose": {"docker", "compose", "version"},
	"node":           {"node", "--version"},
	"k3d":            {"k3d", "version"},
	"kustomize":      {"kustomize", "version"},
}

// recordEnvironment describes this machine. dir is on the disk to measure;
// files are the ones to digest, as paths in the repository, the working
// directory.
func recordEnvironment(ctx context.Context, dir string, files ...string) (environment, error) {
	env := environment{
		RecordedAt: time.Now().UTC().Format(time.RFC3339),
		CPU:        procValue("/proc/cpuinfo", "model name"),
		Threads:    runtime.NumCPU(),
		Kernel:     unknown,
		Tools:      map[string]string{},
		Digests:    map[string]string{},
	}
	kb, err := strconv.ParseInt(strings.TrimSuffix(procValue("/proc/meminfo", "MemTotal"), " kB"), 10, 64)
	if err != nil {
		return environment{}, fmt.Errorf("read the memory size: %w", err)
	}
	env.MemoryMB = kb / 1024
	if raw, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		env.Kernel = strings.TrimSpace(string(raw))
	}
	if env.Disk, err = measureDisk(dir); err != nil {
		return environment{}, err
	}
	for name, command := range tools {
		env.Tools[name] = toolVersion(ctx, command)
	}
	env.ClockSynchronized = unknown
	if out, err := output(ctx, "timedatectl", "show", "--property=NTPSynchronized", "--value"); err == nil && (out == "yes" || out == "no") {
		env.ClockSynchronized = out
	}
	if env.Revision, err = output(ctx, "git", "rev-parse", "HEAD"); err != nil {
		return environment{}, fmt.Errorf("read the revision: %w", err)
	}
	changes, err := output(ctx, "git", "status", "--porcelain")
	if err != nil {
		return environment{}, fmt.Errorf("read the tree state: %w", err)
	}
	env.Tree = "clean"
	if changes != "" {
		env.Tree = "dirty"
	}
	for _, file := range files {
		if !filepath.IsLocal(file) {
			return environment{}, errors.New("a digested file must be given by its path in the repository")
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			return environment{}, err
		}
		sum := sha256.Sum256(raw)
		env.Digests[filepath.ToSlash(filepath.Clean(file))] = hex.EncodeToString(sum[:])
	}
	if ids, err := output(ctx, "docker", "ps", "--quiet"); err == nil {
		n := len(strings.Fields(ids))
		env.OtherContainers = &n
	}
	return env, nil
}

// procValue returns the first value of a "name : value" line, or unknown.
func procValue(file, name string) string {
	f, err := os.Open(file)
	if err != nil {
		return unknown
	}
	defer f.Close()
	for lines := bufio.NewScanner(f); lines.Scan(); {
		if key, value, ok := strings.Cut(lines.Text(), ":"); ok && strings.TrimSpace(key) == name {
			return strings.TrimSpace(value)
		}
	}
	return unknown
}

var versionNumber = regexp.MustCompile(`\d+\.\d+(\.\d+)?`)

// toolVersion keeps only the version number of what the tool prints, so
// that no path or host name slips into the record.
func toolVersion(ctx context.Context, command []string) string {
	if _, err := exec.LookPath(command[0]); err != nil {
		return "absent"
	}
	out, err := output(ctx, command[0], command[1:]...)
	version := versionNumber.FindString(out)
	if err != nil || version == "" {
		return "failed"
	}
	return version
}

func output(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	return strings.TrimSpace(string(out)), err
}

func measureDisk(dir string) (disk, error) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(dir, &fs); err != nil {
		return disk{}, fmt.Errorf("read the free disk space: %w", err)
	}
	name, ok := fileSystems[uint32(fs.Type)]
	if !ok {
		name = unknown
	}
	if name == "tmpfs" || name == "ramfs" {
		return disk{}, fmt.Errorf("the output directory is in memory (%s): put it on the disk that holds the database volumes, because its synced writes are measured", name)
	}
	d := disk{FileSystem: name, Type: diskType(dir), FreeMB: int64(fs.Bavail) * int64(fs.Bsize) / (1 << 20)}
	f, err := os.CreateTemp(dir, ".sync-write-*")
	if err != nil {
		return disk{}, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	block := make([]byte, 4096)
	took := make([]time.Duration, 101)
	for i := range took {
		start := time.Now()
		if _, err := f.Write(block); err != nil {
			return disk{}, err
		}
		if err := f.Sync(); err != nil {
			return disk{}, err
		}
		took[i] = time.Since(start)
	}
	slices.Sort(took)
	d.SyncWriteMS = took[len(took)/2].Seconds() * 1000
	return d, nil
}

// diskType asks the kernel about the block device below dir. A partition
// has no queue of its own; its parent directory is the whole disk.
func diskType(dir string) string {
	var st syscall.Stat_t
	if err := syscall.Stat(dir, &st); err != nil {
		return unknown
	}
	dev := uint64(st.Dev)
	major, minor := (dev>>8)&0xfff, dev&0xff|(dev>>12)&0xfff00
	device, err := filepath.EvalSymlinks(fmt.Sprintf("/sys/dev/block/%d:%d", major, minor))
	if err != nil {
		return unknown
	}
	for _, d := range []string{device, filepath.Dir(device)} {
		raw, err := os.ReadFile(filepath.Join(d, "queue", "rotational"))
		if err != nil {
			continue
		}
		if strings.TrimSpace(string(raw)) == "0" {
			return "solid-state"
		}
		return "rotational"
	}
	return unknown
}
