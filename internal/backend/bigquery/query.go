package bigquery

import (
	"context"
	"errors"
	"io"
	"strings"

	bq "cloud.google.com/go/bigquery"
	"github.com/codefly-dev/service-warehouse/internal/backend"
	"github.com/codefly-dev/service-warehouse/internal/serr"
	"google.golang.org/api/iterator"
)

// The public parameter contract expresses scalar values as text. Bind the
// provider type explicitly, including when the value is NULL or an empty string.
var scalarTypes = map[backend.ColumnType]string{
	backend.TypeBool: "BOOL", backend.TypeInt64: "INT64", backend.TypeFloat64: "FLOAT64",
	backend.TypeNumeric: "NUMERIC", backend.TypeString: "STRING", backend.TypeBytes: "BYTES",
	backend.TypeDate: "DATE", backend.TypeTime: "TIME", backend.TypeTimestamp: "DATETIME",
	backend.TypeTimestampTZ: "TIMESTAMP", backend.TypeInterval: "INTERVAL",
	backend.TypeJSON: "JSON", backend.TypeGeography: "GEOGRAPHY",
}

func configureQuery(query *bq.Query, cfg backend.Config, opts backend.QueryOptions) error {
	if opts.Timeout < 0 || opts.MaxBytesBilled < 0 {
		return serr.New(serr.InvalidArgument, "query", "query limits must be nonnegative")
	}
	query.DryRun = opts.DryRun
	query.DefaultDatasetID = opts.DefaultDataset
	if query.DefaultDatasetID == "" {
		query.DefaultDatasetID = cfg.DefaultDataset
	}
	if query.DefaultDatasetID != "" {
		query.DefaultProjectID = cfg.Database
	}
	query.Location = cfg.Location
	query.JobTimeout = opts.Timeout
	if cfg.QueryTimeout > 0 && (query.JobTimeout == 0 || cfg.QueryTimeout < query.JobTimeout) {
		query.JobTimeout = cfg.QueryTimeout
	}
	query.MaxBytesBilled = opts.MaxBytesBilled
	if cfg.MaxQueryBytes > 0 && (query.MaxBytesBilled == 0 || cfg.MaxQueryBytes < query.MaxBytesBilled) {
		query.MaxBytesBilled = cfg.MaxQueryBytes
	}
	names := make(map[string]bool, len(opts.Params))
	for _, p := range opts.Params {
		key := strings.ToLower(p.Name)
		if key == "" || names[key] {
			return serr.New(serr.InvalidArgument, "query", "each parameter must have a distinct name")
		}
		names[key] = true
		kind, ok := scalarTypes[p.Type]
		if !ok {
			return serr.New(serr.InvalidArgument, "query", "parameter must have a scalar type")
		}
		value := &bq.QueryParameterValue{Type: bq.StandardSQLDataType{TypeKind: kind}, Value: p.Value}
		if p.IsNull {
			value.Value = bq.NullString{}
		}
		query.Parameters = append(query.Parameters, bq.QueryParameter{Name: p.Name, Value: value})
	}
	return nil
}

func (d *driver) Query(ctx context.Context, sql string, opts backend.QueryOptions) (*backend.QueryResult, error) {
	if strings.TrimSpace(sql) == "" {
		return nil, serr.New(serr.InvalidArgument, "query", "SQL is required")
	}
	query := d.client.Query(sql)
	if err := configureQuery(query, d.cfg, opts); err != nil {
		return nil, err
	}
	var cancel context.CancelFunc
	if query.JobTimeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, query.JobTimeout)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	result, err := executeQuery(ctx, query, cancel)
	if err != nil || result.Batches == nil {
		cancel()
	}
	return result, err
}

