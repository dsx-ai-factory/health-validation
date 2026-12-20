// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package app is the importable implementation of the health-validation
// CLI.
//
// The cmd/health-validation binary is a thin shim over [App.RunAndClose]; the
// same builder lets a downstream consumer build their own single binary that
// inherits all of go-health's behavior — config loading, the built-in NVIDIA
// check catalog, the host sensors, and the JSON verdict — while contributing
// their own checks and the per-GPU measurements those checks read:
//
//	func main() {
//		ecc, err := app.GPUAdapter[mygpu.ECCMeasurement]("ecc", map[string]string{
//			gpusignals.ECCDoubleBitVolatileTotal.ID(): "ecc_double_bit",
//		})
//		if err != nil {
//			log.Fatal(err)
//		}
//		a := app.New().WithStderrLogging().WithChecks(mychecks.All()...).WithCollectAdapters(ecc)
//		os.Exit(a.RunAndClose(os.Args[1:], os.Stdout, os.Stderr))
//	}
//
// The GPU, NVLink, node, CPU, Xid, RDMA link-flap, and rdma_topo measurements
// come from collect sensors (DCGM and NVML, the host's NVML GPU inventory,
// sysfs, the journal, and rdma_topo); [App.WithCollect] replaces a built-in
// source by claiming its signals. Custom checks register alongside the
// built-ins as a pure pass-through: their author-declared classification (Provenance, …) is
// honored verbatim. Registration fails only on the catalog's own validation
// or a duplicate ID.
package app

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/dsx-ai-factory/health-validation/catalog"
	"github.com/dsx-ai-factory/health-validation/catalog/dcgmhealth"
	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	xidsensor "github.com/dsx-ai-factory/health-validation/collect/sensors/xid"
	dcgmsource "github.com/dsx-ai-factory/health-validation/collect/source/dcgm"
	"github.com/dsx-ai-factory/health-validation/collect/source/journal"
	"github.com/dsx-ai-factory/health-validation/internal/version"
	"github.com/dsx-ai-factory/health-validation/toolkit"
	"github.com/dsx-ai-factory/health-validation/toolkit/internal/collectbridge"
	"github.com/dsx-ai-factory/health-validation/toolkit/internal/gpuinventory"
	"github.com/dsx-ai-factory/health-validation/toolkit/observations"
	"github.com/dsx-ai-factory/health-validation/toolkit/otelmetrics"
)

// Exit codes returned by Run. The split is verdict-vs-no-verdict: 0/1 report a
// verdict the caller can act on, 2 means one was never produced — so 2 is
// deliberately distinct from an UNKNOWN verdict (1). WARNING maps to 0 for now;
// making that configurable is deferred until there is a concrete need.
const (
	exitOK        = 0 // PASS, INFO, WARNING
	exitUnhealthy = 1 // CRITICAL, UNKNOWN
	exitError     = 2 // config/backend/collection/audit/output failure; no verdict
)

// exitCodeForVerdict applies the exit policy to a produced verdict; the
// no-verdict case (exitError) is the caller's to return.
func exitCodeForVerdict(nv health.NodeVerdict) int {
	switch nv.OverallSeverity {
	case health.Pass, health.Info, health.Warning:
		return exitOK
	default:
		// Critical, Unknown, and any severity added later: fail closed.
		return exitUnhealthy
	}
}

// hostBackend is the platform-split source of the built-in GPU data sources.
// On linux it is the collect GPU sensors (DCGM, plus NVML for compute processes
// and NVLink) and the collect NVML GPU inventory that architecture discovery
// and the node GPU count share; off linux it is a stub that errors at Measure,
// keeping the command buildable (and `version` runnable) while surfacing a
// clear runtime error if `run` is invoked there.
type hostBackend interface {
	gpuSensors() []collect.Sensor
	gpuInventory() *gpuinventory.Inventory
	// setDCGMHealthWatch sets DCGM health sampling for the next DCGM source.
	setDCGMHealthWatch(*dcgmsource.HealthWatchOptions)
	// releaseCycle runs after all agent collection calls finish.
	releaseCycle() error
	close() error
}

// embeddedDCGMHost is a host that can run DCGM inside this process when no
// hostengine answers. Only the linux backend can.
type embeddedDCGMHost interface {
	setDCGMEmbedded(allowed bool)
	releaseEmbeddedDCGM() error
	// dcgmSessionInfo reports the open DCGM session's mode and why embedded
	// DCGM was not started, if it was considered.
	dcgmSessionInfo() (mode, refusal string)
}

func (a *App) dcgmSessionInfo() (mode, refusal string) {
	if host, ok := a.host.(embeddedDCGMHost); ok {
		return host.dcgmSessionInfo()
	}
	return "", ""
}

