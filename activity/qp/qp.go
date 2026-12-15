package qp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"time"

	api "github.com/bzimmer/activity"
	"github.com/hashicorp/go-metrics"
	"github.com/rs/zerolog/log"
	"github.com/urfave/cli/v2"
	"golang.org/x/sync/errgroup"

	"github.com/bzimmer/gravl"
	"github.com/bzimmer/gravl/activity"
	"github.com/bzimmer/gravl/activity/cyclinganalytics"
	"github.com/bzimmer/gravl/activity/rwgps"
	"github.com/bzimmer/gravl/activity/strava"
	"github.com/bzimmer/gravl/activity/zwift"
)

func poller(c *cli.Context, upd api.Uploader) api.Poller {
	return api.NewPoller(upd,
		api.WithInterval(c.Duration("interval")),
		api.WithIterations(c.Int("iterations")))
}

func exporter(c *cli.Context, name string) (api.Exporter, error) {
	if f, ok := gravl.Runtime(c).Exporters[name]; ok {
		return f(c)
	}
	return nil, errors.New("unknown exporter")
}

func uploader(c *cli.Context, name string) (api.Uploader, error) {
	if f, ok := gravl.Runtime(c).Uploaders[name]; ok {
		return f(c)
	}
	return nil, errors.New("unknown uploader")
}

func providers(c *cli.Context) error {
	type available struct {
		Exporters []string `json:"exporters"`
		Uploaders []string `json:"uploaders"`
	}
	res := &available{
		Exporters: []string{},
		Uploaders: []string{},
	}
	for key := range gravl.Runtime(c).Exporters {
		res.Exporters = append(res.Exporters, key)
	}
	for key := range gravl.Runtime(c).Uploaders {
		res.Uploaders = append(res.Uploaders, key)
	}
	met := gravl.Runtime(c).Metrics
	met.IncrCounter([]string{c.Command.Name, "exporters"}, float32(len(res.Exporters)))
	met.IncrCounter([]string{c.Command.Name, "uploaders"}, float32(len(res.Uploaders)))
	log.Info().Strs("exporters", res.Exporters).Strs("uploaders", res.Uploaders).Msg(c.Command.Name)
	return gravl.Runtime(c).Encoder.Encode(res)
}

func providersCommand() *cli.Command {
	return &cli.Command{
		Name:        "providers",
		Usage:       "Return active exporters and uploaders",
		Description: "Return the set of active exporters and uploaders",
		Action:      providers,
	}
}

type xfer struct {
	metrics  *metrics.Metrics
	uploader api.Uploader
	poller   api.Poller
	encoder  gravl.Encoder
	provider string
	receipts string
}

func (x *xfer) upload(ctx context.Context, export *api.File) (api.Upload, error) {
	u, err := x.uploader.Upload(ctx, export)
	if err != nil {
		return nil, err
	}
	x.metrics.IncrCounter([]string{metricUpload, metricFile, metricSuccess}, 1)
	return u, nil
}

func (x *xfer) poll(ctx context.Context, uploadID api.UploadID) error {
	_, err := x.pollUpload(ctx, uploadID)
	return err
}

// pollUpload polls to completion, encoding each iteration, and returns the
// last upload status observed (nil if the poller yielded nothing).
func (x *xfer) pollUpload(ctx context.Context, uploadID api.UploadID) (api.Upload, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var last api.Upload
	i := 0
	for res := range x.poller.Poll(ctx, uploadID) {
		if res.Err != nil {
			return last, res.Err
		}
		x.metrics.IncrCounter([]string{metricUpload, "poll"}, 1)
		log.Info().Int("iteration", i).Int64("id", int64(res.Upload.Identifier())).Msg("poll")
		if err := x.encoder.Encode(res.Upload); err != nil {
			return last, err
		}
		last = res.Upload
		i++
	}
	return last, nil
}

type receipt struct {
	File       string    `json:"file"`
	Provider   string    `json:"provider"`
	UploadID   int64     `json:"upload_id"`
	ActivityID int64     `json:"activity_id,omitempty"`
	Timestamp  time.Time `json:"timestamp"`
}

