package strava

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"

	api "github.com/bzimmer/activity"
	"github.com/bzimmer/activity/strava"
	"github.com/rs/zerolog/log"
	"github.com/urfave/cli/v2"
	"golang.org/x/sync/errgroup"
	"golang.org/x/time/rate"

	"github.com/bzimmer/gravl"
	"github.com/bzimmer/gravl/activity"
	"github.com/bzimmer/gravl/eval"
)

const (
	Provider          = "strava"
	metricActivity    = "activity"
	activityArgsUsage = "ACTIVITY_ID (...) | -"
)

var (
	before    sync.Once //nolint:gochecknoglobals // once
	errBefore error     //nolint:gochecknoglobals // paired with before
)

type entityFunc func(context.Context, *strava.Client, int64) (any, error)

func athlete(c *cli.Context) error {
	client := gravl.Runtime(c).Strava
	ctx, cancel := context.WithTimeout(c.Context, c.Duration("timeout"))
	defer cancel()
	athlete, err := client.Athlete.Athlete(ctx)
	if err != nil {
		return err
	}
	log.Info().Int64("id", int64(athlete.ID)).Str("username", athlete.Username).Msg(c.Command.Name)
	gravl.Runtime(c).Metrics.IncrCounter([]string{Provider, c.Command.Name}, 1)
	return gravl.Runtime(c).Encoder.Encode(athlete)
}

func athleteCommand() *cli.Command {
	return &cli.Command{
		Name:        "athlete",
		Usage:       "Query an athlete from Strava",
		Description: "Query the Strava API for the authenticated athlete's profile and display their account information",
		Aliases:     []string{"t"},
		Action:      athlete,
	}
}

func refresh(c *cli.Context) error {
	client := gravl.Runtime(c).Strava
	ctx, cancel := context.WithTimeout(c.Context, c.Duration("timeout"))
	defer cancel()
	tokens, err := client.Auth.Refresh(ctx)
	if err != nil {
		return err
	}
	return gravl.Runtime(c).Encoder.Encode(tokens)
}

func refreshCommand() *cli.Command {
	return &cli.Command{
		Name:        "refresh",
		Usage:       "Acquire a new refresh token",
		Description: "Exchange the existing refresh token for a new access and refresh token pair",
		Action:      refresh,
	}
}

func evaluator(c *cli.Context, evaluation string) (eval.Evaluator, error) {
	if c.IsSet(evaluation) {
		ev, err := gravl.Runtime(c).Evaluator(c.String(evaluation))
		if err != nil {
			return nil, err
		}
		return ev, nil
	}
	//nolint:nilnil // no evaluation
	return nil, nil
}

func filter(c *cli.Context) (func(ctx context.Context, act *strava.Activity) (bool, error), error) {
	ev, err := evaluator(c, "filter")
	if err != nil {
		return nil, err
	}
	if ev == nil {
		return func(_ context.Context, _ *strava.Activity) (bool, error) { return true, nil }, nil
	}
	return ev.Bool, nil
}

func attributer(c *cli.Context) (func(ctx context.Context, act *strava.Activity) (any, error), error) {
	ev, err := evaluator(c, "attribute")
	if err != nil {
		return nil, err
	}
	if ev == nil {
		return func(_ context.Context, act *strava.Activity) (any, error) { return act, nil }, nil
	}
	return ev.Eval, nil
}

func daterange(c *cli.Context) (strava.APIOption, error) {
	before, after, err := activity.DateRange(c, activity.NaturalParse, activity.AraddonParse)
	if err != nil {
		return nil, err
	}
	log.Info().Time("before", before).Time("after", after).Msg("date range")
	return strava.WithDateRange(before, after), nil
}