// allowEmbeddedDCGM sets whether this command may start embedded DCGM and
// returns the release a one-shot command defers, so the engine stops when the
// command ends.
func (a *App) allowEmbeddedDCGM(allowed bool, stderr io.Writer) func() {
	host, ok := a.host.(embeddedDCGMHost)
	if !ok {
		return func() {}
	}
	host.setDCGMEmbedded(allowed)
	return func() {
		if err := host.releaseEmbeddedDCGM(); err != nil {
			fmt.Fprintf(stderr, "%s: stop embedded DCGM: %v\n", a.prog, err)
		}
	}
}

// App is the health-validation CLI, assembled with the builder methods and
// run with [App.Run].
type App struct {
	host        hostBackend
	hostname    func() (string, error)
	openJournal func() (io.WriteCloser, error)
	// prog is the program name used in usage and error-message prefixes. It
	// defaults to filepath.Base(os.Args[0]); see WithProgramName.
	prog            string
	nodeID          string
	customChecks    []health.CheckDefinition
	collectSources  []collectSource
	collectAdapters []CollectAdapter
	// stderrLogging, set via WithStderrLogging, asks Run to install a
	// stderr-backed slog default honoring --verbose.
	stderrLogging bool
	nodeIDSet     bool
	// noDCGMHealth drops the DCGM health domains from collection. collect
	// writes per-GPU health under the node target, which replay cannot read back.
	noDCGMHealth bool
}

// New returns an App wired to the production host backend (NVML and DCGM on
// linux). Construction is side-effect free — NVML and DCGM init is lazy — so
// building an App is safe on a host without a GPU/driver, and `version` runs
// there.
func New() *App {
	return &App{
		host:        newHostBackend(),
		hostname:    os.Hostname,
		openJournal: dialJournal,
	}
}

// WithChecks queues custom definitions. [App.Run] registers them when it builds
// the catalog for the run and collect subcommands. It preserves each definition's
// classification and applies config-driven threshold overrides. A registration
// error makes the command exit with code 2.
func (a *App) WithChecks(defs ...health.CheckDefinition) *App {
	a.customChecks = append(a.customChecks, defs...)
	return a
}

// WithStderrLogging installs a text slog handler writing to Run's stderr, at
// debug level under --verbose and info otherwise. It mutates the process-wide
// slog default; it is how the stock binary keeps its stderr logging. Without
// it, Run leaves the caller's logging untouched.
func (a *App) WithStderrLogging() *App {
	a.stderrLogging = true
	return a
}

// WithProgramName overrides the program name used in the usage banner and
// error prefixes. Defaults to filepath.Base(os.Args[0]).
func (a *App) WithProgramName(name string) *App {
	a.prog = name
	return a
}

// WithNodeID sets the identifier used when --node-id is omitted. If neither is
// supplied, run uses the system hostname.
func (a *App) WithNodeID(id string) *App {
	a.nodeID = id
	a.nodeIDSet = true
	return a
}

// Close shuts down the App's host backend, the built-in DCGM and NVML
// connections. Call it after the last one-shot [App.Run]. The serve command
// manages its own shutdown through the agent. Collect sensors passed to
// [App.WithCollect] are the caller's to manage and are not closed here.
func (a *App) Close() error { return a.host.close() }

// Run is the health-validation CLI entrypoint:
//
//	health-validation [--verbose] run [--node-id <id>] [--config <path>]
//	health-validation [--verbose] version [--short] [--output json]
//
// It parses the top-level flags, dispatches the subcommand, writes output to
// stdout and diagnostics to stderr, and returns the process exit code.
//
// For the run subcommand, an NVML timeout during GPU architecture discovery
// produces a CRITICAL architecture_discovery verdict with the generic drain
// sequence. The native call can outlive the timeout and hold NVML's
// process-wide gate. If a later run in the same process finds NVML busy during
// discovery, it produces an UNKNOWN architecture_discovery verdict with
// operational_state set to drain and retry_collection as the only remediation
// step. Both runs return exit code 1.
func (a *App) Run(args []string, stdout, stderr io.Writer) int {
	return a.run(args, stdout, stderr, false)
}

// RunAndClose runs the CLI and closes the host backend for one-shot commands.
// The serve command owns its backend shutdown.
func (a *App) RunAndClose(args []string, stdout, stderr io.Writer) int {
	return a.run(args, stdout, stderr, true)
}

func (a *App) run(args []string, stdout, stderr io.Writer, closeAfter bool) int {
	if a.prog == "" {
		a.prog = filepath.Base(os.Args[0])
	}
	defer func() {
		if closeAfter {
			if err := a.Close(); err != nil {
				fmt.Fprintf(stderr, "%s: close: %v\n", a.prog, err)
			}
		}
	}()

	fs := flag.NewFlagSet(a.prog, flag.ContinueOnError)
	fs.SetOutput(stderr)
	verbose := fs.Bool("verbose", false, "enable debug logging")
	fs.Usage = func() { printTopLevelHelp(fs, a.prog) }
	if err := fs.Parse(args); err != nil {
		return exitError
	}
	a.initLogger(*verbose, stderr)

	command := fs.Args()
	if len(command) == 0 {
		fs.Usage()
		return exitError
	}
	if command[0] == "serve" {
		closeAfter = false
	}
	return a.dispatch(command, stdout, stderr)
}

