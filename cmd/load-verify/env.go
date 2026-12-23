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

// disk describes the file system that holds the database.
type disk struct {
	FileSystem string `json:"file_system"`
	// ImageOn is the file system that holds the image file, when FileSystem
	// is in one. Type is then the disk of the image file.
	ImageOn     string  `json:"image_on,omitempty"`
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
	0x65735546: "fuse",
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

// fileSystem names the file system of dir.
func fileSystem(dir string) (name string, fs syscall.Statfs_t, err error) {
	if err := syscall.Statfs(dir, &fs); err != nil {
		return "", fs, fmt.Errorf("read the free disk space: %w", err)
	}
	name, ok := fileSystems[uint32(fs.Type)]
	if !ok {
		name = unknown
	}
	return name, fs, nil
}

func measureDisk(dir string) (disk, error) {
	name, fs, err := fileSystem(dir)
	if err != nil {
		return disk{}, err
	}
	if name == "tmpfs" || name == "ramfs" {
		return disk{}, fmt.Errorf("the measured directory is in memory (%s): it must be on the disk that holds the database, because synced writes are measured", name)
	}
	device := blockDevice(dir)
	d := disk{FileSystem: name, Type: diskType(device), FreeMB: int64(fs.Bavail) * int64(fs.Bsize) / (1 << 20)}
	if image, err := os.ReadFile(filepath.Join(device, "loop", "backing_file")); err == nil {
		host := filepath.Dir(strings.TrimSpace(string(image)))
		if d.ImageOn, _, err = fileSystem(host); err != nil {
			return disk{}, err
		}
		d.Type = diskType(blockDevice(host))
	}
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

// blockDevice is the directory in /sys of the block device below dir, empty
// when there is none.
func blockDevice(dir string) string {
	var st syscall.Stat_t
	if err := syscall.Stat(dir, &st); err != nil {
		return ""
	}
	dev := uint64(st.Dev)
	major, minor := (dev>>8)&0xfff, dev&0xff|(dev>>12)&0xfff00
	device, err := filepath.EvalSymlinks(fmt.Sprintf("/sys/dev/block/%d:%d", major, minor))
	if err != nil {
		return ""
	}
	return device
}

// diskType asks the kernel about a block device. A partition has no queue
// of its own; its parent directory is the whole disk.
func diskType(device string) string {
	if device == "" {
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
		// A USB bridge often hides that the disk behind it is solid-state.
		if strings.Contains(device, "/usb") {
			return unknown
		}
		return "rotational"
	}
	return unknown
}
