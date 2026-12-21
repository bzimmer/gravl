package main

//go:generate go run main.go manual -o ../../docs/commands.md ../../docs/commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"time"

	"github.com/bzimmer/activity"
	"github.com/bzimmer/manual"
	"github.com/fatih/color"
	"github.com/hashicorp/go-metrics"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/spf13/afero"
	"github.com/urfave/cli/v2"
	"golang.org/x/oauth2"

	"github.com/bzimmer/gravl"
	"github.com/bzimmer/gravl/activity/cyclinganalytics"
	"github.com/bzimmer/gravl/activity/garmin"
	"github.com/bzimmer/gravl/activity/hammerhead"
	"github.com/bzimmer/gravl/activity/qp"
	"github.com/bzimmer/gravl/activity/rwgps"
	"github.com/bzimmer/gravl/activity/strava"
	"github.com/bzimmer/gravl/activity/zwift"
	"github.com/bzimmer/gravl/eval/antonmedv"
	"github.com/bzimmer/gravl/version"
)

func initSignal(cancel context.CancelFunc) cli.BeforeFunc {
	return func(c *cli.Context) error {
		go func() {
			sigc := make(chan os.Signal, 1)
			signal.Notify(sigc, os.Interrupt)
			defer signal.Stop(sigc)
			select {
			case <-sigc:
				log.Info().Msg("canceling...")
				cancel()
			case <-c.Done():
			}
		}()
		return nil
	}
}

func initQP(c *cli.Context) error {
	// strava
	gravl.Runtime(c).Exporters[strava.Provider] = func(c *cli.Context) (activity.Exporter, error) {
		if err := strava.Before(c); err != nil {
			return nil, err
		}
		return gravl.Runtime(c).Strava.Exporter(), nil
	}
	gravl.Runtime(c).Uploaders[strava.Provider] = func(c *cli.Context) (activity.Uploader, error) {
		if err := strava.Before(c); err != nil {
			return nil, err
		}
		return gravl.Runtime(c).Strava.Uploader(), nil
	}
	// cyclinganalytics
	gravl.Runtime(c).Uploaders[cyclinganalytics.Provider] = func(c *cli.Context) (activity.Uploader, error) {
		if err := cyclinganalytics.Before(c); err != nil {
			return nil, err
		}
		return gravl.Runtime(c).CyclingAnalytics.Uploader(), nil
	}
	// zwift
	gravl.Runtime(c).Exporters[zwift.Provider] = func(c *cli.Context) (activity.Exporter, error) {
		if err := zwift.Before(c); err != nil {
			return nil, err
		}
		return gravl.Runtime(c).Zwift.Exporter(), nil
	}
	// hammerhead
	gravl.Runtime(c).Exporters[hammerhead.Provider] = func(c *cli.Context) (activity.Exporter, error) {
		if err := hammerhead.Before(c); err != nil {
			return nil, err
		}
		return gravl.Runtime(c).Hammerhead.Exporter(), nil
	}
	// garmin
	gravl.Runtime(c).Exporters[garmin.Provider] = func(c *cli.Context) (activity.Exporter, error) {
		if err := garmin.Before(c); err != nil {
			return nil, err
		}
		return gravl.Runtime(c).Garmin.Exporter(), nil
	}
	return nil
}

type encoder struct {
	pool *sync.Pool
}

func (enc encoder) Encode(v any) error {
	if enc.pool == nil {
		return nil
	}
	x, ok := enc.pool.Get().(*json.Encoder)
	if !ok {
		return errors.New("did not receive encoder from pool")
	}
	err := x.Encode(v)
	if err == nil {
		enc.pool.Put(x)
	}
	return err
}

func initRuntime(c *cli.Context) error {
	var pool = &sync.Pool{New: func() any { return json.NewEncoder(c.App.Writer) }}

	cfg := metrics.DefaultConfig(c.App.Name)
	cfg.EnableRuntimeMetrics = false
	cfg.TimerGranularity = time.Second
	sink := metrics.NewInmemSink(time.Hour*24, time.Hour*24)
	metric, err := metrics.New(cfg, sink)
	if err != nil {
		return err
	}

	c.App.Metadata[gravl.RuntimeKey] = &gravl.Rt{
		Start:     time.Now(),
		Encoder:   &encoder{pool: pool},
		Filterer:  antonmedv.Filterer,
		Evaluator: antonmedv.Evaluator,
		Sink:      sink,
		Metrics:   metric,
		Fs:        afero.NewOsFs(),
		Uploaders: make(map[string]gravl.UploaderFunc),
		Exporters: make(map[string]gravl.ExporterFunc),
		Endpoints: make(map[string]oauth2.Endpoint),
	}
	return nil
}

