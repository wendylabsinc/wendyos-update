package engine

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadOSRelease(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		want          osRelease
	}{
		{
			name:    "version and build",
			content: "ID=wendyos\nVERSION=\"0.20.0 (blacksail)\"\nVERSION_ID=0.20.0\nBUILD_ID=\"nightly-20261022T070005\"\n",
			want:    osRelease{version: "0.20.0 (blacksail)", buildID: "nightly-20261022T070005"},
		},
		{
			// Images built before BUILD_ID was published.
			name:    "no build id",
			content: "VERSION=\"0.20.0 (blacksail)\"\nVERSION_ID=0.20.0\n",
			want:    osRelease{version: "0.20.0 (blacksail)"},
		},
		{
			name:    "version id only",
			content: "VERSION_ID=0.20.0\nBUILD_ID=pr-316\n",
			want:    osRelease{version: "0.20.0", buildID: "pr-316"},
		},
		{
			// VERSION wins wherever it appears, and prefixes must not match.
			name:    "order and prefixes",
			content: "VERSION_ID=0.20.0\nBUILD_ID_EXTRA=x\nVERSION=\"0.20.0 (blacksail)\"\n",
			want:    osRelease{version: "0.20.0 (blacksail)"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "os-release")
			if err := os.WriteFile(path, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			if got := readOSRelease(path); got != tc.want {
				t.Fatalf("readOSRelease = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestReadOSReleaseMissingFile(t *testing.T) {
	if got := readOSRelease(filepath.Join(t.TempDir(), "absent")); got != (osRelease{}) {
		t.Fatalf("readOSRelease on a missing file = %+v, want empty", got)
	}
}