func executeQuery(ctx context.Context, query *bq.Query, cancel context.CancelFunc) (*backend.QueryResult, error) {
	job, err := query.Run(ctx)
	if err != nil {
		return nil, normalize("query", err)
	}
	status := job.LastStatus()
	if !query.DryRun {
		status, err = job.Wait(ctx)
		if err != nil {
			return nil, normalize("wait for query", err)
		}
	}
	if status == nil {
		return nil, serr.New(serr.Internal, "query", "BigQuery returned no job status")
	}
	if err := status.Err(); err != nil {
		return nil, normalize("query", err)
	}
	res := &backend.QueryResult{Job: jobFromStatus(job.ID(), status)}
	if query.DryRun {
		if status.Statistics != nil {
			if stats, ok := status.Statistics.Details.(*bq.QueryStatistics); ok {
				res.Schema = columns(stats.Schema)
			}
		}
		return res, nil
	}
	rows, err := job.Read(ctx)
	if err != nil {
		return nil, normalize("read query", err)
	}
	if len(rows.Schema) == 0 {
		return res, nil
	}
	arrow, err := rows.ArrowIterator()
	if err != nil {
		return nil, serr.Wrap(serr.PreconditionFailed, "open Arrow stream", err)
	}
	res.Schema = columns(rows.Schema)
	res.ArrowSchema = arrow.SerializedArrowSchema()
	res.Batches = &arrowBatches{it: arrow, cancel: cancel}
	return res, nil
}

type arrowBatches struct {
	it     bq.ArrowIterator
	cancel context.CancelFunc
}

func (b *arrowBatches) Next() ([]byte, error) {
	record, err := b.it.Next()
	if errors.Is(err, iterator.Done) {
		return nil, io.EOF
	}
	if err != nil {
		return nil, normalize("read Arrow batch", err)
	}
	return record.Data, nil
}

func (b *arrowBatches) Close() error {
	b.cancel()
	return nil
}

func jobFromStatus(id string, s *bq.JobStatus) backend.Job {
	job := backend.Job{ID: id, State: backend.JobPending}
	switch s.State {
	case bq.Running:
		job.State = backend.JobRunning
	case bq.Done:
		job.State = backend.JobDone
	}
	if err := s.Err(); err != nil {
		job.State = backend.JobFailed
		job.Error = err.Error()
		var providerErr *bq.Error
		if errors.As(err, &providerErr) && providerErr.Reason == "stopped" {
			job.State = backend.JobCancelled
		}
	}
	if stats := s.Statistics; stats != nil {
		job.Created, job.Started, job.Ended = stats.CreationTime, stats.StartTime, stats.EndTime
		job.Stats.BytesScanned = stats.TotalBytesProcessed
		job.Stats.SlotMillis = stats.TotalSlotDuration.Milliseconds()
		if q, ok := stats.Details.(*bq.QueryStatistics); ok {
			job.Stats.BytesScanned = q.TotalBytesProcessed
			job.Stats.BytesBilled = q.TotalBytesBilled
			job.Stats.RowsAffected = q.NumDMLAffectedRows
			job.Stats.SlotMillis = q.SlotMillis
			job.Stats.CacheHit = q.CacheHit
		}
	}
	return job
}

func (d *driver) lookupJob(ctx context.Context, id string) (*bq.Job, error) {
	if id == "" {
		return nil, serr.New(serr.InvalidArgument, "get job", "job ID required")
	}
	job, err := d.client.JobFromIDLocation(ctx, id, d.cfg.Location)
	if err != nil {
		return nil, normalize("get job", err)
	}
	return job, nil
}

func (d *driver) GetJob(ctx context.Context, id string) (*backend.Job, error) {
	job, err := d.lookupJob(ctx, id)
	if err != nil {
		return nil, err
	}
	if job.LastStatus() == nil {
		return nil, serr.New(serr.Internal, "get job", "BigQuery returned no job status")
	}
	out := jobFromStatus(id, job.LastStatus())
	return &out, nil
}

func (d *driver) CancelJob(ctx context.Context, id string) error {
	job, err := d.lookupJob(ctx, id)
	if err != nil {
		return err
	}
	return normalize("cancel job", job.Cancel(ctx))
}
