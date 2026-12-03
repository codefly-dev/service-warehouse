// Package bigquery serves the warehouse API using Google BigQuery.
package bigquery

import (
	"context"
	"errors"

	bq "cloud.google.com/go/bigquery"
	storage "cloud.google.com/go/bigquery/storage/apiv1"
	"github.com/codefly-dev/service-warehouse/internal/backend"
	"github.com/codefly-dev/service-warehouse/internal/serr"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type driver struct {
	client *bq.Client
	writer *storage.BigQueryWriteClient
	cfg    backend.Config
}

func init() { backend.Register("bigquery", backend.Registration{Open: open}) }
func open(ctx context.Context, cfg backend.Config) (backend.Backend, error) {
	if cfg.Database == "" {
		return nil, serr.New(serr.InvalidArgument, "open", "BigQuery project is required")
	}
	var opts []option.ClientOption
	if cfg.CredentialsFile != "" {
		opts = append(opts, option.WithCredentialsFile(cfg.CredentialsFile))
	}
	c, err := bq.NewClient(ctx, cfg.Database, opts...)
	if err != nil {
		return nil, normalize("open", err)
	}
	c.Location = cfg.Location
	if err = c.EnableStorageReadClient(ctx, opts...); err != nil {
		c.Close()
		return nil, normalize("open reader", err)
	}
	w, err := storage.NewBigQueryWriteClient(ctx, opts...)
	if err != nil {
		c.Close()
		return nil, normalize("open writer", err)
	}
	return &driver{client: c, writer: w, cfg: cfg}, nil
}
func (d *driver) Name() string { return "bigquery" }
func (d *driver) Capabilities() backend.Capabilities {
	return backend.Capabilities{Backend: d.Name(), AsyncJobs: true, DryRun: true, Parameters: true, DDL: true, StreamingInsert: true, ArrowResults: true, MaxQueryBytes: d.cfg.MaxQueryBytes}
}
func (d *driver) Close() error { return errors.Join(d.writer.Close(), d.client.Close()) }
func normalize(op string, err error) error {
	if err == nil {
		return nil
	}
	c := serr.Internal
	var httpErr *googleapi.Error
	if errors.As(err, &httpErr) {
		switch httpErr.Code {
		case 400:
			c = serr.InvalidArgument
		case 401, 403:
			c = serr.PermissionDenied
		case 404:
			c = serr.NotFound
		case 409:
			c = serr.AlreadyExists
		case 412:
			c = serr.PreconditionFailed
		case 429:
			c = serr.Throttled
		}
		for _, detail := range httpErr.Errors {
			if detail.Reason == "rateLimitExceeded" || detail.Reason == "quotaExceeded" {
				c = serr.Throttled
			}
		}
	} else {
		switch status.Code(err) {
		case codes.InvalidArgument:
			c = serr.InvalidArgument
		case codes.NotFound:
			c = serr.NotFound
		case codes.AlreadyExists:
			c = serr.AlreadyExists
		case codes.Unauthenticated, codes.PermissionDenied:
			c = serr.PermissionDenied
		case codes.ResourceExhausted:
			c = serr.Throttled
		case codes.FailedPrecondition:
			c = serr.PreconditionFailed
		case codes.Unimplemented:
			c = serr.Unsupported
		}
	}
	return serr.Wrap(c, op, err)
}
func (d *driver) Load(context.Context, backend.LoadOptions) (*backend.Job, error) {
	return nil, serr.New(serr.Unsupported, "load", "bulk load is unavailable")
}
func (d *driver) Unload(context.Context, backend.UnloadOptions) (*backend.Job, error) {
	return nil, serr.New(serr.Unsupported, "unload", "bulk export is unavailable")
}
func (d *driver) Native(context.Context, string, map[string]string) (map[string]string, error) {
	return nil, serr.New(serr.Unsupported, "native", "no native verbs registered")
}
