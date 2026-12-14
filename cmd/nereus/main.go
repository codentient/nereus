// Command nereus is the open control plane for AI agent companies: one
// binary running companies of ADK agents with org chart, task tree, budgets,
// approvals, and an audit trail.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/codentient/nereus/internal/company"
	"github.com/codentient/nereus/internal/config"
	"github.com/codentient/nereus/internal/dotenv"
	"github.com/codentient/nereus/internal/events"
	"github.com/codentient/nereus/internal/jobs"
	"github.com/codentient/nereus/internal/orgchart"
	"github.com/codentient/nereus/internal/runner"
	"github.com/codentient/nereus/internal/runtime"
	"github.com/codentient/nereus/internal/server"
	"github.com/codentient/nereus/internal/store"
	"github.com/codentient/nereus/internal/tasks"
	"github.com/codentient/nereus/internal/web"
)

// version is the binary's release version, set at build time with
// -ldflags "-X main.version=<ver>".
var version = "dev"

const usage = `usage: nereus <command>

commands:
  serve    run the control plane (flags: nereus serve -h)
  version  print the version
  help     print this help
`

func main() {
	os.Exit(exitCode(os.Args[1:], os.Stdout, os.Stderr))
}

// exitCode runs the CLI and maps its error to a process exit code.
// flag.ErrHelp means usage was already printed; that is a clean exit.
func exitCode(args []string, stdout, stderr io.Writer) int {
	if err := run(args, stdout, stderr); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprintln(stderr, "nereus:", err)
			return 1
		}
	}
	return 0
}

// run dispatches CLI args. stdout and stderr are injectable for tests.
func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return errors.New("missing command")
	}
	switch args[0] {
	case "serve":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runServe(ctx, args[1:], stderr)
	case "version":
		_, _ = fmt.Fprintf(stdout, "nereus %s\n", version)
		return nil
	case "help", "-h", "--help":
		_, _ = fmt.Fprint(stdout, usage)
		return nil
	default:
		_, _ = fmt.Fprint(stderr, usage)
		return fmt.Errorf("unknown command %q", args[0])
	}
}

// runServe parses serve flags and runs the server until ctx is done.
func runServe(ctx context.Context, args []string, stderr io.Writer) error {
	cfg, err := config.Parse(args, stderr)
	if err != nil {
		return err
	}
	// Load env configuration before anything reads the environment: the
	// ADK SDK and the provider catalog both resolve credentials from the
	// process environment. Every load failure is fatal — serve must never
	// get past this point with the credentials the operator asked for
	// only partially applied.
	if err := loadEnvFile(cfg); err != nil {
		return err
	}
	// Startup is short, local work, and migrations commit atomically: a
	// shutdown signal landing mid-startup is handled by the immediate
	// graceful shutdown that follows, so the store opens on a detached
	// context rather than failing half-way.
	db, err := store.Open(context.WithoutCancel(ctx), cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	// The runtime glues the jobs engine to the runner, and the governance
	// UI records approval decisions through it. The engine is constructed
	// so the runtime can queue an approval's continuation; Start below
	// puts it to work draining wakes and continuations.
	eng := jobs.New(db)
	// The change bus is the live-update feed: the runtime announces
	// background run changes on it and the web layer streams it as SSE.
	bus := events.New()
	rt := runtime.New(db, eng, runner.NewADK(db), runtime.WithEvents(bus))
	// Start the engine before serving: the startup reaper clears runs a
	// crash left in flight, catch-up fires overdue heartbeats once, and
	// the workers drain the queue for as long as the server runs.
	if err := eng.Start(ctx, rt.HandleJob); err != nil {
		return err
	}
	app, err := web.New(web.Templates, db, company.NewService(db), orgchart.NewService(db), tasks.NewService(db), rt, runner.NewModelCatalog(), bus)
	if err != nil {
		return err
	}
	mux := server.NewMux()
	app.Mount(mux)
	slog.Info("starting nereus", "addr", cfg.Addr, "data_dir", cfg.DataDir)
	return server.Run(ctx, cfg.Addr, mux)
}

// loadEnvFile loads cfg.EnvFile, or the working-directory default when no
// path is given. A missing default file is a no-op; a missing explicit
// file, or malformed or unreadable content in either, is an error that
// stops startup. The log line carries the path and the applied-variable
// count, never names or values.
func loadEnvFile(cfg config.Config) error {
	path, optional := cfg.EnvFile, false
	if path == "" {
		path, optional = config.DefaultEnvFile, true
	}
	vars, err := dotenv.Load(path)
	if err != nil {
		// Only the default path tolerates a missing file, and the
		// tolerance rides on Load's own open: a separate stat would
		// race the open and could abort startup on a file deleted in
		// between.
		if optional && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	slog.Info("env file loaded", "path", path, "vars", vars)
	return nil
}
