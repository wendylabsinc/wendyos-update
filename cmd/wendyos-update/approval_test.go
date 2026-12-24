package main

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

func TestApproval(t *testing.T) {
	for _, reply := range []string{"Y", "N", "", "\n"} {
		var out strings.Builder
		err := requestApproval(context.Background(), "/target", strings.NewReader(reply), &out)
		if (err == nil) != (reply == "Y") || out.String() != "{\"driver_gate\":\"/target\"}\n" {
			t.Errorf("reply %q: %v %s", reply, err, out.String())
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if requestApproval(ctx, "/target", strings.NewReader("Y"), new(strings.Builder)) == nil {
		t.Fatal("cancelled activation accepted")
	}
}

// SIGTERM cancels ctx while the caller may still hold stdin open.
func TestApprovalStopsWaitingOnCancel(t *testing.T) {
	in, hold := io.Pipe()
	defer hold.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- requestApproval(ctx, "/target", in, io.Discard) }()
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled activation accepted")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting for a reply after cancel")
	}
}

func TestUngatedInstallRefusesActivationAfterCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	check := beforeActivate(ctx, false)
	if err := check(""); err != nil {
		t.Fatal(err)
	}
	cancel()
	if check("") == nil {
		t.Fatal("cancelled install may still activate")
	}
}
