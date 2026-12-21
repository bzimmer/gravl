package garmin_test

import (
	"net/http"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/urfave/cli/v2"

	"github.com/bzimmer/gravl"
	"github.com/bzimmer/gravl/internal"
)

func readOnly(c *cli.Context) error {
	gravl.Runtime(c).Fs = afero.NewReadOnlyFs(gravl.Runtime(c).Fs)
	return nil
}

func TestEncodingFailures(t *testing.T) {
	a := assert.New(t)
	for _, args := range [][]string{
		{"gravl", "garmin", "activities"},
		{"gravl", "garmin", "file", "-O", "/tmp/1001.fit", "1001"},
	} {
		t.Run(args[2], func(t *testing.T) {
			tt := &internal.Harness{Name: args[2], Args: args, Before: internal.FailEncoding, Err: internal.ErrEncode.Error()}
			internal.Run(t, tt, handler(a), command)
		})
	}
}

func TestFileWriteFailures(t *testing.T) {
	a := assert.New(t)
	tests := []*internal.Harness{
		{
			Name:   "create fails",
			Args:   []string{"gravl", "garmin", "file", "-O", "/tmp/1001.fit", "1001"},
			Before: readOnly,
			AnyErr: true,
		},
		{
			Name:   "output directory fails",
			Args:   []string{"gravl", "garmin", "file", "-O", "/tmp/fits", "1001", "1002"},
			Before: readOnly,
			AnyErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.Name, func(t *testing.T) {
			internal.Run(t, tt, handler(a), command)
		})
	}
}

func TestFileTruncated(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc(tokenPath, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("testtoken"))
	})
	mux.HandleFunc(downloadPath, func(w http.ResponseWriter, _ *http.Request) {
		// promise more than is sent, so reading the body fails partway
		w.Header().Set("Content-Length", "1000")
		_, _ = w.Write([]byte("PK"))
	})
	tt := &internal.Harness{
		Name:   "truncated download",
		Args:   []string{"gravl", "garmin", "file", "-O", "/tmp/1001.fit", "1001"},
		AnyErr: true,
	}
	internal.Run(t, tt, mux, command)
}
