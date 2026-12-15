package blackhole

import (
	"context"
	"strings"

	"github.com/bzimmer/activity"
	"github.com/urfave/cli/v2"
)

const (
	Provider = "blackhole"
	Data     = `<gpx xmlns="http://www.topografix.com/GPX/"></gpx>`
)

type uploadable struct {
	id   activity.UploadID
	done bool
}

func (u *uploadable) Identifier() activity.UploadID {
	return u.id
}

func (u *uploadable) Done() bool {
	return u.done
}

type blackhole struct{}

func NewUploader() activity.Uploader {
	return &blackhole{}
}

func NewExporter() activity.Exporter {
	return &blackhole{}
}

// Upload uploads a file
func (b *blackhole) Upload(_ context.Context, _ *activity.File) (activity.Upload, error) {
	return &uploadable{}, nil
}

// Status returns the processing status of a file
func (b *blackhole) Status(_ context.Context, id activity.UploadID) (activity.Upload, error) {
	return &uploadable{id: id, done: true}, nil
}

func (b *blackhole) Export(_ context.Context, activityID int64) (*activity.Export, error) {
	return &activity.Export{
		ID: activityID,
		File: &activity.File{
			Format:   activity.FormatGPX,
			Name:     "Foo",
			Filename: "Foo.gpx",
			Reader:   strings.NewReader(Data),
		},
	}, nil
}

func Before(_ *cli.Context) error {
	return nil
}

func UploaderFunc(_ *cli.Context) (activity.Uploader, error) {
	return &blackhole{}, nil
}

func ExporterFunc(_ *cli.Context) (activity.Exporter, error) {
	return &blackhole{}, nil
}
