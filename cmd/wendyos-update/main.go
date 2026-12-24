// wendyos-update — generic A/B OTA tool for WendyOS.
// CLI contract: docs/cli-contract.md (v1, frozen).
//
// Exit codes: 0 ok · 1 error · 2 nothing-to-commit · 3 artifact rejected
// · 4 platform verification failed · 5 check: device not ready.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/wendylabsinc/wendyos-update/internal/connector"
	_ "github.com/wendylabsinc/wendyos-update/internal/connector/grubenv"   // register
	_ "github.com/wendylabsinc/wendyos-update/internal/connector/tegrauefi" // register
	_ "github.com/wendylabsinc/wendyos-update/internal/connector/ubootenv"  // register
	"github.com/wendylabsinc/wendyos-update/internal/engine"
	wlog "github.com/wendylabsinc/wendyos-update/internal/log"
)

// HTTP timeouts for streaming installs. No overall client timeout — the
// payload is multi-GB and may legitimately stream for minutes — but each
// connection stage is bounded so a dead/unreachable server fails fast
// instead of hanging forever (the old http.Get default had none).
const (
	httpDialTimeout           = 30 * time.Second
	httpTLSHandshakeTimeout   = 30 * time.Second
	httpResponseHeaderTimeout = 60 * time.Second
)

var installHTTPClient = &http.Client{
	Transport: &http.Transport{
		DialContext:           (&net.Dialer{Timeout: httpDialTimeout}).DialContext,
		TLSHandshakeTimeout:   httpTLSHandshakeTimeout,
		ResponseHeaderTimeout: httpResponseHeaderTimeout,
	},
}

// ctxReader makes an in-progress read abort promptly when ctx is cancelled
// (Ctrl-C / systemd stop), without threading context through the block
// writer. For HTTP the request context already unblocks a blocked Read;
// this also covers local-file reads and tight copy loops.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

const version = "0.1.0-dev"

const configPath = "/etc/wendyos-update/config.json"

// Config is /etc/wendyos-update/config.json — everything optional.
type Config struct {
	Connector      string `json:"connector"`        // override auto-detect
	DeviceTypePath string `json:"device_type_path"` // override /etc/wendyos/device-type
	StateDir       string `json:"state_dir"`        // override /data/wendyos-update
	HooksDir       string `json:"hooks_dir"`        // override /etc/wendyos-update (root of <phase>.d dirs)
	HealthDir      string `json:"health_dir"`       // legacy: override the health phase dir only
}

// ui renders human-facing logs and the progress bar to stderr; stdout
// stays the machine-readable JSON channel (docs/cli-contract.md).
var ui *wlog.Logger

// stdoutIsTTY suppresses the high-frequency progress JSON when a human is
// watching stdout directly — machine callers always pipe stdout, so they
// still get it.
var stdoutIsTTY bool