func activities(c *cli.Context) error {
	client := gravl.Runtime(c).Strava
	ctx, cancel := context.WithTimeout(c.Context, c.Duration("timeout"))
	defer cancel()

	f, err := filter(c)
	if err != nil {
		return err
	}
	g, err := attributer(c)
	if err != nil {
		return err
	}

	opt, err := daterange(c)
	if err != nil {
		return err
	}

	enc := gravl.Runtime(c).Encoder
	met := gravl.Runtime(c).Metrics

	met.IncrCounter([]string{Provider, c.Command.Name}, 1)
	defer func(t time.Time) {
		met.AddSample([]string{Provider, c.Command.Name}, float32(time.Since(t).Seconds()))
	}(time.Now())

	spec, err := pagination(c)
	if err != nil {
		return err
	}
	metKey := []string{Provider, metricActivity}
	acts := client.Activity.Activities(ctx, spec, opt)
	return strava.ActivitiesIter(acts, func(act *strava.Activity) (bool, error) {
		// filter
		var ok bool
		ok, err = f(ctx, act)
		if err != nil {
			return false, err
		}
		if !ok {
			return true, nil
		}
		// extract
		var ext any
		ext, err = g(ctx, act)
		if err != nil {
			return false, err
		}
		met.IncrCounter(metKey, 1)
		log.Info().
			Time("date", act.StartDateLocal).
			Int64("id", act.ID).
			Str("name", act.Name).
			Str("type", act.Type).
			Msg(c.Command.Name)
		// encode
		if err = enc.Encode(ext); err != nil {
			return false, err
		}
		return true, nil
	})
}

func activitiesCommand() *cli.Command {
	return &cli.Command{
		Name:        "activities",
		Usage:       "Query activities for an athlete from Strava",
		Description: "Query the Strava API for a list of activities for the authenticated athlete, with optional date range filtering and expression-based attribute extraction",
		Aliases:     []string{"A"},
		Flags: append([]cli.Flag{
			&cli.IntFlag{
				Name:    "count",
				Aliases: []string{"N"},
				Value:   0,
				Usage:   "The number of activities to query from Strava (the number returned will be <= N)",
			},
			pageSizeFlag(),
			&cli.StringFlag{
				Name:    "filter",
				Aliases: []string{"f"},
				Usage:   "Expression for filtering activities to remove",
			},
			&cli.StringSliceFlag{
				Name:    "attribute",
				Aliases: []string{"B"},
				Usage:   "Evaluate the expression on an activity and return only those results",
			},
		}, activity.DateRangeFlags()...),
		Action: activities,
	}
}

// maxPageSize is the most results Strava returns per page.
const maxPageSize = 200

func pageSizeFlag() cli.Flag {
	return &cli.IntFlag{
		Name:        "page-size",
		Value:       0,
		DefaultText: strconv.Itoa(strava.PageSize),
		Usage:       fmt.Sprintf("Results per request, at most %d", maxPageSize),
	}
}

// pagination returns the pagination spec for the --count and --page-size flags.
func pagination(c *cli.Context) (api.Pagination, error) {
	size := c.Int("page-size")
	if size < 0 || size > maxPageSize {
		return api.Pagination{}, fmt.Errorf("--page-size must be between 0 and %d", maxPageSize)
	}
	return api.Pagination{Total: c.Int("count"), Count: size}, nil
}

func routes(c *cli.Context) error {
	spec, err := pagination(c)
	if err != nil {
		return err
	}
	client := gravl.Runtime(c).Strava
	ctx, cancel := context.WithTimeout(c.Context, c.Duration("timeout"))
	defer cancel()
	athlete, err := client.Athlete.Athlete(ctx)
	if err != nil {
		return err
	}
	routes, err := client.Route.Routes(ctx, athlete.ID, spec)
	if err != nil {
		return err
	}
	enc := gravl.Runtime(c).Encoder
	met := gravl.Runtime(c).Metrics
	met.IncrCounter([]string{Provider, c.Command.Name}, 1)
	for _, route := range routes {
		met.IncrCounter([]string{Provider, "route"}, 1)
		if err = enc.Encode(route); err != nil {
			return err
		}
	}
	return nil
}

func routesCommand() *cli.Command {
	return &cli.Command{
		Name:        "routes",
		Usage:       "Query routes for an athlete from Strava",
		Description: "Query the Strava API for a list of planned routes for the authenticated athlete",
		Aliases:     []string{"R"},
		Flags: []cli.Flag{
			&cli.IntFlag{
				Name:    "count",
				Aliases: []string{"N"},
				Value:   0,
				Usage:   "The number of routes to query from Strava (the number returned will be <= N)",
			},
			pageSizeFlag(),
		},
		Action: routes,
	}
}

