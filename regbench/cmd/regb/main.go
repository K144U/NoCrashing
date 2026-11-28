// Command regb is the single RegBench binary. Every component of the testbed
// (registration portal W0-W5, presigned object storage service, database
// initializer, open-loop deadline surge generator + payment gateway + oracle,
// capacity calibrator, and internal HTTP fetcher) is a subcommand.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"

	"github.com/k144u/nocrashing/regbench/internal/dataset"
)

type command struct {
	run   func(args []string) error
	brief string
}

var commands = map[string]command{
	"portal":    {runPortal, "serve examination registration portal (designs w0-w5)"},
	"objstore":  {runObjStore, "serve presigned-URL direct document storage (designs w1-w5)"},
	"initdb":    {runInitDB, "initialize PostgreSQL schema, exam cities, and clean upload dir"},
	"surge":     {runSurge, "run an open-loop registration deadline surge + payment gateway + oracle"},
	"calibrate": {runCalibrate, "find a design's 1x saturation capacity with step load"},
	"fetch":     {runFetch, "GET a URL and print the body (for health checks and /stats)"},
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: regb <command> [flags]\n\ncommands:")
	names := make([]string, 0, len(commands))
	for n := range commands {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(os.Stderr, "  %-12s %s\n", n, commands[n].brief)
	}
	fmt.Fprintln(os.Stderr, "\nEvery flag can also be set with an environment variable REGB_<FLAG>, e.g. REGB_DSN.")
}

func parseFlags(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	var err error
	fs.VisitAll(func(f *flag.Flag) {
		if set[f.Name] || err != nil {
			return
		}
		env := "REGB_" + strings.ToUpper(strings.ReplaceAll(f.Name, "-", "_"))
		if v, ok := os.LookupEnv(env); ok && v != "" {
			if e := fs.Set(f.Name, v); e != nil {
				err = fmt.Errorf("%s: %w", env, e)
			}
		}
	})
	return err
}

func datasetFlags(fs *flag.FlagSet) *dataset.Config {
	d := dataset.DefaultConfig()
	cfg := &d
	fs.Uint64Var(&cfg.Seed, "seed", d.Seed, "dataset seed")
	fs.IntVar(&cfg.Candidates, "candidates", d.Candidates, "number of synthetic candidates")
	fs.IntVar(&cfg.NumCities, "cities", d.NumCities, "number of examination cities")
	fs.IntVar(&cfg.TotalSeats, "seats", d.TotalSeats, "total examination seats across all cities")
	fs.Float64Var(&cfg.ZipfAlpha, "zipf-alpha", d.ZipfAlpha, "exam-city preference Zipf skew (0 = uniform)")
	fs.IntVar(&cfg.DocBytes, "doc-bytes", d.DocBytes, "uploaded document size in bytes")
	return cfg
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	c, ok := commands[os.Args[1]]
	if !ok {
		usage()
		os.Exit(2)
	}
	if err := c.run(os.Args[2:]); err != nil {
		fmt.Fprintf(os.Stderr, "regb %s: %v\n", os.Args[1], err)
		os.Exit(1)
	}
}