// initLogger installs a stderr-backed slog default only when the caller opted
// in via WithStderrLogging; otherwise the global default is left untouched.
func (a *App) initLogger(verbose bool, stderr io.Writer) {
	if !a.stderrLogging {
		return
	}
	level := slog.LevelInfo
	if verbose {
		level = slog.LevelDebug
	}
	handler := slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level})
	slog.SetDefault(slog.New(handler))
}

// dispatch routes the top-level subcommand.
func (a *App) dispatch(args []string, stdout, stderr io.Writer) int {
	for _, c := range commands {
		if c.name == args[0] {
			return c.run(a, args[1:], stdout, stderr)
		}
	}
	fmt.Fprintf(stderr, "%s: unknown command %q\n%s\n", a.prog, args[0], usage(a.prog))
	return exitError
}

// command is a top-level subcommand.
type command struct {
	run     func(a *App, args []string, stdout, stderr io.Writer) int
	name    string
	summary string
}

// commands lists the top-level subcommands in the order help shows them.
// dispatch, usage and the top-level help all read it, so they cannot drift.
var commands = []command{
	{
		name:    "run",
		summary: "evaluate the health checks once and print the node's verdict",
		run:     (*App).runCommand,
	},
	{
		name:    "collect",
		summary: "collect the signals of the checks listed in a config, without evaluating them",
		run:     (*App).collectCommand,
	},
	{
		name:    "serve",
		summary: "serve verdicts on request over a local gRPC and HTTP API (experimental)",
		run:     func(a *App, args []string, _, stderr io.Writer) int { return a.serveCommand(args, stderr) },
	},
	{
		name:    "version",
		summary: "print version and build information",
		run: func(a *App, args []string, stdout, stderr io.Writer) int {
			return versionCommand(args, stdout, stderr, a.prog)
		},
	},
}

// printTopLevelHelp writes the -help output of the global flag set: the
// subcommands, the global flags and how to get a subcommand's flags.
func printTopLevelHelp(fs *flag.FlagSet, prog string) {
	w := fs.Output()
	fmt.Fprintf(w, "%s\n\nCommands:\n", usage(prog))
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, c := range commands {
		fmt.Fprintf(tw, "  %s\t%s\n", c.name, c.summary)
	}
	tw.Flush()
	fmt.Fprintln(w, "\nGlobal flags (before the command):")
	fs.PrintDefaults()
	fmt.Fprintf(w, "\nRun '%s <command> -help' for the command's flags.\n", prog)
}

// runCommand parses `run` flags, builds the catalog (applying any config
// overrides and custom checks), and evaluates it against the built-in and
// caller-registered sensors.
func (a *App) runCommand(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(a.prog+" run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "",
		"path to a YAML config file that parameterizes and disables checks (optional)")
	nodeID := fs.String("node-id", a.nodeID,
		"identifier of the node under test (overrides the configured default or system hostname)")
	cadenceFlag := fs.String("cadence", "",
		"evaluate checks whose scheduling cadence covers this window (CONTINUOUS, PROLOG, MAINTENANCE)")
	includeActive := fs.Bool("include-active", false, "allow active hardware diagnostics for this run")
	executionContextFlag := fs.String("execution-context", health.TenantGuest.String(),
		"execution context used to select checks (OPERATOR_INFRA, TENANT_GUEST, OUT_OF_BAND)")
	registerXidTimeFlags(fs)
	fs.String("xid-cursor", "",
		"read Xid journal entries after this journal cursor, the xid_cursor of an earlier verdict, up to --xid-to (optional; replaces --xid-from)")
	if err := fs.Parse(args); err != nil {
		return exitError
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "%s: unexpected argument %q\n", a.prog, fs.Arg(0))
		return exitError
	}
	xidJournal, err := xidJournalFromFlags(fs)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", a.prog, err)
		return exitError
	}
	xidSource, xidClaim := a.claimedXidSource()
	if xidClaim < 0 {
		xidSource = xidJournal
	}
	xidSource, xidCursor, err := xidCursorFromFlags(fs, xidSource)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", a.prog, err)
		return exitError
	}

	request, err := a.evaluationFlags(fs, *nodeID, *cadenceFlag, *executionContextFlag)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", a.prog, err)
		return exitError
	}
	request.includeActive = *includeActive

	// Load the config before touching the hardware so a typo is reported as a
	// config error rather than surfacing after a full collection — and so the
	// metrics settings are in hand even on the discovery-failure path below,
	// which is exactly the outcome worth publishing.
	cfg, err := loadOptionalConfig(*configPath)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", a.prog, err)
		return exitError
	}

	defer a.allowEmbeddedDCGM(cfg.dcgmEmbeddedAllowed(), stderr)()
	request.audit = true
	request.xidJournal, request.xidCursor = xidJournal, xidCursor
	if xidClaim < 0 {
		request.xidJournal = xidSource
	} else if xidCursor != "" {
		request.xidClaim = &boundedXidClaim{index: xidClaim, sensor: xidSource}
	}
	verdict, err := a.evaluateOnce(context.Background(), cfg, request)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", a.prog, err)
		return exitError
	}
	code := writeVerdict(verdict, a.prog, request.NodeID, stdout, stderr)
	dcgmMode, _ := a.dcgmSessionInfo()
	publishMetrics(cfg.Metrics, verdict, request.NodeID, dcgmMode)
	return code
}