func entityWithArgs(c *cli.Context, f entityFunc, args []string) error { //nolint:gocognit
	if len(args) == 1 && args[0] == "-" {
		var err error
		if args, err = readIDs(c.App.Reader); err != nil {
			return err
		}
	}
	if len(args) == 0 {
		log.Info().Str("entity", c.Command.Name).Msg("no arguments provided")
		return nil
	}
	enc := gravl.Runtime(c).Encoder
	if c.String("output") != "" {
		fenc, err := newFileEncoder(c)
		if err != nil {
			return err
		}
		enc = fenc
	}
	met := gravl.Runtime(c).Metrics
	client := gravl.Runtime(c).Strava

	ids := make([]int64, len(args))
	for i, arg := range args {
		x, err := strconv.ParseInt(arg, 0, 64)
		if err != nil {
			return err
		}
		ids[i] = x
	}

	concurrency := c.Int("concurrency")
	concurrency = min(len(ids), concurrency)
	if concurrency <= 0 {
		concurrency = 1
	}

	ctx, cancel := context.WithTimeout(c.Context, c.Duration("timeout"))
	defer cancel()

	if len(ids) == 1 {
		t := time.Now()
		x := ids[0]
		log.Info().Int64("id", x).Str("command", c.Command.Name).Msg("executing")
		v, err := f(ctx, client, x)
		if err != nil {
			return err
		}
		met.IncrCounter([]string{Provider, c.Command.Name}, 1)
		if err = enc.Encode(v); err != nil {
			return err
		}
		met.AddSample([]string{Provider, c.Command.Name}, float32(time.Since(t).Seconds()))
		return nil
	}

	var mu sync.Mutex
	argc := make(chan int64)
	grp, ctx := errgroup.WithContext(ctx)
	grp.Go(func() error {
		defer close(argc)
		for _, x := range ids {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case argc <- x:
			}
		}
		return nil
	})
	for i := 0; i < concurrency; i++ {
		grp.Go(func() error {
			for x := range argc {
				t := time.Now()
				log.Info().Int64("id", x).Str("command", c.Command.Name).Msg("executing")
				v, err := f(ctx, client, x)
				if err != nil {
					return err
				}
				met.IncrCounter([]string{Provider, c.Command.Name}, 1)
				mu.Lock()
				err = enc.Encode(v)
				mu.Unlock()
				if err != nil {
					return err
				}
				met.AddSample([]string{Provider, c.Command.Name}, float32(time.Since(t).Seconds()))
			}
			return nil
		})
	}
	return grp.Wait()
}

func entity(c *cli.Context, f entityFunc) error {
	return entityWithArgs(c, f, c.Args().Slice())
}

func streamFlag(streams ...string) cli.Flag {
	return &cli.StringSliceFlag{
		Name:    "stream",
		Aliases: []string{"s"},
		Value:   cli.NewStringSlice(streams...),
		Usage:   "Streams to include in the activity",
	}
}

func activityCommand() *cli.Command {
	return &cli.Command{
		Name:        metricActivity,
		Aliases:     []string{"a"},
		Usage:       "Query an activity from Strava",
		Description: "Query the Strava API for a specific activity by its ID, optionally including data streams",
		ArgsUsage:   activityArgsUsage,
		Flags:       append([]cli.Flag{streamFlag()}, outputFlags()...),
		Action: func(c *cli.Context) error {
			raw := c.StringSlice("stream")
			streams := make([]string, 0, len(raw))
			for _, s := range raw {
				if !slices.Contains(streams, s) {
					streams = append(streams, s)
				}
			}
			return entity(c, func(ctx context.Context, client *strava.Client, id int64) (any, error) {
				act, err := client.Activity.Activity(ctx, id, streams...)
				if err != nil {
					return nil, err
				}
				log.Info().
					Time("date", act.StartDateLocal).
					Int64("id", act.ID).
					Str("name", act.Name).
					Str("type", act.Type).
					Msg(metricActivity)
				return act, nil
			})
		},
	}
}

