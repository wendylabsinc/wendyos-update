package engine

// Per-slot status detail for the `status` verb. os-release/kernel are read live
// for the booted slot and via a read-only mount of the inactive slot's
// rootfs. All of it is best-effort.

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// SlotState is one A/B slot's status. Empty fields are omitted by the
// formatter (e.g. distro/kernel when the inactive slot can't be mounted,
// or RootfsHealth on boards with no per-slot health marker).
type SlotState struct {
	Slot         string `json:"slot"`
	Booted       bool   `json:"booted"`
	Partition    string `json:"partition,omitempty"`
	Distro       string `json:"distro,omitempty"`
	BuildID      string `json:"build_id,omitempty"`
	Kernel       string `json:"kernel,omitempty"`
	RootfsHealth string `json:"rootfs_health,omitempty"`
	Retries      string `json:"retries,omitempty"`
	Note         string `json:"note,omitempty"`
}

func currentKernel() string {
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		return ""
	}
	return unix.ByteSliceToString(u.Release[:])
}

// slotVersions mounts dev read-only and reads an inactive slot's os-release
// and kernel version. Best-effort: returns empty values on any failure (not
// root, unmountable, unexpected layout). The mount is detached on return.
func slotVersions(dev string) (rel osRelease, kernel string) {
	if dev == "" {
		return osRelease{}, ""
	}
	dir, err := os.MkdirTemp("", "wendyos-slot-")
	if err != nil {
		return osRelease{}, ""
	}
	defer os.RemoveAll(dir)
	if err := unix.Mount(dev, dir, "ext4", unix.MS_RDONLY|unix.MS_NOATIME, ""); err != nil {
		return osRelease{}, ""
	}
	defer unix.Unmount(dir, unix.MNT_DETACH)
	return readOSRelease(filepath.Join(dir, DefaultOSReleasePath)),
		kernelFromModules(filepath.Join(dir, "lib/modules"))
}

// osRelease holds the os-release fields the engine reports.
type osRelease struct {
	// version is VERSION (preferred — it carries the codename) or VERSION_ID.
	version string
	// buildID is BUILD_ID, which tells apart builds that share version.
	buildID string
}

// readOSRelease reads an os-release file. Empty fields if the file or keys
// are absent.
func readOSRelease(path string) osRelease {
	f, err := os.Open(path)
	if err != nil {
		return osRelease{}
	}
	defer f.Close()
	var rel osRelease
	var versionID string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		key, value, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok {
			continue
		}
		value = strings.Trim(value, `"`)
		switch key {
		case "VERSION":
			rel.version = value
		case "VERSION_ID":
			versionID = value
		case "BUILD_ID":
			rel.buildID = value
		}
	}
	if rel.version == "" {
		rel.version = versionID
	}
	return rel
}

// kernelFromModules returns the kernel version from a /lib/modules directory
// (the highest-sorted entry — normally the only one). Empty if none exist.
func kernelFromModules(dir string) string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	best := ""
	for _, e := range ents {
		if e.IsDir() && e.Name() > best {
			best = e.Name()
		}
	}
	return best
}