// sensors returns the collect-backed sensors, whose
// sources are measured once now under cycle.
func (a *App) sensors(cycle *collect.Cycle, required signalFilter, xidJournal collect.Sensor) ([]toolkit.Sensor, error) {
	return a.sensorsContext(context.Background(), cycle, required, xidJournal)
}

func (a *App) sensorsContext(ctx context.Context, cycle *collect.Cycle, required signalFilter, xidJournal collect.Sensor) ([]toolkit.Sensor, error) {
	builtinSources, builtinAdapters := a.builtinCollect(ctx, cycle)
	if xidJournal != nil {
		for i, source := range builtinSources {
			if source.ID() == xidsensor.ID {
				builtinSources[i] = xidJournal
			}
		}
	}
	return a.collectSensorsContext(ctx, cycle, builtinSources, builtinAdapters, required)
}

// publishMetrics pushes the verdict to the configured OTLP endpoint. It is a
// no-op when metrics are disabled, and every failure is logged and swallowed:
// a node's health must not read differently because a collector was down. It
// runs after the verdict has already been written to stdout, so a slow
// collector cannot delay the operator's primary output.
func publishMetrics(cfg MetricsConfig, verdict health.NodeVerdict, nodeID, dcgmMode string) {
	if !cfg.Enabled {
		return
	}
	timeout := cfg.Timeout()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	info := version.Get()
	publisher, err := otelmetrics.New(ctx, otelmetrics.Options{
		Headers:            cfg.Headers,
		ResourceAttributes: cfg.ResourceAttributes,
		Endpoint:           cfg.Endpoint,
		NodeID:             nodeID,
		ServiceVersion:     info.Version,
		CatalogVersion:     info.CatalogVersion,
		DCGMMode:           dcgmMode,
		Timeout:            timeout,
	})
	if err != nil {
		slog.Warn("metrics publishing skipped", "endpoint", redactEndpoint(cfg.Endpoint), "err", err)
		return
	}
	defer func() {
		if err := publisher.Shutdown(ctx); err != nil {
			slog.Debug("metrics publisher shutdown", "err", err)
		}
	}()

	if err := publisher.Publish(ctx, verdict); err != nil {
		slog.Warn("metrics publishing failed", "endpoint", redactEndpoint(cfg.Endpoint), "err", err)
		return
	}
	slog.Debug("metrics published", "endpoint", redactEndpoint(cfg.Endpoint))
}

// redactEndpoint reduces a metrics endpoint to scheme, host, and path for
// logging, which operators capture alongside the verdict. Userinfo and the
// whole query string go: providers pass tokens in both.
func redactEndpoint(endpoint string) string {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Host == "" {
		return "[unparseable]"
	}
	redacted := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}
	if u.User != nil {
		redacted.User = url.User("redacted")
	}
	return redacted.String()
}

func (a *App) evaluationFlags(fs *flag.FlagSet, nodeID, cadenceName, contextName string) (evaluationRequest, error) {
	nodeIDSet, cadenceSet := a.nodeIDSet, false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "node-id" {
			nodeIDSet = true
		}
		if f.Name == "cadence" {
			cadenceSet = true
		}
	})
	resolvedNodeID, err := a.resolveNodeID(nodeID, nodeIDSet)
	if err != nil {
		return evaluationRequest{}, err
	}
	request := evaluationRequest{NodeID: resolvedNodeID}
	if cadenceSet {
		cadence, cadenceErr := health.SchedulingCadenceFromName(strings.ToUpper(strings.TrimSpace(cadenceName)))
		if cadenceErr != nil {
			return request, fmt.Errorf("--cadence: %w", cadenceErr)
		}
		request.Cadence = &cadence
	}
	request.ExecutionContext, err = health.ExecutionContextFromName(strings.ToUpper(strings.TrimSpace(contextName)))
	if err != nil {
		return request, fmt.Errorf("--execution-context: %w", err)
	}
	return request, nil
}

func (a *App) resolveNodeID(value string, supplied bool) (string, error) {
	nodeID := strings.TrimSpace(value)
	if supplied {
		if nodeID == "" {
			return "", fmt.Errorf("--node-id must not be empty")
		}
		return nodeID, nil
	}

	hostname, err := a.hostname()
	if err != nil {
		return "", fmt.Errorf("get hostname: %w; pass --node-id to override", err)
	}
	hostname = strings.TrimSpace(hostname)
	if hostname == "" {
		return "", fmt.Errorf("get hostname: empty value; pass --node-id to override")
	}
	return hostname, nil
}

