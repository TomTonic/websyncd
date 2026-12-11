// Package main is the entry point for the websyncd daemon.
//
// websyncd is configured through environment variables (see README).
// Command-line usage:
//
//	websyncd                       run the daemon
//	websyncd --version             print version information and exit
//	websyncd healthcheck [probe]   query the running daemon's probe endpoint
//	                               (healthz, the default, or readyz) at
//	                               HEARTBEAT_ADDR; exit 0 if healthy or if
//	                               HEARTBEAT_ADDR is empty (nothing to check)
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"os"

	"github.com/TomTonic/websyncd/internal/app"
	"github.com/TomTonic/websyncd/internal/healthcheck"
	"github.com/TomTonic/websyncd/internal/version"
)

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

// run executes websyncd with the given arguments (without the program name)
// and returns the process exit code. getenv, stdout and stderr are injected
// so the entry point can be tested without a real process.
func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("websyncd", flag.ContinueOnError)
	flags.SetOutput(stderr)
	showVersion := flags.Bool("version", false, "print version information and exit")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *showVersion {
		_, _ = fmt.Fprintln(stdout, version.Get())
		return 0
	}
	if rest := flags.Args(); len(rest) > 0 {
		if rest[0] == "healthcheck" {
			return runHealthcheck(ctx, rest[1:], getenv, stdout, stderr)
		}
		_, _ = fmt.Fprintf(stderr, "unknown command %q\n", rest[0])
		return 2
	}
	return runDaemon(ctx, stderr)
}

// runDaemon loads the configuration from the environment and runs the
// daemon until it is stopped.
func runDaemon(ctx context.Context, stderr io.Writer) int {
	logger := log.New(stderr, "", log.LstdFlags)
	cfg, err := app.LoadConfigFromEnv()
	if err != nil {
		logger.Printf("configuration error: %v", err)
		return 1
	}
	if err := app.Run(ctx, &cfg, logger); err != nil {
		logger.Printf("websyncd stopped with error: %v", err)
		return 1
	}
	return 0
}

// runHealthcheck implements "websyncd healthcheck [healthz|readyz]".
func runHealthcheck(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	probe := "healthz"
	if len(args) > 1 {
		_, _ = fmt.Fprintln(stderr, "usage: websyncd healthcheck [healthz|readyz]")
		return 2
	}
	if len(args) == 1 {
		probe = args[0]
	}
	addr := getenv("HEARTBEAT_ADDR")
	if addr == "" {
		// Probes were disabled on purpose; a container health check must not
		// mark such a container unhealthy.
		_, _ = fmt.Fprintln(stderr, "healthcheck: skipped, HEARTBEAT_ADDR is empty so the daemon has no probe endpoint")
		return 0
	}
	url, err := healthcheck.ProbeURL(addr, probe)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "healthcheck: %v\n", err)
		return 2
	}
	ctx, cancel := context.WithTimeout(ctx, healthcheck.DefaultTimeout)
	defer cancel()
	if err := healthcheck.Check(ctx, nil, url, stdout); err != nil {
		_, _ = fmt.Fprintf(stderr, "healthcheck: %v\n", err)
		return 1
	}
	return 0
}