const (
	flagName        = "name"
	flagSport       = "sport"
	flagDescription = "description"
	flagCommute     = "commute"
	flagNoCommute   = "no-commute"
	flagTrainer     = "trainer"
	flagNoTrainer   = "no-trainer"
)

func updateFlags() []cli.Flag {
	var flags []cli.Flag
	var pairs = [][]string{
		{flagName, "Set the name for the activity"},
		{"gear", "Set the gear id for the activity"},
		{flagSport, "Set the sport for the activity"},
		{flagDescription, "Set the description for the activity"},
		{"private-note", "Set the private note for the activity"},
	}
	for i := range pairs {
		name := pairs[i][0]
		usage := pairs[i][1]
		flags = append(flags, &cli.StringFlag{Name: name, Usage: usage})
	}
	flags = append(flags, boolFlags([][]string{
		{"hidden", "Hide the activity from the home dashboard"},
		{"no-hidden", "Display the activity on the home dashboard"},
		{flagCommute, "The activity is a commute"},
		{flagNoCommute, "The activity is not a commute"},
		{flagTrainer, "The activity was completed on a trainer"},
		{flagNoTrainer, "The activity was not completed on a trainer"},
	})...)
	flags = append(flags, tagFlags()...)
	return flags
}

func boolFlags(pairs [][]string) []cli.Flag {
	flags := make([]cli.Flag, 0, len(pairs))
	for i := range pairs {
		flags = append(flags, &cli.BoolFlag{Name: pairs[i][0], Usage: pairs[i][1]})
	}
	return flags
}

func tagFlags() []cli.Flag {
	return boolFlags([][]string{
		{"with-pet", "Tag the activity as with pet"},
		{"no-with-pet", "Remove the with pet tag"},
		{"with-kid", "Tag the activity as with kid"},
		{"no-with-kid", "Remove the with kid tag"},
		{"recovery", "Tag the activity as recovery"},
		{"no-recovery", "Remove the recovery tag"},
		{"competition", "Tag the activity as competition"},
		{"no-competition", "Remove the competition tag"},
		{"for-a-cause", "Tag the activity as for a cause"},
		{"no-for-a-cause", "Remove the for a cause tag"},
	})
}

// boolPair resolves a --set/--no-set flag pair to a *bool (nil when unset).
func boolPair(c *cli.Context, set, unset string) (*bool, error) {
	switch {
	case c.IsSet(set) && c.IsSet(unset):
		return nil, fmt.Errorf("only one of %s or %s can be specified", set, unset)
	case c.IsSet(set):
		v := true
		return &v, nil
	case c.IsSet(unset):
		v := false
		return &v, nil
	}
	return nil, nil //nolint:nilnil // nil means unchanged
}

func create(c *cli.Context) error {
	client := gravl.Runtime(c).Strava
	ctx, cancel := context.WithTimeout(c.Context, c.Duration("timeout"))
	defer cancel()
	act := &strava.ManualActivity{
		Name:           c.String(flagName),
		SportType:      c.String(flagSport),
		StartDateLocal: c.String("start"),
		ElapsedTime:    int64(c.Duration("elapsed").Seconds()),
	}
	if c.IsSet(flagDescription) {
		v := c.String(flagDescription)
		act.Description = &v
	}
	if c.IsSet("distance") {
		v := c.Float64("distance")
		act.Distance = &v
	}
	if c.IsSet("visibility") {
		v := c.String("visibility")
		act.Visibility = &v
	}
	var err error
	if act.Trainer, err = boolPair(c, flagTrainer, flagNoTrainer); err != nil {
		return err
	}
	if act.Commute, err = boolPair(c, flagCommute, flagNoCommute); err != nil {
		return err
	}
	if act.Tags, err = applyTags(c); err != nil {
		return err
	}
	created, err := client.Activity.Create(ctx, act)
	if err != nil {
		return err
	}
	gravl.Runtime(c).Metrics.IncrCounter([]string{Provider, c.Command.Name}, 1)
	return gravl.Runtime(c).Encoder.Encode(created)
}