// usage returns the one-line usage banner for the given program name.
func usage(prog string) string {
	names := make([]string, len(commands))
	for i, c := range commands {
		names[i] = c.name
	}
	return "usage: " + prog + " [global flags] <" + strings.Join(names, "|") + "> [flags]"
}

func registerXidTimeFlags(fs *flag.FlagSet) {
	fs.Var(new(xidFromFlag), "xid-from", "read Xid entries strictly after this Unix time in seconds, with up to 6 decimal places; repeat PCI_ADDRESS=SECONDS for per-GPU bounds")
	fs.Var(new(xidToFlag), "xid-to", "read Xid journal entries at or before this Unix time in seconds, with up to 6 decimal places (positive; optional)")
}

// parseUnixSeconds reads Unix seconds with up to six decimal places, the
// journal's microsecond precision. A finer fraction is an error, not rounded.
func parseUnixSeconds(value string) (time.Time, error) {
	whole, fraction, hasFraction := strings.Cut(value, ".")
	seconds, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return time.Time{}, err
	}
	const limit = math.MaxInt64/int64(time.Second/time.Microsecond) - 1
	if seconds > limit || seconds < -limit {
		return time.Time{}, fmt.Errorf("%q is out of range", value)
	}
	micros := seconds * int64(time.Second/time.Microsecond)
	if hasFraction {
		if fraction == "" || len(fraction) > 6 || strings.Trim(fraction, "0123456789") != "" {
			return time.Time{}, fmt.Errorf("%q must have at most six decimal places (microseconds)", value)
		}
		part, _ := strconv.ParseInt(fraction+strings.Repeat("0", 6-len(fraction)), 10, 64)
		if strings.HasPrefix(whole, "-") {
			part = -part
		}
		micros += part
	}
	return time.UnixMicro(micros), nil
}

type xidToFlag struct {
	to *time.Time
}

func (f *xidToFlag) String() string { return "" }

func (f *xidToFlag) Set(value string) error {
	to, err := parseUnixSeconds(value)
	if err != nil {
		return fmt.Errorf("--xid-to requires Unix seconds: %w", err)
	}
	f.to = &to
	return nil
}

type xidFromFlag struct {
	from    *time.Time
	gpuFrom map[string]time.Time
}

func (f *xidFromFlag) String() string { return "" }

func (f *xidFromFlag) Set(value string) error {
	address, raw, perGPU := strings.Cut(value, "=")
	if !perGPU {
		raw = value
	}
	timestamp, err := parseUnixSeconds(raw)
	if err != nil {
		return fmt.Errorf("--xid-from requires Unix seconds or PCI_ADDRESS=SECONDS: %w", err)
	}
	if !perGPU {
		if f.from != nil {
			return fmt.Errorf("--xid-from: node-wide bound supplied more than once")
		}
		f.from = &timestamp
		return nil
	}
	if address == "" {
		return fmt.Errorf("--xid-from requires a GPU PCI address before '='")
	}
	if f.gpuFrom == nil {
		f.gpuFrom = make(map[string]time.Time)
	}
	if _, exists := f.gpuFrom[address]; exists {
		return fmt.Errorf("--xid-from: duplicate GPU PCI address %q", address)
	}
	f.gpuFrom[address] = timestamp
	return nil
}

func xidJournalFromFlags(fs *flag.FlagSet) (collect.Sensor, error) {
	from := fs.Lookup("xid-from").Value.(*xidFromFlag)
	to := fs.Lookup("xid-to").Value.(*xidToFlag)
	sensor, err := xidsensor.NewWithTimeRanges(nil, from.from, to.to, from.gpuFrom)
	if err != nil {
		return nil, fmt.Errorf("invalid --xid-from/--xid-to bounds: %w", err)
	}
	return sensor, nil
}

// xidCursorFromFlags scopes sensor to --xid-cursor when it is set, keeping
// --xid-to as the end.
func xidCursorFromFlags(fs *flag.FlagSet, sensor collect.Sensor) (collect.Sensor, string, error) {
	var cursor string
	set := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "xid-cursor" {
			cursor, set = f.Value.String(), true
		}
	})
	if !set {
		return sensor, "", nil
	}
	if from := fs.Lookup("xid-from").Value.(*xidFromFlag); from.from != nil || len(from.gpuFrom) > 0 {
		return nil, "", fmt.Errorf("--xid-cursor replaces --xid-from; pass only one")
	}
	if err := journal.ValidateCursor(cursor); err != nil {
		return nil, "", fmt.Errorf("invalid --xid-cursor: %w", err)
	}
	withCursor, ok := sensor.(cursorXidSource)
	if !ok || isNilCollectInput(sensor) {
		return nil, "", fmt.Errorf("the configured Xid source does not support --xid-cursor")
	}
	scoped, err := withCursor.WithCursor(cursor, fs.Lookup("xid-to").Value.(*xidToFlag).to)
	if err != nil {
		return nil, "", fmt.Errorf("invalid --xid-cursor/--xid-to: %w", err)
	}
	if isNilCollectInput(scoped) {
		return nil, "", fmt.Errorf("the configured Xid source returned no sensor for --xid-cursor")
	}
	return scoped, cursor, nil
}

