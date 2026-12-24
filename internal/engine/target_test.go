package engine

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/wendylabsinc/wendyos-update/internal/connector"
)

func TestSlotMounts(t *testing.T) {
	const info = `22 1 8:1 / / rw - ext4 /dev/a rw
40 22 8:2 / /tmp/wendyos-target-123 ro,nosuid shared:5 - ext4 /dev/b ro
41 22 8:2 / /tmp/wendyos-slot-9 ro - ext4 /dev/b ro
42 22 8:2 / /srv/wendyos-target-1/data rw - ext4 /dev/b rw
43 22 8:2 / /run/wendyos-update-slot-4 ro - ext4 /dev/b ro
44 22 8:3 / /run/wendyos-update-esp-5 ro - vfat /dev/c ro
`
	got, err := slotMounts(strings.NewReader(info))
	want := []string{"/tmp/wendyos-target-123", "/tmp/wendyos-slot-9", "/run/wendyos-update-slot-4"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %v, %v; want %v", got, err, want)
	}
}

// Needs mount rights: run as root, or under `unshare -rm`.
func TestInstallReleasesStaleSlotMount(t *testing.T) {
	for _, busy := range []bool{false, true} {
		dir := filepath.Join(t.TempDir(), targetPrefix+"1")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mount("tmpfs", dir, "tmpfs", 0, ""); errors.Is(err, unix.EPERM) {
			t.Skip("mounting is not permitted")
		} else if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = unix.Unmount(dir, unix.MNT_DETACH) })
		if busy {
			f, err := os.Create(filepath.Join(dir, "open"))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
		}
		f := &fakeConn{cur: connector.SlotA}
		e := testEngine(t, f)
		art, _ := buildArtifact(t, nil)
		_, err := e.Install(bytes.NewReader(art))
		if (err != nil) != busy {
			t.Fatalf("busy=%v: %v", busy, err)
		}
		if busy {
			if !strings.Contains(err.Error(), "release leftover slot mount") || len(f.swapped) != 0 {
				t.Fatalf("wrote over a slot in use: %v", err)
			}
		} else if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("stale target left behind: %v", err)
		}
	}
}