func main() {
	ui = wlog.New(os.Stderr, wlog.Detect(os.Stderr))
	slog.SetDefault(ui.Slog())
	stdoutIsTTY = wlog.IsTTY(os.Stdout)

	// Cancel long operations (download/write) cleanly on Ctrl-C or a
	// systemd stop, instead of leaving a half-written slot on a hard kill.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}

	// Anchor every invocation in the log (version + verb) — correlates
	// journal entries across the verify/commit service boots.
	slog.Info("wendyos-update", "version", version, "verb", os.Args[1])

	var err error
	switch os.Args[1] {
	case "install":
		gated := len(os.Args) == 4 && os.Args[3] == "--driver-gate"
		if len(os.Args) != 3 && !gated {
			fmt.Fprintln(os.Stderr, "usage: wendyos-update install <url|path> [--driver-gate]")
			os.Exit(1)
		}
		err = cmdInstall(ctx, os.Args[2], gated)
	case "commit":
		err = cmdCommit()
	case "rollback":
		err = cmdRollback()
	case "status":
		statusArgs := os.Args[2:]
		err = cmdStatus(hasFlag(statusArgs, "--json"), hasFlag(statusArgs, "--verbose") || hasFlag(statusArgs, "-v"))
	case "switch":
		if len(os.Args) != 3 {
			fmt.Fprintln(os.Stderr, "usage: wendyos-update switch <other|a|b>")
			os.Exit(1)
		}
		err = cmdSwitch(os.Args[2])
	case "check":
		err = cmdCheck(hasFlag(os.Args[2:], "--json"))
	case "mark-good":
		err = cmdMarkGood()
	case "pack":
		err = cmdPack(os.Args[2:])
	case "verify-boot":
		// Internal: wendyos-update-verify.service. Not in the public
		// contract; best-effort, never fails the boot.
		err = cmdVerifyBoot()
	case "version", "--version":
		fmt.Println(version)
		return
	default:
		usage()
		os.Exit(1)
	}

	if err != nil {
		var notReady *notReadyError
		switch {
		// "nothing to commit" is the normal every-boot outcome of the
		// auto-commit service (exit 2) — log it at info, not as an error,
		// so it does not show up red/high-priority in the journal.
		case errors.Is(err, engine.ErrNothingToCommit):
			slog.Info(err.Error())
		// `check` has already printed a per-check report, so logging the
		// same sentence again is pure noise. The exit code carries the
		// verdict; --json carries it on stdout for machine callers.
		case errors.As(err, &notReady):
		default:
			slog.Error(err.Error())
		}
		os.Exit(exitCode(err))
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `wendyos-update `+version+`
usage:
  wendyos-update install <url|path> [--driver-gate]   install a .wendy artifact (no reboot)
  wendyos-update commit               finalize after reboot (exit 2 = nothing to commit)
  wendyos-update rollback             swap back an uncommitted update
  wendyos-update status [--json] [--verbose]
                                      per-slot state (rootfs/distro/kernel) + pending update
                                      (--verbose adds a raw slot/EFI-var snapshot)
  wendyos-update switch <other|a|b>   boot the other slot next, no update (reboot to apply)
  wendyos-update check [--json]       report whether this device could take an install
                                      now (exit 5 = not ready); changes nothing
  wendyos-update mark-good            reset slot health, clear pending state
  wendyos-update pack <flags>         build a .wendy artifact from a rootfs image (host-side)`)
}

// Contract exit codes (docs/cli-contract.md).
const (
	exitError           = 1 // generic error
	exitNothingToCommit = 2 // commit: nothing to commit (not an error)
	exitRejected        = 3 // artifact rejected (incompatible/bad/malformed)
	exitVerifyFailed    = 4 // platform or health verification failed at commit
	exitNotReady        = 5 // check: the device could not take an install right now
)

// notReadyError is the verdict from `check` when something would stop an
// install. It is a verdict, not a malfunction, so it carries its own exit code
// rather than sharing the generic one — a caller must be able to tell "the
// device is not ready" from "the tool broke".
//
// The message names what failed and why. A caller reading only stderr should
// not have to re-run with --json to find out which check tripped.
type notReadyError struct{ failed []connector.Check }

func (e *notReadyError) Error() string {
	parts := make([]string, 0, len(e.failed))
	for _, c := range e.failed {
		if c.Detail == "" {
			parts = append(parts, c.Name)
			continue
		}
		parts = append(parts, c.Name+": "+c.Detail)
	}
	if len(parts) == 1 {
		return parts[0]
	}

	return fmt.Sprintf("%d checks failed — %s", len(parts), strings.Join(parts, "; "))
}

// exitCode maps typed errors to contract exit codes (docs/cli-contract.md).
func exitCode(err error) int {
	if errors.Is(err, engine.ErrNothingToCommit) {
		return exitNothingToCommit
	}
	var nr *notReadyError
	if errors.As(err, &nr) {
		return exitNotReady
	}
	var rej *engine.RejectError
	if errors.As(err, &rej) {
		return exitRejected
	}
	var pv *engine.PlatformVerifyError
	if errors.As(err, &pv) {
		return exitVerifyFailed
	}
	var he *engine.HookError
	if errors.As(err, &he) {
		if he.Phase == engine.HookHealth {
			return exitVerifyFailed // a failed boot-health gate is a verification failure
		}
		return exitError // pre/post-install gate refused the update
	}
	return exitError
}