// collectCommand runs only the sensors selected by checks listed in config.
func (a *App) collectCommand(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(a.prog+" collect", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "path to a YAML config listing checks to collect")
	nodeID := fs.String("node-id", a.nodeID,
		"identifier of the node under test, the target of host-wide observations (overrides the configured default or system hostname)")
	registerXidTimeFlags(fs)
	if err := fs.Parse(args); err != nil {
		return exitError
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "%s: unexpected argument %q\n", a.prog, fs.Arg(0))
		return exitError
	}
	xidJournal, err := xidJournalFromFlags(fs)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", a.prog, err)
		return exitError
	}
	nodeIDSet := a.nodeIDSet
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "node-id" {
			nodeIDSet = true
		}
	})
	resolvedNodeID, err := a.resolveNodeID(*nodeID, nodeIDSet)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", a.prog, err)
		return exitError
	}
	cfg, err := loadOptionalConfig(strings.TrimSpace(*configPath))
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", a.prog, err)
		return exitError
	}
	defer a.allowEmbeddedDCGM(cfg.dcgmEmbeddedAllowed(), stderr)()
	cat, timeout, err := buildCatalog(cfg, a.customChecks, "", health.DriverVersion{}, health.TenantGuest)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", a.prog, err)
		return exitError
	}
	selection, err := selectForCollection(cat, cfg)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", a.prog, err)
		return exitError
	}
	if len(selection.dcgmHealth) > 0 {
		fmt.Fprintf(stderr, "%s: collect does not read DCGM health, so it leaves out %s; use run or serve to evaluate them\n",
			a.prog, strings.Join(selection.dcgmHealth, ", "))
	}
	if len(selection.active) > 0 {
		fmt.Fprintf(stderr, "%s: %s\n", a.prog, selection.activeNotice())
	}
	cycle, err := newCycle(timeout)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", a.prog, err)
		return exitError
	}
	collection := *a
	collection.noDCGMHealth = true
	allSensors, err := collection.sensors(cycle, selection, xidJournal)
	if err != nil {
		fmt.Fprintf(stderr, "%s: register collect sensors: %v\n", a.prog, err)
		return exitError
	}
	sensors, err := collectionSensors(allSensors, selection.categories)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", a.prog, err)
		return exitError
	}
	batch, err := selection.collectionOutput(uuid.NewString(), resolvedNodeID, toolkit.CollectMeasurementsWithTimeout(timeout, sensors...))
	if err != nil {
		fmt.Fprintf(stderr, "%s: prepare observation batch: %v\n", a.prog, err)
		return exitError
	}
	encoded, err := protojson.MarshalOptions{Multiline: true, Indent: "  "}.Marshal(batch)
	if err != nil {
		fmt.Fprintf(stderr, "%s: encode observation batch: %v\n", a.prog, err)
		return exitError
	}
	if _, err := fmt.Fprintln(stdout, string(encoded)); err != nil {
		fmt.Fprintf(stderr, "%s: write observation batch: %v\n", a.prog, err)
		return exitError
	}
	return exitOK
}

type rawCollection struct {
	categories map[health.Category]bool
	activeOnly map[string]bool // Qualified catalog field names as written to the replay batch.
	active     []string
	dcgmHealth []string
}

func (s rawCollection) activeNotice() string {
	return "collect omits active checks: " + strings.Join(s.active, ", ") + "; use run --include-active"
}

func (s rawCollection) keeps(category health.Category, fields []string) bool {
	if !s.categories[category] {
		return false
	}
	// A raw batch preserves unclassified fields and fields shared with passive checks for replay.
	return len(fields) == 0 || slices.ContainsFunc(fields, func(field string) bool {
		return !s.activeOnly[category.String()+"."+field]
	})
}

