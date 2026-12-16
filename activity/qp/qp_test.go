package qp_test

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/urfave/cli/v2"

	"github.com/bzimmer/gravl"
	"github.com/bzimmer/gravl/activity/qp"
	"github.com/bzimmer/gravl/internal"
	"github.com/bzimmer/gravl/internal/blackhole"
)

func command(_ *testing.T, _ string) *cli.Command {
	return qp.Command()
}

func TestUpload(t *testing.T) {
	receiptPath := filepath.Join(t.TempDir(), "receipts.jsonl")
	tests := []*internal.Harness{
		{
			Name: "directory does not exist",
			Args: []string{"gravl", "cp", "upload", "--to", "blackhole", "/bad/path"},
			Err:  "does not exist",
			Before: func(c *cli.Context) error {
				gravl.Runtime(c).Uploaders[blackhole.Provider] = blackhole.UploaderFunc
				return nil
			},
		},
		{
			Name: "one file",
			Args: []string{"gravl", "cp", "upload", "--to", "blackhole", "/foo/"},
			Before: func(c *cli.Context) error {
				gravl.Runtime(c).Uploaders[blackhole.Provider] = blackhole.UploaderFunc
				a := assert.New(t)
				fs := gravl.Runtime(c).Fs
				a.NoError(fs.MkdirAll("/foo/bar/Zwift/Activities", 0755))
				fp, err := fs.Create("/foo/bar/Zwift/Activities/2021-10-01-08:12:13.fit")
				a.NoError(err)
				return fp.Close()
			},
			Counters: map[string]int{
				"gravl.walk.file.attempt":   1,
				"gravl.walk.file.success":   1,
				"gravl.upload.file.success": 1,
			},
		},
		{
			Name: "batch poll two files",
			Args: []string{
				"gravl", "cp", "upload", "--to", "blackhole", "--poll",
				"--batch-poll", "--interval", "1ms", "/batch/",
			},
			Before: func(c *cli.Context) error {
				gravl.Runtime(c).Uploaders[blackhole.Provider] = blackhole.UploaderFunc
				a := assert.New(t)
				fs := gravl.Runtime(c).Fs
				a.NoError(fs.MkdirAll("/batch", 0755))
				for _, n := range []string{"a.fit", "b.fit"} {
					fp, err := fs.Create("/batch/" + n)
					a.NoError(err)
					a.NoError(fp.Close())
				}
				return nil
			},
			Counters: map[string]int{
				"gravl.walk.file.attempt":   2,
				"gravl.walk.file.success":   2,
				"gravl.upload.file.success": 2,
				"gravl.upload.poll":         2,
			},
		},
		{
			Name: "receipts unwritable path is not fatal",
			Args: []string{
				"gravl", "cp", "upload", "--to", "blackhole", "--poll",
				"--receipts", "/nonexistent-dir/receipts.jsonl", "/foo/",
			},
			Before: func(c *cli.Context) error {
				gravl.Runtime(c).Uploaders[blackhole.Provider] = blackhole.UploaderFunc
				a := assert.New(t)
				fs := gravl.Runtime(c).Fs
				a.NoError(fs.MkdirAll("/foo/bar/Zwift/Activities", 0755))
				fp, err := fs.Create("/foo/bar/Zwift/Activities/2021-10-01-08:12:13.fit")
				a.NoError(err)
				return fp.Close()
			},
			Counters: map[string]int{
				"gravl.upload.file.success": 1,
				"gravl.upload.poll":         1,
			},
		},
		{
			Name: "batch poll requires poll",
			Args: []string{"gravl", "cp", "upload", "--to", "blackhole", "--batch-poll", "/batch/"},
			Err:  "--batch-poll requires --poll",
		},
		{
			Name: "receipts recorded",
			Args: []string{"gravl", "cp", "upload", "--to", "blackhole", "--poll", "--receipts", receiptPath, "/foo/"},
			Before: func(c *cli.Context) error {
				gravl.Runtime(c).Uploaders[blackhole.Provider] = blackhole.UploaderFunc
				a := assert.New(t)
				fs := gravl.Runtime(c).Fs
				a.NoError(fs.MkdirAll("/foo/bar/Zwift/Activities", 0755))
				fp, err := fs.Create("/foo/bar/Zwift/Activities/2021-10-01-08:12:13.fit")
				a.NoError(err)
				return fp.Close()
			},
			After: func(_ *cli.Context) error {
				a := assert.New(t)
				b, err := os.ReadFile(receiptPath)
				a.NoError(err)
				lines := strings.Split(strings.TrimSpace(string(b)), "\n")
				a.Len(lines, 1)
				var r map[string]any
				a.NoError(json.Unmarshal([]byte(lines[0]), &r))
				file, ok := r["file"].(string)
				a.True(ok)
				a.True(strings.HasSuffix(file, ".fit"), file)
				a.Equal("blackhole", r["provider"])
				_, hasUploadID := r["upload_id"]
				a.True(hasUploadID)
				_, hasTS := r["timestamp"]
				a.True(hasTS)
				return nil
			},
			Counters: map[string]int{
				"gravl.upload.file.success": 1,
				"gravl.upload.poll":         1,
			},
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.Name, func(t *testing.T) {
			internal.Run(t, tt, nil, command)
		})
	}
}