func loadConfig() Config {
	var cfg Config
	data, err := os.ReadFile(configPath)
	if err != nil {
		return cfg // absent config is fine: all defaults
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		slog.Warn("ignoring malformed config", "path", configPath, "err", err)
	}
	return cfg
}

func newEngine() (*engine.Engine, error) {
	cfg := loadConfig()
	conn, err := connector.Select(cfg.Connector)
	if err != nil {
		return nil, err
	}
	stateDir := cfg.StateDir
	if stateDir == "" {
		stateDir = engine.StateDir
	}
	return &engine.Engine{
		Conn:           conn,
		StateDir:       stateDir,
		DeviceTypePath: cfg.DeviceTypePath, // "" -> engine default
		HooksDir:       cfg.HooksDir,       // "" -> engine default (/etc/wendyos-update)
		HealthDir:      cfg.HealthDir,      // legacy health-phase override
		ToolVersion:    version,
		Progress:       emitProgress,
	}, nil
}

// emitProgress drives both progress channels: the contract's JSON lines
// on stdout (machine-readable ONLY — docs/cli-contract.md), and the
// human-facing bar/discrete lines on stderr via ui. The JSON is skipped
// when stdout is a terminal, where a human wants the bar, not JSON noise;
// machine callers pipe stdout, so they still receive it.
func emitProgress(phase string, percent int) {
	if !stdoutIsTTY {
		line, _ := json.Marshal(map[string]any{"phase": phase, "percent": percent})
		fmt.Println(string(line))
	}
	if ui != nil {
		ui.Progress(phase, percent)
	}
}

// beforeActivate returns the last check before an install touches the boot
// selection. Both forms refuse once ctx is cancelled.
func beforeActivate(ctx context.Context, gated bool) func(string) error {
	if !gated {
		return func(string) error { return ctx.Err() }
	}
	return func(dev string) error {
		return engine.CheckTarget(dev, func(root string) error {
			return requestApproval(ctx, root, os.Stdin, os.Stdout)
		})
	}
}

func cmdInstall(ctx context.Context, src string, gated bool) error {
	eng, err := newEngine()
	if err != nil {
		return err
	}

	eng.BeforeActivate = beforeActivate(ctx, gated)
	var reader io.Reader
	if strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://") {
		emitProgress("download", -1)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
		if err != nil {
			return fmt.Errorf("download: %w", err)
		}
		resp, err := installHTTPClient.Do(req)
		if err != nil {
			return fmt.Errorf("download: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("download: %s returned %s", src, resp.Status)
		}
		slog.Info("install: downloading", "url", src, "status", resp.Status, "content_length", resp.ContentLength)
		reader = resp.Body
	} else {
		f, err := os.Open(src)
		if err != nil {
			return err
		}
		defer f.Close()
		reader = f
	}

	res, err := eng.Install(&ctxReader{ctx: ctx, r: reader})
	if err != nil {
		return err
	}
	// Machine JSON on stdout (suppressed when a human is watching a TTY).
	if !stdoutIsTTY {
		line, _ := json.Marshal(map[string]any{
			"phase":             "done",
			"percent":           100,
			"artifact_name":     res.ArtifactName,
			"artifact_version":  res.ArtifactVersion,
			"target_slot":       res.TargetSlot.String(),
			"bootloader_update": res.BootloaderUpdate,
			"reboot_required":   true,
		})
		fmt.Println(string(line))
	}
	// Human-readable line on stderr carries the same useful fields.
	slog.Info("install complete — reboot to activate",
		"artifact", res.ArtifactName, "version", res.ArtifactVersion,
		"target_slot", res.TargetSlot.String(), "bootloader_update", res.BootloaderUpdate,
		"reboot_required", true)
	return nil
}

