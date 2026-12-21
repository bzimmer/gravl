package garmin

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	api "github.com/bzimmer/activity"
	"github.com/bzimmer/activity/garmin"
	"github.com/rs/zerolog/log"
	"github.com/urfave/cli/v2"
	"golang.org/x/time/rate"

	"github.com/bzimmer/gravl"
	"github.com/bzimmer/gravl/activity"
)

const (
	Provider       = "garmin"
	metricActivity = "activity"
)

var (
	before    sync.Once //nolint:gochecknoglobals // once
	errBefore error     //nolint:gochecknoglobals // paired with before
)

func activities(c *cli.Context) error {
	client := gravl.Runtime(c).Garmin
	var start time.Time
	if c.IsSet("start-date") {
		var err error
		start, err = time.Parse(time.DateOnly, c.String("start-date"))
		if err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(c.Context, c.Duration("timeout"))
	defer cancel()
	acts, err := client.Activities.Activities(ctx, api.Pagination{Total: c.Int("count")}, start)
	if err != nil {
		return err
	}
	enc := gravl.Runtime(c).Encoder
	met := gravl.Runtime(c).Metrics
	met.IncrCounter([]string{Provider, c.Command.Name}, 1)
	for i, act := range acts {
		met.IncrCounter([]string{Provider, metricActivity}, 1)
		log.Info().
			Time("date", act.StartTimeGMT.Time).
			Int64("id", act.ActivityID).
			Str("name", act.ActivityName).
			Msg(c.Command.Name)
		if err = enc.Encode([]any{i, act}); err != nil {
			return err
		}
	}
	return nil
}

func activitiesCommand() *cli.Command {
	return &cli.Command{
		Name:        "activities",
		Aliases:     []string{"A"},
		Usage:       "Query activities for the authenticated athlete",
		Description: "Query Garmin's Personal API for a list of activities, most recent first",
		Flags: []cli.Flag{
			&cli.IntFlag{
				Name:    "count",
				Aliases: []string{"N"},
				Value:   0,
				Usage:   "The number of activities to query from Garmin",
			},
			&cli.StringFlag{
				Name:  "start-date",
				Usage: "Return activities started on or after this date (YYYY-MM-DD)",
			},
		},
		Action: activities,
	}
}

// writeFile writes f to disk. dir controls the destination:
//   - empty string: single-ID mode — stream to stdout unless --output or --overwrite is set
//   - non-empty string: multi-ID mode — write to filepath.Join(dir, f.Filename)
func writeFile(c *cli.Context, f *api.File, dir string) error {
	if f == nil || f.Reader == nil {
		return nil
	}
	if dir == "" && !c.IsSet("overwrite") && !c.IsSet("output") {
		_, err := io.Copy(c.App.Writer, f)
		return err
	}
	filename := f.Filename
	if dir != "" {
		filename = filepath.Join(dir, f.Filename)
	} else if c.IsSet("output") {
		filename = c.String("output")
	}
	fs := gravl.Runtime(c).Fs
	if _, err := fs.Stat(filename); err == nil && !c.Bool("overwrite") {
		log.Error().Str("filename", filename).Msg("file exists and -o flag not specified")
		return os.ErrExist
	}
	if err := fs.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		return err
	}
	fp, err := fs.Create(filename)
	if err != nil {
		return err
	}
	defer fp.Close()
	_, err = io.Copy(fp, f)
	if err != nil {
		return err
	}
	return gravl.Runtime(c).Encoder.Encode(f)
}

func fileCommand() *cli.Command {
	return &cli.Command{
		Name:    "file",
		Aliases: []string{"f"},
		Usage:   "Download the original file of an activity from Garmin",
		Description: "Download the original upload (normally FIT) of a Garmin activity by its ID. " +
			"With a single ACTIVITY_ID and no --output, streams to stdout. " +
			"With a single ACTIVITY_ID and --output FILE, writes to FILE. " +
			"With multiple ACTIVITY_IDs, writes each to its own file; --output sets the destination directory.",
		ArgsUsage: "ACTIVITY_ID (...)",
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:    "overwrite",
				Aliases: []string{"o"},
				Value:   false,
				Usage:   "Overwrite the file if it exists; fail otherwise",
			},
			&cli.StringFlag{
				Name:    "output",
				Aliases: []string{"O"},
				Value:   "",
				Usage:   "For a single ID: the filename to write; for multiple IDs: the directory to write files into",
			},
		},
		Action: func(c *cli.Context) error {
			client := gravl.Runtime(c).Garmin
			args := c.Args()
			multiple := args.Len() > 1
			dir := ""
			if multiple {
				dir = "."
				if c.IsSet("output") {
					dir = c.String("output")
				}
			}
			for i := 0; i < args.Len(); i++ {
				err := func() error {
					id, err := strconv.ParseInt(args.Get(i), 10, 64)
					if err != nil {
						return err
					}
					ctx, cancel := context.WithTimeout(c.Context, c.Duration("timeout"))
					defer cancel()
					f, err := client.Activities.File(ctx, id)
					if err != nil {
						return err
					}
					defer f.Close()
					log.Info().Int64("id", id).Str("filename", f.Filename).Msg(c.Command.Name)
					gravl.Runtime(c).Metrics.IncrCounter([]string{Provider, c.Command.Name}, 1)
					return writeFile(c, f, dir)
				}()
				if err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func Before(c *cli.Context) error {
	before.Do(func() {
		var client *garmin.Client
		client, errBefore = garmin.NewClient(
			garmin.WithAPIKey(c.String("garmin-api-key")),
			garmin.WithHTTPTracing(c.Bool("http-tracing")),
			garmin.WithRateLimiter(rate.NewLimiter(
				rate.Every(c.Duration("rate-limit")), c.Int("rate-burst"))))
		if errBefore != nil {
			return
		}
		gravl.Runtime(c).Garmin = client
		gravl.Runtime(c).Metrics.IncrCounter([]string{Provider, "client", "created"}, 1)
		log.Info().Msg("created garmin client")
	})
	return errBefore
}

func Command() *cli.Command {
	return &cli.Command{
		Name:        Provider,
		Category:    metricActivity,
		Usage:       "Query Garmin for activities",
		Description: "Operations supported by Garmin's Personal API",
		Flags:       append(AuthFlags(), activity.RateLimitFlags()...),
		Before:      Before,
		Subcommands: []*cli.Command{
			activitiesCommand(),
			fileCommand(),
		},
	}
}

func AuthFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:    "garmin-api-key",
			Usage:   "Garmin Personal API key (Garmin Connect, Settings, Personal API)",
			EnvVars: []string{"GARMIN_PERSONAL_API_KEY"},
		},
	}
}