func TestStatus(t *testing.T) {
	tests := []*internal.Harness{
		{
			Name: "status",
			Args: []string{"gravl", "cp", "status", "--to", "blackhole", "88191"},
			Before: func(c *cli.Context) error {
				gravl.Runtime(c).Uploaders[blackhole.Provider] = blackhole.UploaderFunc
				return nil
			},
			Counters: map[string]int{
				"gravl.upload.poll": 1,
			},
		},
		{
			Name: "unknown uploader",
			Args: []string{"gravl", "cp", "status", "--to", "nowhere", "9988272"},
			Err:  "unknown uploader",
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.Name, func(t *testing.T) {
			internal.Run(t, tt, nil, command)
		})
	}
}

func TestExport(t *testing.T) {
	tests := []*internal.Harness{
		{
			Name: "unknown exporter",
			Args: []string{"gravl", "cp", "export", "--from", "nowhere", "882733"},
			Err:  "unknown exporter",
		},
		{
			Name: "export",
			Args: []string{"gravl", "cp", "export", "--from", "blackhole", "61292794933"},
			Before: func(c *cli.Context) error {
				gravl.Runtime(c).Exporters[blackhole.Provider] = blackhole.ExporterFunc
				return nil
			},
			Counters: map[string]int{
				"gravl.export.success": 1,
			},
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.Name, func(t *testing.T) {
			internal.Run(t, tt, nil, command)
		})
	}
}

func TestCopy(t *testing.T) {
	tests := []*internal.Harness{
		{
			Name: "export",
			Args: []string{"gravl", "cp", "copy", "--from", "blackhole", "--to", "blackhole", "61292794933"},
			Before: func(c *cli.Context) error {
				gravl.Runtime(c).Uploaders[blackhole.Provider] = blackhole.UploaderFunc
				gravl.Runtime(c).Exporters[blackhole.Provider] = blackhole.ExporterFunc
				return nil
			},
			Counters: map[string]int{
				"gravl.upload.file.success": 1,
				"gravl.upload.poll":         1,
			},
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.Name, func(t *testing.T) {
			internal.Run(t, tt, nil, command)
		})
	}
}

func TestProviderFlagsHidden(t *testing.T) {
	a := assert.New(t)
	cmd := qp.Command()
	a.NotEmpty(cmd.Flags)
	for _, f := range cmd.Flags {
		switch f := f.(type) {
		case *cli.StringFlag:
			a.True(f.Hidden, f.Name)
		case *cli.BoolFlag:
			a.True(f.Hidden, f.Name)
		case *cli.IntFlag:
			a.True(f.Hidden, f.Name)
		case *cli.DurationFlag:
			a.True(f.Hidden, f.Name)
		default:
			a.True(false, "unhandled flag type %T", f)
		}
	}
}

func TestProviders(t *testing.T) {
	a := assert.New(t)
	tests := []*internal.Harness{
		{
			Name: "providers",
			Args: []string{"gravl", "-j", "qp", "providers"},
			Before: func(c *cli.Context) error {
				c.App.Writer = new(bytes.Buffer)
				gravl.Runtime(c).Exporters[blackhole.Provider] = blackhole.ExporterFunc
				gravl.Runtime(c).Uploaders[blackhole.Provider] = blackhole.UploaderFunc
				return nil
			},
			After: func(c *cli.Context) error {
				reader, ok := c.App.Writer.(io.Reader)
				a.True(ok)
				var res map[string][]string
				dec := json.NewDecoder(reader)
				err := dec.Decode(&res)
				a.NoError(err)
				a.Equal(map[string][]string{"exporters": {"blackhole"}, "uploaders": {"blackhole"}}, res)
				return nil
			},
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.Name, func(t *testing.T) {
			internal.Run(t, tt, nil, command)
		})
	}
}