// hasFlag reports whether name appears in args (order-independent flag
// parsing for the simple flag-only verbs).
func hasFlag(args []string, name string) bool {
	for _, a := range args {
		if a == name {
			return true
		}
	}
	return false
}

// Capabilities describe the running engine even when the device is not ready.
type readinessReport struct {
	OK           bool              `json:"ok"`
	Checks       []connector.Check `json:"checks"`
	Capabilities map[string]bool   `json:"capabilities"`
}

func checkReport(ok bool, checks []connector.Check) readinessReport {
	return readinessReport{OK: ok, Checks: checks, Capabilities: map[string]bool{"driver_gate": true}}
}

// cmdCheck reports whether this device could take an install right now. It
// reads state and probes hardware; it changes nothing, so it is safe to run at
// any time, including while an update is pending.
func cmdCheck(asJSON bool) error {
	eng, err := newEngine()
	if err != nil {
		return err
	}
	checks := eng.Check()

	var failed []connector.Check
	for _, c := range checks {
		if !c.OK {
			failed = append(failed, c)
		}
	}

	if asJSON {
		out, _ := json.MarshalIndent(checkReport(len(failed) == 0, checks), "", "  ")
		fmt.Println(string(out))
	} else {
		w := os.Stderr
		fmt.Fprintf(w, "wendyos-update %s   ·   connector: %s\n\n", version, eng.Conn.Name())
		for _, c := range checks {
			mark := "ok  "
			if !c.OK {
				mark = "FAIL"
			}
			fmt.Fprintf(w, "  [%s] %s\n", mark, c.Name)
			if c.Detail != "" {
				fmt.Fprintf(w, "         %s\n", c.Detail)
			}
		}
		fmt.Fprintln(w)
	}

	if len(failed) > 0 {
		return &notReadyError{failed: failed}
	}
	return nil
}