func selectForCollection(cat *catalog.Catalog, cfg *Config) (rawCollection, error) {
	disabled := make(map[string]bool, len(cfg.DisabledChecks))
	for _, id := range cfg.DisabledChecks {
		disabled[strings.TrimSpace(id)] = true
	}
	selection := rawCollection{categories: make(map[health.Category]bool), activeOnly: make(map[string]bool)}
	var notEnabled []string
	checks := cat.List(catalog.Filter{})
	for _, check := range checks {
		if check.ExecutionClass == health.Active {
			for _, field := range check.RequiredSignals {
				selection.activeOnly[check.Category.String()+"."+field] = true
			}
		}
	}
	for _, check := range checks {
		if check.ExecutionClass == health.Passive {
			for _, field := range check.RequiredSignals {
				delete(selection.activeOnly, check.Category.String()+"."+field)
			}
		}
		if _, named := cfg.Checks[check.ID]; (len(cfg.Checks) != 0 && !named) || disabled[check.ID] {
			continue
		}
		switch {
		case check.ExecutionClass == health.Active:
			selection.active = append(selection.active, check.ID)
		case cfg.experimentalOff(check):
			notEnabled = append(notEnabled, check.ID)
		case dcgmhealth.IsCheck(check.ID):
			selection.dcgmHealth = append(selection.dcgmHealth, check.ID)
		default:
			selection.categories[check.Category] = true
		}
	}
	if len(selection.categories) == 0 {
		// Name the cause: the selection is not empty, its checks are off or
		// belong to run and serve.
		var causes []string
		if len(notEnabled) > 0 {
			causes = append(causes, fmt.Sprintf("experimental checks not enabled: %s; enable them under experimental in the config",
				strings.Join(notEnabled, ", ")))
		}
		if len(selection.dcgmHealth) > 0 {
			causes = append(causes, fmt.Sprintf("collect does not read DCGM health: %s; use run or serve", strings.Join(selection.dcgmHealth, ", ")))
		}
		if len(selection.active) > 0 {
			causes = append(causes, selection.activeNotice())
		}
		if len(causes) > 0 {
			return selection, fmt.Errorf("config selects no checks to collect (%s)", strings.Join(causes, "; "))
		}
		return selection, fmt.Errorf("config selects no checks to collect")
	}
	return selection, nil
}

func collectionSensors(sensors []toolkit.Sensor, categories map[health.Category]bool) ([]toolkit.Sensor, error) {
	selected := make([]toolkit.Sensor, 0, len(categories))
	covered := make(map[health.Category]bool)
	for _, sensor := range sensors {
		// Collect adapters declare their category; their names are arbitrary.
		bridged, ok := sensor.(*collectbridge.Sensor)
		if ok && categories[bridged.Category()] {
			selected = append(selected, sensor)
			covered[bridged.Category()] = true
		}
	}
	for category := range categories {
		if !covered[category] {
			return nil, fmt.Errorf("no sensor available for %s checks", category)
		}
	}
	return selected, nil
}

// collectionOutput builds the ObservationBatch the collect command emits,
// attributing each sensor's observations to "toolkit.<sensor>", or to the
// source of a provisional or source-level entity key. Host-wide measurements
// target nodeID.
func (s rawCollection) collectionOutput(collectionID, nodeID string, groups []toolkit.SensorMeasurements) (*observation.ObservationBatch, error) {
	batch := &observation.ObservationBatch{CollectionId: collectionID}
	for _, group := range groups {
		exported, err := observations.FromMeasurements(group.Sensor, nodeID, group.CollectedAt, group.Measurements...)
		if err != nil {
			return nil, fmt.Errorf("%s sensor: %w", group.Sensor, err)
		}
		// A mixed adapter can export a zero value or a missing-input error for an unrequested field.
		for _, o := range exported {
			if !s.activeOnly[o.GetSignalId()] {
				batch.Observations = append(batch.Observations, o)
			}
		}
	}
	return batch, observation.ValidateBatch(batch)
}

// loadOptionalConfig loads the config at path, or returns the zero config when
// path is empty. It never returns nil, so callers can read cfg.Metrics without
// a nil check on the no-config-file path.
func loadOptionalConfig(path string) (*Config, error) {
	if path == "" {
		return &Config{}, nil
	}
	return LoadConfig(path)
}

// buildCatalog returns a catalog pre-loaded with all built-in checks plus
// any custom checks, and the per-sensor collection timeout to apply. cfg's
// check parameters and disabled_checks are validated against the full check
// set (built-ins + custom) and applied as threshold overrides and disables —
// so a config may target a custom check too — and its
// collection_timeout_seconds (if set) is the timeout; otherwise the toolkit
// default is used. A nil cfg means no config file: built-ins only, default
// timeout. arch and driverVersion are what discovery found about the node.
func buildCatalog(cfg *Config, customChecks []health.CheckDefinition, arch string, driverVersion health.DriverVersion, executionContext health.ExecutionContext) (*catalog.Catalog, time.Duration, error) {
	// register adds the caller-supplied checks to a freshly built catalog.
	// Classification is passed through untouched; registration fails only on
	// the catalog's own validation or a duplicate ID.
	register := func(c *catalog.Catalog) error {
		for _, cd := range customChecks {
			if err := c.Register(cd); err != nil {
				return fmt.Errorf("registering custom check: %w", err)
			}
		}
		return nil
	}

	// An empty architecture is reserved for backends that cannot detect one.
	// NVML reports "unknown" for unrecognized devices so scoped checks still skip.
	// Evaluate requires a non-empty architecture; the CLI fails discovery before
	// it would construct a catalog with none.
	opts := []catalog.Option{catalog.WithExecutionContext(executionContext), catalog.WithDriverVersion(driverVersion)}
	if arch != "" {
		opts = append(opts, catalog.WithArchitecture(arch))
	}

	if cfg == nil {
		c := catalog.New(opts...)
		if err := register(c); err != nil {
			return nil, 0, err
		}
		return c, collectionTimeout(cfg), nil
	}

	// Validate the config against a catalog that already includes the custom
	// checks, so an override naming a custom check resolves. Then build the
	// real catalog with the resolved overrides and re-register.
	validation := catalog.New(opts...)
	if err := register(validation); err != nil {
		return nil, 0, err
	}
	overrides, err := cfg.Overrides(validation)
	if err != nil {
		return nil, 0, err
	}

	// Validate that the checks ids we are disabling actually exist. Then
	// add an option to the final build to remove them
	disabledCheckIDs, err := cfg.DisabledCheckIDs(validation)
	if err != nil {
		return nil, 0, err
	}
	opts = append(opts, catalog.WithDisabledChecks(disabledCheckIDs...))

	// Experimental checks stay off unless the config opts in, validated the
	// same way so a typo'd ID is an error rather than a check that never runs.
	experimentalIDs, err := cfg.ExperimentalCheckIDs(validation)
	if err != nil {
		return nil, 0, err
	}
	opts = append(opts, catalog.WithExperimentalChecks(experimentalIDs...))
	if cfg.Experimental.Enabled {
		opts = append(opts, catalog.WithAllExperimentalChecks())
	}

	final := catalog.New(append([]catalog.Option{catalog.WithOverrides(overrides)}, opts...)...)
	if err = register(final); err != nil {
		return nil, 0, err
	}
	return final, collectionTimeout(cfg), nil
}