func createFlags() []cli.Flag {
	flags := []cli.Flag{
		&cli.StringFlag{Name: flagName, Usage: "The name of the activity", Required: true},
		&cli.StringFlag{Name: flagSport, Usage: "Sport type (Run, Ride, Swim, ...)", Required: true},
		&cli.StringFlag{Name: "start", Usage: "Start time (RFC3339 with offset)", Required: true},
		&cli.DurationFlag{Name: "elapsed", Usage: "Elapsed time (e.g. 49m35s)", Required: true},
		&cli.Float64Flag{Name: "distance", Usage: "Distance in meters"},
		&cli.StringFlag{Name: flagDescription, Usage: "Description of the activity"},
		&cli.StringFlag{Name: "visibility", Usage: "Visibility: followers_only or only_me"},
	}
	flags = append(flags, boolFlags([][]string{
		{flagTrainer, "Mark as a trainer (indoor) activity"},
		{flagNoTrainer, "Mark as not a trainer activity"},
		{flagCommute, "Mark as a commute"},
		{flagNoCommute, "Mark as not a commute"},
	})...)
	return append(flags, tagFlags()...)
}

func createCommand() *cli.Command {
	return &cli.Command{
		Name:        "create",
		Usage:       "Create a manual activity on Strava",
		Description: "Create a manual activity (no GPS or streams; upload a FIT/GPX for those via cp upload). Private notes are set afterwards with update.",
		Flags:       createFlags(),
		Action:      create,
	}
}

// applyTags builds the partial Strava tags update from the --with-pet /
// --with-kid / --recovery / --competition / --for-a-cause flag pairs
// (and their --no- counterparts). Returns nil when no tag flag is set.
func applyTags(c *cli.Context) (*strava.ActivityTags, error) {
	met := gravl.Runtime(c).Metrics
	var tags strava.ActivityTags
	for _, tf := range []struct {
		set, unset string
		dst        **bool
	}{
		{set: "with-pet", unset: "no-with-pet", dst: &tags.WithPet},
		{set: "with-kid", unset: "no-with-kid", dst: &tags.WithKid},
		{set: "recovery", unset: "no-recovery", dst: &tags.Recovery},
		{set: "competition", unset: "no-competition", dst: &tags.Competition},
		{set: "for-a-cause", unset: "no-for-a-cause", dst: &tags.ForACause},
	} {
		switch {
		case c.IsSet(tf.set) && c.IsSet(tf.unset):
			return nil, fmt.Errorf("only one of %s or %s can be specified", tf.set, tf.unset)
		case c.IsSet(tf.set):
			val := true
			*tf.dst = &val
			met.IncrCounter([]string{Provider, c.Command.Name, tf.set}, 1)
		case c.IsSet(tf.unset):
			val := false
			*tf.dst = &val
			met.IncrCounter([]string{Provider, c.Command.Name, tf.unset}, 1)
		}
	}
	if tags == (strava.ActivityTags{}) {
		return nil, nil //nolint:nilnil // nil tags means unchanged
	}
	return &tags, nil
}

func deleteCommand() *cli.Command {
	return &cli.Command{
		Name:        "delete",
		Usage:       "Delete activities on Strava",
		Description: "Delete activities owned by the authenticated athlete (irreversible)",
		ArgsUsage:   activityArgsUsage,
		Action: func(c *cli.Context) error {
			return entity(c, func(ctx context.Context, client *strava.Client, id int64) (any, error) {
				if err := client.Activity.Delete(ctx, id); err != nil {
					return nil, err
				}
				return map[string]int64{"deleted": id}, nil
			})
		},
	}
}