// activityIDOf extracts activity_id from an upload's JSON representation
// (provider upload types do not share a common accessor).
func activityIDOf(u api.Upload) int64 {
	if u == nil {
		return 0
	}
	b, err := json.Marshal(u)
	if err != nil {
		return 0
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return 0
	}
	switch v := m["activity_id"].(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	}
	return 0
}

// writeReceipt appends one JSON-lines receipt for a completed upload.
// Receipt failures are logged, never fatal: the upload itself succeeded.
func (x *xfer) writeReceipt(file string, u, last api.Upload) {
	if x.receipts == "" || u == nil {
		return
	}
	r := receipt{
		File:       file,
		Provider:   x.provider,
		UploadID:   int64(u.Identifier()),
		ActivityID: activityIDOf(last),
		Timestamp:  time.Now().UTC(),
	}
	b, err := json.Marshal(r)
	if err != nil {
		log.Warn().Err(err).Str("file", file).Msg("receipt")
		return
	}
	fp, err := os.OpenFile(x.receipts, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		log.Warn().Err(err).Str("file", file).Msg("receipt")
		return
	}
	defer fp.Close()
	if _, err = fp.Write(append(b, '\n')); err != nil {
		log.Warn().Err(err).Str("file", file).Msg("receipt")
	}
}

type pendingUpload struct {
	path string
	up   api.Upload
}

// uploadOne uploads a single walked file, polling immediately unless
// batch mode defers polling (recorded in pend).
func (x *xfer) uploadOne(c *cli.Context, res *walkResult, batch bool, pend *[]pendingUpload) error {
	ctx, cancel := context.WithTimeout(c.Context, c.Duration("timeout"))
	defer cancel()
	fp, err := gravl.Runtime(c).Fs.Open(res.path)
	if err != nil {
		return err
	}
	defer fp.Close()
	file := &api.File{
		Name:     filepath.Base(res.path),
		Filename: res.path,
		Reader:   fp,
		Format:   api.ToFormat(filepath.Ext(res.path)),
	}
	u, err := x.upload(ctx, file)
	if err != nil {
		return err
	}
	if !c.Bool("poll") {
		if err = x.encoder.Encode(u); err != nil {
			return err
		}
		x.writeReceipt(res.path, u, u)
		return nil
	}
	if batch {
		// Defer polling until every file is uploaded; emit the
		// upload response now (same contract as the non-poll path).
		*pend = append(*pend, pendingUpload{path: res.path, up: u})
		return x.encoder.Encode(u)
	}
	last, perr := x.pollUpload(ctx, u.Identifier())
	if perr != nil {
		return perr
	}
	x.writeReceipt(res.path, u, last)
	return nil
}

// drain polls batch-pending uploads in upload order, recording receipts.
// It returns the first poll error encountered (polling continues).
func (x *xfer) drain(c *cli.Context, pend []pendingUpload) error {
	var first error
	for _, p := range pend {
		ctx, cancel := context.WithTimeout(c.Context, c.Duration("timeout"))
		last, perr := x.pollUpload(ctx, p.up.Identifier())
		cancel()
		if perr != nil {
			if first == nil {
				first = perr
			}
			continue
		}
		x.writeReceipt(p.path, p.up, last)
	}
	return first
}

// Upload uploads files to the provider named by --to (see UploadFlags).
// Provider commands (e.g. `gravl strava upload`) reuse it with --to preset.
func Upload(c *cli.Context) error {
	if c.Bool("batch-poll") && !c.Bool("poll") {
		return errors.New("--batch-poll requires --poll")
	}
	upd, err := uploader(c, c.String("to"))
	if err != nil {
		return err
	}
	x := xfer{
		poller:   poller(c, upd),
		metrics:  gravl.Runtime(c).Metrics,
		encoder:  gravl.Runtime(c).Encoder,
		uploader: upd,
		provider: c.String("to"),
		receipts: c.String("receipts"),
	}
	var pend []pendingUpload
	var walkErr error
	args := c.Args()
	for i := 0; i < args.Len() && walkErr == nil; i++ {
		wctx, wcancel := context.WithCancel(c.Context)
		for res := range walk(wctx, c, args.Get(i)) {
			if res.err != nil {
				walkErr = res.err
				break
			}
			log.Info().Str("file", res.path).Msg("uploading")
			if uerr := x.uploadOne(c, res, c.Bool("batch-poll"), &pend); uerr != nil {
				walkErr = uerr
				break
			}
		}
		wcancel()
	}
	if derr := x.drain(c, pend); walkErr == nil {
		walkErr = derr
	}
	return walkErr
}

