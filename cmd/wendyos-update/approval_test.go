package main

import (
	"context"
	"strings"
	"testing"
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