func updateCommand() *cli.Command { //nolint:gocognit
	return &cli.Command{
		Name:        "update",
		Usage:       "Update an activity on Strava",
		Description: "Update attributes of a specific Strava activity such as name, sport type, gear, description, commute status, trainer status, and visibility",
		ArgsUsage:   activityArgsUsage,
		Flags:       updateFlags(),
		Action: func(c *cli.Context) error {
			met := gravl.Runtime(c).Metrics
			return entity(c, func(ctx context.Context, client *strava.Client, id int64) (any, error) {
				update := &strava.UpdatableActivity{ID: id}
				if c.IsSet(flagName) {
					val := c.String(flagName)
					update.Name = &val
					met.IncrCounter([]string{Provider, c.Command.Name, flagName}, 1)
				}
				if c.IsSet(flagSport) {
					val := c.String(flagSport)
					update.SportType = &val
					met.IncrCounter([]string{Provider, c.Command.Name, flagSport}, 1)
				}
				if c.IsSet("gear") {
					val := c.String("gear")
					update.GearID = &val
					met.IncrCounter([]string{Provider, c.Command.Name, "gear"}, 1)
				}
				if c.IsSet(flagDescription) {
					val := c.String(flagDescription)
					update.Description = &val
					met.IncrCounter([]string{Provider, c.Command.Name, flagDescription}, 1)
				}
				if c.IsSet("private-note") {
					val := c.String("private-note")
					update.PrivateNote = &val
					met.IncrCounter([]string{Provider, c.Command.Name, "private-note"}, 1)
				}
				switch {
				case c.IsSet("hidden") && c.IsSet("no-hidden"):
					return nil, errors.New("only one of hidden or no-hidden can be specified")
				case c.IsSet("hidden"):
					val := true
					update.Hidden = &val
					met.IncrCounter([]string{Provider, c.Command.Name, "hidden"}, 1)
				case c.IsSet("no-hidden"):
					val := false
					update.Hidden = &val
					met.IncrCounter([]string{Provider, c.Command.Name, "no-hidden"}, 1)
				}
				switch {
				case c.IsSet(flagCommute) && c.IsSet(flagNoCommute):
					return nil, errors.New("only one of commute or no-commute can be specified")
				case c.IsSet(flagCommute):
					val := true
					update.Commute = &val
					met.IncrCounter([]string{Provider, c.Command.Name, flagCommute}, 1)
				case c.IsSet(flagNoCommute):
					val := false
					update.Commute = &val
					met.IncrCounter([]string{Provider, c.Command.Name, flagNoCommute}, 1)
				}
				switch {
				case c.IsSet(flagTrainer) && c.IsSet(flagNoTrainer):
					return nil, errors.New("only one of trainer or no-trainer can be specified")
				case c.IsSet(flagTrainer):
					val := true
					update.Trainer = &val
					met.IncrCounter([]string{Provider, c.Command.Name, flagTrainer}, 1)
				case c.IsSet(flagNoTrainer):
					val := false
					update.Trainer = &val
					met.IncrCounter([]string{Provider, c.Command.Name, flagNoTrainer}, 1)
				}
				tags, err := applyTags(c)
				if err != nil {
					return nil, err
				}
				update.Tags = tags
				return client.Activity.Update(ctx, update)
			})
		},
	}
}

func streamsCommand() *cli.Command {
	return &cli.Command{
		Name:        "streams",
		Aliases:     []string{"s"},
		Usage:       "Query streams for an activity from Strava",
		Description: "Query the Strava API for the data streams of a specific activity, such as GPS coordinates, altitude, and time",
		ArgsUsage:   activityArgsUsage,
		Flags:       append([]cli.Flag{streamFlag("latlng", "altitude", "time")}, outputFlags()...),
		Action: func(c *cli.Context) error {
			raw := c.StringSlice("stream")
			streams := make([]string, 0, len(raw))
			for _, s := range raw {
				if !slices.Contains(streams, s) {
					streams = append(streams, s)
				}
			}
			log.Info().Strs("streams", streams).Msg(c.Command.Name)
			return entity(c, func(ctx context.Context, client *strava.Client, id int64) (any, error) {
				return client.Activity.Streams(ctx, id, streams...)
			})
		},
	}
}

func routeCommand() *cli.Command {
	return &cli.Command{
		Name:        "route",
		Aliases:     []string{"r"},
		Usage:       "Query a route from Strava",
		Description: "Query the Strava API for a specific route by its ID",
		ArgsUsage:   "ROUTE_ID (...) | -",
		Flags:       outputFlags(),
		Action: func(c *cli.Context) error {
			return entity(c, func(ctx context.Context, client *strava.Client, id int64) (any, error) {
				return client.Route.Route(ctx, id)
			})
		},
	}
}

