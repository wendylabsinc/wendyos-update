package engine

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendyos-update/internal/artifact"
	"github.com/wendylabsinc/wendyos-update/internal/connector"
)

// refusedEngine runs on slot A after the driver gate refused an install to B.
func refusedEngine(t *testing.T) (*Engine, *fakeConn) {
	t.Helper()
	f := &fakeConn{cur: connector.SlotA}
	e := testEngine(t, f)
	art, _ := buildArtifact(t, nil)
	e.BeforeActivate = func(string) error { return errors.New("refused") }
	if _, err := e.Install(bytes.NewReader(art)); err == nil {
		t.Fatal("refused install succeeded")
	}
	return e, f
}

func TestSwitchRefusesUnapprovedSlot(t *testing.T) {
	e, f := refusedEngine(t)
	info, err := e.Status(false)
	if err != nil || info.Unapproved == nil || info.Unapproved.Slot != int(connector.SlotB) || info.Pending != nil {
		t.Fatalf("status = %+v, %v", info, err)
	}
	if err := e.Switch(connector.SlotB); err == nil || !strings.Contains(err.Error(), "not approved") {
		t.Fatalf("switch = %v", err)
	}
	if len(f.prepared)+len(f.swapped) != 0 {
		t.Fatal("changed the boot selection")
	}

	// Firmware may still fall back to B. Leaving it for A must stay possible.
	f.cur = connector.SlotB
	if err := e.Switch(connector.SlotA); err != nil {
		t.Fatalf("switch away from the unapproved slot: %v", err)
	}
}

func TestApprovedInstallClearsUnapproved(t *testing.T) {
	e, _ := refusedEngine(t)
	e.BeforeActivate = nil
	art, _ := buildArtifact(t, nil)
	if _, err := e.Install(bytes.NewReader(art)); err != nil {
		t.Fatalf("a refusal blocked the next install: %v", err)
	}
	if u, err := e.loadUnapproved(); u != nil || err != nil {
		t.Fatalf("unapproved = %+v, %v", u, err)
	}
	if _, err := e.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := e.Switch(connector.SlotB); err != nil {
		t.Fatalf("switch to an approved slot: %v", err)
	}
}

func TestMarkGoodOverridesUnapproved(t *testing.T) {
	e, _ := refusedEngine(t)
	if err := e.MarkGood(); err != nil {
		t.Fatal(err)
	}
	if err := e.Switch(connector.SlotB); err != nil {
		t.Fatal(err)
	}
}

// Rejected before the write, so the other slot still holds its old system.
func TestEarlyRejectKeepsSlotSwitchable(t *testing.T) {
	e := testEngine(t, &fakeConn{cur: connector.SlotA})
	art, _ := buildArtifact(t, func(m *artifact.Manifest) { m.CompatibleDevices = []string{"other"} })
	if _, err := e.Install(bytes.NewReader(art)); err == nil {
		t.Fatal("wrong device accepted")
	}
	if err := e.Switch(connector.SlotB); err != nil {
		t.Fatal(err)
	}
}

func TestUnreadableUnapprovedRecord(t *testing.T) {
	e := testEngine(t, &fakeConn{cur: connector.SlotA})
	if err := os.MkdirAll(e.StateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.unapprovedPath(), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Status(false); err != nil {
		t.Fatalf("status must stay available: %v", err)
	}
	if err := e.Switch(connector.SlotB); err == nil {
		t.Fatal("switched with an unreadable record")
	}
}
