package blockdev

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func sha256hex(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// target creates a pre-existing file standing in for the partition node
// (WriteImage must never create its target).
func target(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake-partition")
	if err := os.WriteFile(p, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// DeviceCapacity reports the byte size of a device/file via seek-to-end
// (a partition block device reports its exact size the same way). Used by
// the install capacity pre-flight to reject an oversized payload up front.
func TestDeviceCapacity(t *testing.T) {
	p := target(t)
	if err := os.Truncate(p, 8192); err != nil {
		t.Fatal(err)
	}
	got, err := DeviceCapacity(p)
	if err != nil {
		t.Fatalf("DeviceCapacity: %v", err)
	}
	if got != 8192 {
		t.Fatalf("DeviceCapacity = %d, want 8192", got)
	}
}

func TestDeviceCapacityMissing(t *testing.T) {
	if _, err := DeviceCapacity(filepath.Join(t.TempDir(), "nope")); err == nil {
		t.Fatal("DeviceCapacity on a missing path should error (callers fail open)")
	}
}

func TestWriteImageZstd(t *testing.T) {
	image := bytes.Repeat([]byte("rootfs data "), 100000) // ~1.2 MB, crosses buffer boundary
	var comp bytes.Buffer
	zw, _ := zstd.NewWriter(&comp)
	zw.Write(image)
	zw.Close()

	dst := target(t)
	var lastProgress int64
	n, digest, err := WriteImage(dst, &comp, "zstd", func(w int64) { lastProgress = w })
	if err != nil {
		t.Fatal(err)
	}
	if n != int64(len(image)) || lastProgress != n {
		t.Fatalf("written=%d progress=%d want %d", n, lastProgress, len(image))
	}
	if digest != sha256hex(image) {
		t.Fatal("digest mismatch")
	}
	got, _ := os.ReadFile(dst)
	if !bytes.Equal(got, image) {
		t.Fatal("device content differs")
	}
}

func TestWriteImageGzip(t *testing.T) {
	image := []byte("small image")
	var comp bytes.Buffer
	gw := gzip.NewWriter(&comp)
	gw.Write(image)
	gw.Close()

	dst := target(t)
	n, digest, err := WriteImage(dst, &comp, "gzip", nil)
	if err != nil {
		t.Fatal(err)
	}
	if n != int64(len(image)) || digest != sha256hex(image) {
		t.Fatalf("n=%d digest=%s", n, digest)
	}
}

func TestWriteImageNone(t *testing.T) {
	image := []byte("uncompressed image")
	dst := target(t)
	n, digest, err := WriteImage(dst, bytes.NewReader(image), "none", nil)
	if err != nil {
		t.Fatal(err)
	}
	if n != int64(len(image)) || digest != sha256hex(image) {
		t.Fatalf("n=%d digest=%s", n, digest)
	}
}

func TestWriteImageUnknownCompression(t *testing.T) {
	if _, _, err := WriteImage(target(t), bytes.NewReader(nil), "xz", nil); err == nil {
		t.Fatal("expected unsupported-compression error")
	}
}

func TestWriteImageMissingTarget(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-device")
	_, _, err := WriteImage(missing, bytes.NewReader([]byte("x")), "none", nil)
	if err == nil {
		t.Fatal("expected error: target must exist (never create a file where a device was expected)")
	}
	if _, statErr := os.Stat(missing); !os.IsNotExist(statErr) {
		t.Fatal("WriteImage created its target — must never happen")
	}
}

func TestWriteImageCorruptStream(t *testing.T) {
	dst := target(t)
	if _, _, err := WriteImage(dst, bytes.NewReader([]byte("not zstd at all")), "zstd", nil); err == nil {
		t.Fatal("expected decompression error")
	}
}

// The two-block frame from CVE-2026-116591 crashed the decoder. Reference zstd
// accepts it, so only a panic is a failure.
func TestWriteImageMalformedHuffmanTable(t *testing.T) {
	frame := slices.Concat(
		[]byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x38, 0x74, 0x06, 0x00, 0x42, 0xb8, 0x32, 0x0d, 0x1a, 0x00, 0x00, 0x00, 0x90, 0xaf, 0xfa, 0xff, 0x03, 0x00, 0x80, 0xff, 0x7f},
		bytes.Repeat([]byte{0xa5, 0x94, 0x52, 0x4a, 0x29}, 37),
		[]byte{0xa5, 0x94, 0x12, 0x00, 0xad, 0x56, 0x03, 0xee, 0xff, 0xdf, 0xb3, 0x1a, 0x1c, 0x1a, 0x00, 0xe0, 0xff, 0x1f, 0x0f, 0xb1, 0x9c, 0x5a, 0xcf, 0x4d, 0xe4, 0x1d, 0x7b, 0xab, 0x99, 0x5e, 0x01, 0x51, 0xa4, 0x73, 0xd8, 0xb1, 0xf3, 0x39, 0x4b, 0x67, 0xf6, 0xab, 0x1a, 0xab, 0x1a, 0xab, 0x1a},
		bytes.Repeat([]byte{0x8c, 0x31, 0xc6, 0x18, 0x63}, 1365),
		[]byte{0x8c, 0x31},
		bytes.Repeat([]byte{0x63, 0x8c, 0x31, 0xc6, 0x18}, 1365),
		[]byte{0x63, 0x2c},
		bytes.Repeat([]byte{0x31, 0xc6, 0x18, 0x63, 0x8c}, 1365),
		[]byte{0x31, 0x46},
		bytes.Repeat([]byte{0x31, 0xc6, 0x18, 0x63, 0x8c}, 1365),
		[]byte{0x31, 0x06, 0x00},
	)
	n, _, err := WriteImage(target(t), bytes.NewReader(frame), "zstd", nil)
	t.Logf("wrote %d bytes, err %v", n, err)
}