func photosCommand() *cli.Command {
	return &cli.Command{
		Name:        "photos",
		Usage:       "Query photos from Strava",
		Description: "Query the Strava API for the photos associated with a specific activity",
		ArgsUsage:   activityArgsUsage,
		Flags: append([]cli.Flag{
			&cli.IntFlag{
				Name:    "size",
				Aliases: []string{"s"},
				Value:   2048,
				Usage:   "Maximum size in pixels of the photos to return",
			},
		}, outputFlags()...),
		Action: func(c *cli.Context) error {
			return entity(c, func(ctx context.Context, client *strava.Client, id int64) (any, error) {
				return client.Activity.Photos(ctx, id, c.Int("size"))
			})
		},
	}
}

func streamSetsCommand() *cli.Command {
	return &cli.Command{
		Name:        "streamsets",
		Usage:       "Return the set of available streams for query",
		Description: "Query the Strava API for the set of available data streams that can be requested for an activity",
		Action: func(c *cli.Context) error {
			client := gravl.Runtime(c).Strava
			gravl.Runtime(c).Metrics.IncrCounter([]string{Provider, c.Command.Name}, 1)
			return gravl.Runtime(c).Encoder.Encode(client.Activity.StreamSets())
		},
	}
}

func oauthCommand() *cli.Command {
	return activity.OAuthCommand(&activity.OAuthConfig{
		Port:     9001,
		Provider: Provider,
		Scopes:   []string{"read_all,profile:read_all,activity:read_all,activity:write"},
	})
}

func Before(c *cli.Context) error {
	before.Do(func() {
		var client *strava.Client
		client, errBefore = strava.NewClient(
			strava.WithTokenCredentials(
				// setting the access token to the empty string results in an error, so we use the refresh token as a placeholder
				c.String("strava-refresh-token"), c.String("strava-refresh-token"), time.Now().Add(-1*time.Minute)),
			strava.WithClientCredentials(c.String("strava-client-id"), c.String("strava-client-secret")),
			strava.WithAutoRefresh(withRateLimitRecorder(c.Context)),
			strava.WithHTTPTracing(c.Bool("http-tracing")),
			strava.WithRateLimiter(rate.NewLimiter(
				rate.Every(c.Duration("rate-limit")), c.Int("rate-burst"))))
		if errBefore != nil {
			return
		}
		gravl.Runtime(c).Endpoints[Provider] = strava.Endpoint()
		gravl.Runtime(c).Strava = client
		gravl.Runtime(c).Metrics.IncrCounter([]string{Provider, "client", "created"}, 1)
		log.Info().Msg("created strava client")
	})
	return errBefore
}

func Command() *cli.Command {
	return &cli.Command{
		Name:        Provider,
		Category:    metricActivity,
		Usage:       "Query Strava for rides and routes",
		Description: "Operations supported by the Strava API",
		Flags:       append(AuthFlags(), activity.RateLimitFlags()...),
		Before:      Before,
		Subcommands: []*cli.Command{
			activitiesCommand(),
			activityCommand(),
			athleteCommand(),
			createCommand(),
			deleteCommand(),
			oauthCommand(),
			photosCommand(),
			ratelimitsCommand(),
			refreshCommand(),
			routeCommand(),
			routesCommand(),
			streamsCommand(),
			streamSetsCommand(),
			updateCommand(),
			webhookCommand(),
		},
	}
}

func AuthFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:    "strava-client-id",
			Usage:   "Strava client id",
			EnvVars: []string{"STRAVA_CLIENT_ID"},
		},
		&cli.StringFlag{
			Name:    "strava-client-secret",
			Usage:   "Strava client secret",
			EnvVars: []string{"STRAVA_CLIENT_SECRET"},
		},
		&cli.StringFlag{
			Name:    "strava-refresh-token",
			Usage:   "Strava refresh token",
			EnvVars: []string{"STRAVA_REFRESH_TOKEN"},
		},
	}
}