// UploadFlags returns the flags shared by `cp upload` and the provider
// upload aliases; callers add their own --to flag.
func UploadFlags() []cli.Flag {
	return append(flags(cfg{poll: true}),
		&cli.BoolFlag{
			Name:  "batch-poll",
			Usage: "Upload all files first, then poll each upload to completion (requires --poll)",
		},
		&cli.StringFlag{
			Name:  "receipts",
			Usage: "Append a JSON-lines receipt (file, provider, upload_id, activity_id) per completed upload to this path",
		})
}

func uploadCommand() *cli.Command {
	return &cli.Command{
		Name:        metricUpload,
		Usage:       "Upload files to an activity platform",
		Description: "Upload one or more activity files (FIT, GPX, TCX) to the specified platform",
		ArgsUsage:   "{FILE | DIRECTORY} (...)",
		Flags: append([]cli.Flag{
			&cli.StringFlag{
				Name:  "to",
				Usage: "Sink data provider",
			},
		}, UploadFlags()...),
		Action: Upload,
	}
}

func status(c *cli.Context) error {
	args := c.Args()
	upd, err := uploader(c, c.String("to"))
	if err != nil {
		return err
	}
	x := xfer{
		poller:  poller(c, upd),
		encoder: gravl.Runtime(c).Encoder,
		metrics: gravl.Runtime(c).Metrics,
	}
	for i := 0; i < args.Len(); i++ {
		err = func() error {
			ctx, cancel := context.WithTimeout(c.Context, c.Duration("timeout"))
			defer cancel()
			var uploadID int64
			uploadID, err = strconv.ParseInt(args.Get(i), 0, 64)
			if err != nil {
				return err
			}
			return x.poll(ctx, api.UploadID(uploadID))
		}()
		if err != nil {
			return err
		}
	}
	return nil
}

func statusCommand() *cli.Command {
	return &cli.Command{
		Name:        "status",
		Usage:       "Check the status of the upload",
		ArgsUsage:   "UPLOAD_ID (...)",
		Flags:       flags(cfg{to: true, poll: true}),
		Description: "Check the status of an upload",
		Action:      status,
	}
}

func list(c *cli.Context) error {
	for i := 0; i < c.NArg(); i++ {
		for path := range walk(c.Context, c, c.Args().Get(i), formatWalkFunc) {
			if path.err != nil {
				return path.err
			}
			log.Info().Str("file", path.path).Msg(c.Command.Name)
		}
	}
	return nil
}

func listCommand() *cli.Command {
	return &cli.Command{
		Name:        "list",
		Usage:       "List files suitable for uploading",
		ArgsUsage:   "{FILE | DIRECTORY} (...)",
		Description: "List the files suitable for uploading",
		Action:      list,
	}
}

func export(c *cli.Context) error {
	expr, err := exporter(c, c.String("from"))
	if err != nil {
		return err
	}
	met := gravl.Runtime(c).Metrics
	for i := 0; i < c.NArg(); i++ {
		var exp *api.Export
		var activityID int64
		activityID, err = strconv.ParseInt(c.Args().Get(i), 10, 64)
		if err != nil {
			return err
		}
		exp, err = expr.Export(c.Context, activityID)
		if err != nil {
			return err
		}
		met.IncrCounter([]string{"export", "success"}, 1)
		if err = write(c, exp); err != nil {
			return err
		}
	}
	return nil
}

func exportCommand() *cli.Command {
	return &cli.Command{
		Name:        "export",
		Usage:       "Export an activity from the source",
		Flags:       flags(cfg{from: true, io: true}),
		Description: "Export an activity from the source",
		Action:      export,
	}
}