func initLogging(c *cli.Context) error {
	monochrome := c.Bool("monochrome")
	level, err := zerolog.ParseLevel(c.String("verbosity"))
	if err != nil {
		return err
	}
	color.NoColor = monochrome
	zerolog.SetGlobalLevel(level)
	zerolog.DurationFieldUnit = time.Millisecond
	zerolog.DurationFieldInteger = false
	log.Logger = log.Output(
		zerolog.ConsoleWriter{
			Out:        c.App.ErrWriter,
			NoColor:    monochrome,
			TimeFormat: time.RFC3339,
		},
	)
	return nil
}

func flags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:    "verbosity",
			Aliases: []string{"v"},
			Value:   "warn",
			Usage:   "Log level (trace, debug, info, warn, error, fatal, panic)",
		},
		&cli.BoolFlag{
			Name:    "monochrome",
			Aliases: []string{"m"},
			Value:   false,
			Usage:   "Use monochrome logging, color enabled by default",
		},
		&cli.BoolFlag{
			Name:     "json",
			Aliases:  []string{"j"},
			Usage:    "Emit all results as JSON and print to stdout",
			Value:    false,
			Required: false,
		},
		&cli.BoolFlag{
			Name:  "http-tracing",
			Value: false,
			Usage: "Log all http calls (warning: no effort is made to mask log ids, keys, and other sensitive information)",
		},
		&cli.DurationFlag{
			Name:    "timeout",
			Aliases: []string{"t"},
			Value:   time.Second * 10,
			Usage:   "Timeout duration (eg, 1ms, 2s, 5m, 3h)",
		},
	}
}

// uploadAlias builds a provider-scoped upload command delegating to the
// shared cp upload implementation with --to preset (hidden).
func uploadAlias(provider string) *cli.Command {
	fl := append([]cli.Flag{
		&cli.StringFlag{
			Name:   "to",
			Value:  provider,
			Hidden: true,
		},
	}, qp.UploadFlags()...)
	return &cli.Command{
		Name:        "upload",
		Usage:       "Upload files to " + provider,
		Description: "Upload one or more activity files (FIT, GPX, TCX) to " + provider + " (alias of `gravl cp upload --to " + provider + "`)",
		ArgsUsage:   "{FILE | DIRECTORY} (...)",
		Flags:       fl,
		Action:      qp.Upload,
	}
}

func commands() []*cli.Command {
	ca := cyclinganalytics.Command()
	ca.Subcommands = append(ca.Subcommands, uploadAlias(cyclinganalytics.Provider))
	st := strava.Command()
	st.Subcommands = append(st.Subcommands, uploadAlias(strava.Provider))
	return []*cli.Command{
		ca,
		garmin.Command(),
		hammerhead.Command(),
		manual.Manual(),
		manual.EnvVars(),
		qp.Command(),
		rwgps.Command(),
		st,
		version.Command(),
		zwift.Command(),
	}
}

// exitTempFail is EX_TEMPFAIL from BSD's sysexits.h: a temporary failure the
// caller should retry, distinct from an ordinary hard failure (exit code 1).
const exitTempFail = 75

// httpFault is satisfied by an error carrying the HTTP status code that produced
// it, such as a provider's Fault type from github.com/bzimmer/activity.
type httpFault interface {
	HTTPStatusCode() int
}

// exitCode maps err to a process exit code, using exitTempFail when err is (or wraps)
// an httpFault for an HTTP 429 so callers can distinguish "retry later" from a hard failure.
func exitCode(err error) int {
	var f httpFault
	if errors.As(err, &f) && f.HTTPStatusCode() == http.StatusTooManyRequests {
		return exitTempFail
	}
	return 1
}

// newApp builds the gravl application; cancel is called on an interrupt.
func newApp(cancel context.CancelFunc) *cli.App {
	return &cli.App{
		Name:        "gravl",
		HelpName:    "gravl",
		Usage:       "command line access to activity platforms",
		Description: "command line access to activity platforms",
		Flags:       flags(),
		Commands:    commands(),
		Before:      gravl.Befores(initSignal(cancel), initLogging, initRuntime, initQP),
		After: func(c *cli.Context) error {
			// a failed Before (eg, an invalid --verbosity) leaves no runtime, and
			// urfave/cli runs After anyway; let the Before error surface instead
			rt, ok := c.App.Metadata[gravl.RuntimeKey].(*gravl.Rt)
			if !ok {
				return nil
			}
			rt.Metrics.AddSample([]string{"runtime"}, float32(time.Since(rt.Start).Seconds()))
			return gravl.Stats(c)
		},
	}
}

func main() {
	ctx := context.Background()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	app := newApp(cancel)
	var err error
	defer func() {
		if r := recover(); r != nil {
			switch v := r.(type) {
			case error:
				err = v
			default:
				err = fmt.Errorf("%v", v)
			}
			log.Error().Err(err).Msg("panic")
			os.Exit(1)
		}
		if err != nil {
			log.Error().Err(err).Msg(app.Name)
			os.Exit(exitCode(err))
		}
		os.Exit(0)
	}()
	err = app.RunContext(ctx, os.Args)
}