// collectionTimeout is the per-sensor timeout cfg sets, or the toolkit
// default without a config. runCommand needs it before the catalog exists.
func collectionTimeout(cfg *Config) time.Duration {
	if cfg == nil {
		return toolkit.DefaultSensorTimeout
	}
	return cfg.CollectionTimeout()
}

// writeVerdict prints a node verdict as indented JSON and returns the process
// exit code derived from the verdict severity via [exitCodeForVerdict]; a
// missing node ID, marshal failure, or write failure returns [exitError]
// instead. The precise severity lives in the JSON — the exit code is the
// coarse signal.
func writeVerdict(verdict health.NodeVerdict, prog, nodeID string, stdout, stderr io.Writer) int {
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		fmt.Fprintf(stderr, "%s: node ID is required\n", prog)
		return exitError
	}
	verdict.NodeID = nodeID

	b, err := json.MarshalIndent(verdict, "", "  ")
	if err != nil {
		fmt.Fprintf(stderr, "%s: marshal verdict: %v\n", prog, err)
		return exitError
	}
	b = append(b, '\n')
	if _, err := stdout.Write(b); err != nil {
		fmt.Fprintf(stderr, "%s: write verdict: %v\n", prog, err)
		return exitError
	}

	// The precise severity lives in the JSON; the exit code is the coarse signal.
	return exitCodeForVerdict(verdict)
}

// warnUnknownArchitecture logs a warning naming the GPU models when discovery
// resolves to gpuinventory.ArchitectureUnknown. Every architecture-scoped check
// then skips and the verdict can still read healthy, so the log is the only
// immediate hint that the node was barely checked. The warning goes to logger,
// which callers pass explicitly so tests never touch the process-wide default.
func warnUnknownArchitecture(logger *slog.Logger, arch string, snapshot *observation.GPUInventorySnapshot) {
	if arch != gpuinventory.ArchitectureUnknown {
		return
	}
	var models []string
	for _, entry := range snapshot.GetInventory().GetEntries() {
		model := entry.GetGpu().GetModel()
		if model == "" || slices.Contains(models, model) {
			continue
		}
		models = append(models, model)
	}
	logger.Warn("GPU architecture is unknown; architecture-scoped checks will be skipped", "models", models)
}

// discoveryFailureVerdict builds a Critical node verdict for a run that could
// not determine the GPU architecture — the node's GPUs are unenumerable or
// unreadable. Draining for this explicit reason is safer than the alternatives
// the CLI would otherwise fall into: continuing with an empty architecture
// disables filtering and evaluates every check against the wrong thresholds,
// and letting architecture-scoped checks skip would aggregate an all-GPUs-lost
// node to PASS. A busy source is a collection failure, not evidence of a
// fault: another call in this process holds it, so the verdict is Unknown and
// the action is to retry the collection.
func discoveryFailureVerdict(cause error, busy bool) health.NodeVerdict {
	severity, action := health.Critical, health.GenericDrain()
	if busy {
		severity, action = health.Unknown, health.Drain(health.RemediationActionRetryCollection)
	}
	cv := health.CheckVerdict{
		Timestamp:         time.Now(),
		CheckID:           "architecture_discovery",
		Category:          health.Node,
		ConditionScope:    health.NodeScope,
		Severity:          severity,
		Messages:          []string{fmt.Sprintf("could not determine GPU architecture: %v", cause)},
		RecommendedAction: action,
		MaturityLevel:     health.Stable,
		NVIDIAEndorsed:    true,
	}
	return health.AggregateNodeVerdict([]health.CheckVerdict{cv})
}