func qp(c *cli.Context) error {
	expr, err := exporter(c, c.String("from"))
	if err != nil {
		return err
	}

	upd, err := uploader(c, c.String("to"))
	if err != nil {
		return err
	}

	x := xfer{
		poller:   poller(c, upd),
		uploader: upd,
		encoder:  gravl.Runtime(c).Encoder,
		metrics:  gravl.Runtime(c).Metrics,
	}
	dur := c.Duration("timeout")
	grp, ctx := errgroup.WithContext(c.Context)
	for i := 0; i < c.NArg(); i++ {
		var activityID int64
		activityID, err = strconv.ParseInt(c.Args().Get(i), 10, 64)
		if err != nil {
			return err
		}
		grp.Go(func() error {
			tctx, cancel := context.WithTimeout(ctx, dur)
			defer cancel()
			exp, err := expr.Export(tctx, activityID) //nolint:govet // goroutine-local err intentionally shadows outer scope
			if err != nil {
				return err
			}
			log.Info().Int64("id", activityID).Str("exp", exp.Name).Msg("export")
			u, err := x.upload(tctx, exp.File)
			if err != nil {
				return err
			}
			return x.poll(tctx, u.Identifier())
		})
	}
	return grp.Wait()
}

func copyCommand() *cli.Command {
	return &cli.Command{
		Name:        "copy",
		Usage:       "Copy an activity from a source to a destination",
		ArgsUsage:   "--from <exporter> --to <uploader> id [id, ...]",
		Flags:       flags(cfg{from: true, to: true, poll: true, io: true}),
		Description: "Copy an activity from a source to a destination",
		Action:      qp,
	}
}

type cfg struct {
	from bool
	to   bool
	poll bool
	io   bool
}

func flags(c cfg) []cli.Flag {
	x := activity.RateLimitFlags()
	if c.from {
		x = append(x,
			&cli.StringFlag{
				Name:  "from",
				Usage: "Source data provider"})
	}
	if c.to {
		x = append(x,
			&cli.StringFlag{
				Name:  "to",
				Usage: "Sink data provider"})
	}
	if c.io {
		x = append(x,
			[]cli.Flag{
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
					Usage: `The filename to use for writing the contents of the export,
if not specified the contents are streamed to stdout`,
				},
			}...,
		)
	}
	if c.poll {
		x = append(x,
			[]cli.Flag{
				&cli.BoolFlag{
					Name:  "poll",
					Value: false,
					Usage: "Continually check the status of the request until it is completed",
				},
				&cli.DurationFlag{
					Name:  "interval",
					Value: time.Second * 2,
					Usage: "The amount of time to wait between polling for an updated status",
				},
				&cli.IntFlag{
					Name:    "iterations",
					Aliases: []string{"N"},
					Value:   5,
					Usage:   "The max number of polling iterations to perform",
				},
			}...)
	}
	return x
}

/*
gravl cp list (files, directories)...
gravl cp upload --to <uploader> (files, directories)...

gravl cp export --from <exporter> (ids)...
gravl cp copy --from <exporter> --to <uploader> (ids)...

gravl cp status --from <exporter> (ids)...
*/

// providerFlags aggregates every provider's auth flags (all env-backed and
// parseable here), but hides them from help: `gravl cp --help` should be
// about transferring, not credentials. They remain visible on each
// provider's own command help and via `gravl envvars`.
func providerFlags() []cli.Flag {
	var x []cli.Flag
	for _, q := range [][]cli.Flag{
		cyclinganalytics.AuthFlags(),
		rwgps.AuthFlags(),
		strava.AuthFlags(),
		zwift.AuthFlags(),
	} {
		for _, f := range q {
			switch f := f.(type) {
			case *cli.StringFlag:
				f.Hidden = true
			case *cli.BoolFlag:
				f.Hidden = true
			case *cli.IntFlag:
				f.Hidden = true
			case *cli.DurationFlag:
				f.Hidden = true
			}
			x = append(x, f)
		}
	}
	return x
}

func Command() *cli.Command {
	return &cli.Command{
		Name:        "cp",
		Aliases:     []string{"qp"},
		Category:    "activity",
		Usage:       "Manage the flow of activity between different platforms",
		Description: "Copy and synchronize activities between different activity platforms (cp, meant to sound like Unix cp; qp is a backwards-compatible alias)",
		Flags:       providerFlags(),
		Subcommands: []*cli.Command{
			copyCommand(),
			exportCommand(),
			listCommand(),
			statusCommand(),
			uploadCommand(),
			providersCommand(),
		},
	}
}
