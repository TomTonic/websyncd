// Package main is the entry point for the websyncd daemon.
//
// websyncd is configured through environment variables (see README). The
// only command-line flag is --version, which prints build information and
// exits.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"

	"github.com/TomTonic/websyncd/internal/app"
	"github.com/TomTonic/websyncd/internal/version"
)

func main() {
	flags := flag.NewFlagSet("websyncd", flag.ExitOnError)
	showVersion := flags.Bool("version", false, "print version information and exit")
	_ = flags.Parse(os.Args[1:])
	if *showVersion {
		fmt.Println(version.Get())
		return
	}

	cfg, err := app.LoadConfigFromEnv()
	if err != nil {
		log.Printf("configuration error: %v", err)
		os.Exit(1)
	}

	if err := app.Run(context.Background(), &cfg, log.Default()); err != nil {
		log.Printf("websyncd stopped with error: %v", err)
		os.Exit(1)
	}
}