func cmdStatus(asJSON, verbose bool) error {
	eng, err := newEngine()
	if err != nil {
		return err
	}
	info, err := eng.Status(verbose)
	if err != nil {
		return err
	}
	if asJSON {
		out, _ := json.MarshalIndent(info, "", "  ")
		fmt.Println(string(out))
		return nil
	}

	w := os.Stderr
	fmt.Fprintf(w, "wendyos-update %s   ·   connector: %s\n", version, info.Connector)

	fmt.Fprintln(w, "\nSystem")
	fmt.Fprintf(w, "  %-20s %s\n", "booted slot:", info.CurrentSlot)
	for _, kv := range info.System {
		fmt.Fprintf(w, "  %-20s %s\n", kv.Key+":", kv.Value)
	}

	fmt.Fprintln(w, "\nSlots")
	for _, s := range info.Slots {
		marker, label := "○ ", "inactive"
		if s.Booted {
			marker, label = "● ", "booted"
		}
		fmt.Fprintf(w, "  %s%s   %s\n", marker, s.Slot, label)
		if line := rootfsLine(s); line != "" {
			fmt.Fprintf(w, "        %-12s %s\n", "rootfs:", line)
		}
		fmt.Fprintf(w, "        %-12s %s\n", "distro:", orUnknown(s.Distro))
		if s.BuildID != "" {
			fmt.Fprintf(w, "        %-12s %s\n", "build:", s.BuildID)
		}
		fmt.Fprintf(w, "        %-12s %s\n", "kernel:", orUnknown(s.Kernel))
		if s.Retries != "" {
			fmt.Fprintf(w, "        %-12s %s\n", "retries:", s.Retries)
		}
		if s.Note != "" {
			fmt.Fprintf(w, "        %-12s %s\n", "note:", s.Note)
		}
	}

	fmt.Fprintln(w, "\nPending update")
	if info.Pending == nil {
		fmt.Fprintln(w, "  none")
	} else {
		p := info.Pending
		fmt.Fprintf(w, "  %-12s %s\n", "artifact:", p.ArtifactName)
		fmt.Fprintf(w, "  %-12s %s\n", "version:", p.ArtifactVersion)
		fmt.Fprintf(w, "  %-12s %s\n", "phase:", p.Phase)
		fmt.Fprintf(w, "  %-12s %s\n", "target:", connector.Slot(p.TargetSlot).String())
	}

	if u := info.Unapproved; u != nil {
		fmt.Fprintf(w, "\nUnapproved slot\n  slot %s holds %s: install refused or interrupted, switch is blocked\n",
			connector.Slot(u.Slot), u.ArtifactName)
	}

	if verbose && len(info.Diagnostics) > 0 {
		keys := make([]string, 0, len(info.Diagnostics))
		for k := range info.Diagnostics {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		fmt.Fprintln(w, "\nRaw diagnostics")
		for _, k := range keys {
			fmt.Fprintf(w, "  %-30s %s\n", k, info.Diagnostics[k])
		}
	}
	return nil
}

// rootfsLine renders a slot's device + health on one line, rauc-style
// (e.g. "/dev/nvme0n1p1, normal"); either part may be absent.
func rootfsLine(s engine.SlotState) string {
	parts := make([]string, 0, 2)
	if s.Partition != "" {
		parts = append(parts, s.Partition)
	}
	if s.RootfsHealth != "" {
		parts = append(parts, s.RootfsHealth)
	}
	return strings.Join(parts, ", ")
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

func cmdSwitch(arg string) error {
	eng, err := newEngine()
	if err != nil {
		return err
	}
	cur, err := eng.Conn.CurrentSlot()
	if err != nil {
		return err
	}
	var target connector.Slot
	switch strings.ToLower(arg) {
	case "other":
		target = cur.Other()
	case "a":
		target = connector.SlotA
	case "b":
		target = connector.SlotB
	default:
		return fmt.Errorf("switch: unknown target %q (use other|a|b)", arg)
	}
	if err := eng.Switch(target); err != nil {
		return err
	}
	if !stdoutIsTTY {
		line, _ := json.Marshal(map[string]any{
			"phase": "switch", "target_slot": target.String(), "reboot_required": true,
		})
		fmt.Println(string(line))
	}
	return nil
}

func cmdMarkGood() error {
	eng, err := newEngine()
	if err != nil {
		return err
	}
	return eng.MarkGood()
}

func cmdCommit() error {
	eng, err := newEngine()
	if err != nil {
		return err
	}
	if err := eng.Commit(); err != nil {
		return err
	}
	slog.Info("committed")
	return nil
}

func cmdRollback() error {
	eng, err := newEngine()
	if err != nil {
		return err
	}
	res, err := eng.Rollback()
	if err != nil {
		return err
	}
	// Machine JSON on stdout (suppressed when a human is watching a TTY);
	// the human-readable line is logged by the engine on stderr.
	if !stdoutIsTTY {
		line, _ := json.Marshal(map[string]any{
			"phase":           "rollback",
			"origin_slot":     res.OriginSlot.String(),
			"reboot_required": res.RebootRequired,
		})
		fmt.Println(string(line))
	}
	return nil
}

func cmdVerifyBoot() error {
	eng, err := newEngine()
	if err != nil {
		// Best-effort: a missing connector must not fail the boot.
		slog.Warn("verify-boot: skipped", "err", err)
		return nil
	}
	if err := eng.VerifyBoot(); err != nil {
		slog.Warn("verify-boot", "err", err)
	}
	return nil
}

// A closed pipe (including a parent crash) and every byte other than Y
// refuse the transition. The parent only replies after the store is durable.
func requestApproval(ctx context.Context, root string, in io.Reader, out io.Writer) error {
	if err := json.NewEncoder(out).Encode(map[string]string{"driver_gate": root}); err != nil {
		return err
	}
	approved := make(chan bool, 1)
	go func() {
		var reply [1]byte
		_, err := io.ReadFull(in, reply[:])
		approved <- err == nil && reply[0] == 'Y'
	}()
	// Cancellation must end the wait so the caller can unmount the slot.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case ok := <-approved:
		if !ok {
			return errors.New("driver check did not approve activation")
		}
	}
	return ctx.Err()
}
