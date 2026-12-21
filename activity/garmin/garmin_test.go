package garmin_test

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	api "github.com/bzimmer/activity/garmin"
	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/urfave/cli/v2"

	"github.com/bzimmer/gravl"
	"github.com/bzimmer/gravl/activity/garmin"
	"github.com/bzimmer/gravl/internal"
)

const (
	tokenPath    = "POST /personalapitoken-service/personal-api/personal-api-key/token"
	searchPath   = "GET /activitylist-service/activities/search/activities"
	downloadPath = "GET /download-service/files/activity/{id}"
)

func command(t *testing.T, baseURL string) *cli.Command {
	t.Helper()
	c := garmin.Command()
	c.Before = func(c *cli.Context) error {
		client, err := api.NewClient(
			api.WithHTTPTracing(c.Bool("http-tracing")),
			api.WithAPIKey("testkey"),
			api.WithAPIURL(baseURL),
		)
		if err != nil {
			t.Error(err)
		}
		gravl.Runtime(c).Garmin = client
		return nil
	}
	return c
}

// fitZip returns a ZIP holding one file, as Garmin serves an original upload.
func fitZip(a *assert.Assertions, name, content string) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create(name)
	a.NoError(err)
	_, err = w.Write([]byte(content))
	a.NoError(err)
	a.NoError(zw.Close())
	return buf.Bytes()
}

func handler(a *assert.Assertions) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc(tokenPath, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("testtoken"))
	})
	mux.HandleFunc(searchPath, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("start") != "0" {
			a.NoError(json.NewEncoder(w).Encode([]map[string]any{}))
			return
		}
		a.NoError(json.NewEncoder(w).Encode([]map[string]any{
			{"activityId": 1001, "activityName": "Morning Run", "startTimeGMT": "2026-12-20 08:37:00"},
			{"activityId": 1002, "activityName": "Evening Ride", "startTimeGMT": "2026-12-19 17:05:00"},
		}))
	})
	mux.HandleFunc(downloadPath, func(w http.ResponseWriter, r *http.Request) {
		switch r.PathValue("id") {
		case "1001":
			_, _ = w.Write(fitZip(a, "1001_ACTIVITY.fit", "FIT file content 1"))
		case "1002":
			_, _ = w.Write(fitZip(a, "1002_ACTIVITY.fit", "FIT file content 2"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	return mux
}

func TestBefore(t *testing.T) {
	a := assert.New(t)
	tests := []*internal.Harness{
		{
			Name:   "testbefore",
			Args:   []string{"gravl", "testbefore"},
			Before: garmin.Before,
			Counters: map[string]int{
				"gravl.garmin.client.created": 1,
			},
			Action: func(c *cli.Context) error {
				a.NotNil(gravl.Runtime(c).Garmin)
				return nil
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.Name, func(t *testing.T) {
			cmd := func(_ *testing.T, _ string) *cli.Command {
				return &cli.Command{Name: tt.Name, Flags: garmin.AuthFlags(), Action: tt.Action}
			}
			internal.Run(t, tt, nil, cmd)
		})
	}
}

func TestActivities(t *testing.T) {
	a := assert.New(t)
	tests := []*internal.Harness{
		{
			Name: "activities list",
			Args: []string{"gravl", "garmin", "activities"},
			Counters: map[string]int{
				"gravl.garmin.activities": 1,
				"gravl.garmin.activity":   2,
			},
		},
		{
			Name: "activities with count",
			Args: []string{"gravl", "garmin", "activities", "-N", "1"},
			Counters: map[string]int{
				"gravl.garmin.activities": 1,
				"gravl.garmin.activity":   1,
			},
		},
		{
			Name: "activities with start date",
			Args: []string{"gravl", "garmin", "activities", "--start-date", time.Now().Format(time.DateOnly)},
			Counters: map[string]int{
				"gravl.garmin.activities": 1,
				"gravl.garmin.activity":   2,
			},
		},
		{
			Name:     "activities with a bad start date",
			Args:     []string{"gravl", "garmin", "activities", "--start-date", "yesterday"},
			Err:      "cannot parse",
			Counters: map[string]int{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.Name, func(t *testing.T) {
			internal.Run(t, tt, handler(a), command)
		})
	}
}

func TestActivitiesError(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc(tokenPath, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("testtoken"))
	})
	mux.HandleFunc(searchPath, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	tests := []*internal.Harness{
		{
			Name:     "activities server error",
			Err:      "Internal Server Error",
			Args:     []string{"gravl", "garmin", "activities"},
			Counters: map[string]int{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.Name, func(t *testing.T) {
			internal.Run(t, tt, mux, command)
		})
	}
}

func TestFile(t *testing.T) {
	a := assert.New(t)
	tests := []*internal.Harness{
		{
			Name:     "file to stdout",
			Args:     []string{"gravl", "garmin", "file", "1001"},
			Counters: map[string]int{"gravl.garmin.file": 1},
		},
		{
			Name: "file to disk in a new directory",
			Args: []string{"gravl", "garmin", "file", "-O", "/tmp/2026/2026-12-20-08-37.fit", "1001"},
			After: func(c *cli.Context) error {
				data, err := afero.ReadFile(gravl.Runtime(c).Fs, "/tmp/2026/2026-12-20-08-37.fit")
				a.NoError(err)
				a.Equal("FIT file content 1", string(data))
				return nil
			},
			Counters: map[string]int{"gravl.garmin.file": 1},
		},
		{
			Name: "file exists error",
			Args: []string{"gravl", "garmin", "file", "-O", "/tmp/existing.fit", "1001"},
			Before: func(c *cli.Context) error {
				fp, err := gravl.Runtime(c).Fs.Create("/tmp/existing.fit")
				a.NoError(err)
				return fp.Close()
			},
			Err:      "file already exists",
			Counters: map[string]int{},
		},
		{
			Name: "file with overwrite",
			Args: []string{"gravl", "garmin", "file", "-O", "/tmp/overwrite.fit", "-o", "1001"},
			Before: func(c *cli.Context) error {
				fp, err := gravl.Runtime(c).Fs.Create("/tmp/overwrite.fit")
				a.NoError(err)
				return fp.Close()
			},
			After: func(c *cli.Context) error {
				data, err := afero.ReadFile(gravl.Runtime(c).Fs, "/tmp/overwrite.fit")
				a.NoError(err)
				a.Equal("FIT file content 1", string(data))
				return nil
			},
			Counters: map[string]int{"gravl.garmin.file": 1},
		},
		{
			Name: "multiple ids with output directory",
			Args: []string{"gravl", "garmin", "file", "-O", "/tmp/fits", "1001", "1002"},
			After: func(c *cli.Context) error {
				fs := gravl.Runtime(c).Fs
				data, err := afero.ReadFile(fs, "/tmp/fits/1001_ACTIVITY.fit")
				a.NoError(err)
				a.Equal("FIT file content 1", string(data))
				data, err = afero.ReadFile(fs, "/tmp/fits/1002_ACTIVITY.fit")
				a.NoError(err)
				a.Equal("FIT file content 2", string(data))
				return nil
			},
			Counters: map[string]int{"gravl.garmin.file": 2},
		},
		{
			Name:     "file not found",
			Args:     []string{"gravl", "garmin", "file", "9999"},
			Err:      "Not Found",
			Counters: map[string]int{},
		},
		{
			Name:     "file with a bad id",
			Args:     []string{"gravl", "garmin", "file", "abc"},
			Err:      "invalid syntax",
			Counters: map[string]int{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.Name, func(t *testing.T) {
			internal.Run(t, tt, handler(a), command)
		})
	}
}
