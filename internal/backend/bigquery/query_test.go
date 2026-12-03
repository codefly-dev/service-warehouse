package bigquery

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	bq "cloud.google.com/go/bigquery"
	"github.com/codefly-dev/service-warehouse/internal/backend"
	"github.com/codefly-dev/service-warehouse/internal/serr"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
)

func TestDryRunUsesBoundParametersAndDeploymentLimits(t *testing.T) {
	requests := make(chan map[string]any, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var job map[string]any
		err := json.NewDecoder(r.Body).Decode(&job)
		if err != nil || r.Method != http.MethodPost {
			http.Error(w, "expected a job insert", http.StatusBadRequest)
			return
		}
		requests <- job
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"jobReference":{"projectId":"test-project","jobId":"dry","location":"EU"},"status":{"state":"DONE"},"configuration":{"dryRun":true,"query":{"query":"SELECT @id, @s"}},"statistics":{"query":{"totalBytesProcessed":"80","schema":{"fields":[{"name":"id","type":"INTEGER"}]}}}}`)
	}))
	defer srv.Close()
	ctx := context.Background()
	client, err := bq.NewClient(ctx, "test-project", option.WithEndpoint(srv.URL), option.WithoutAuthentication())
	require.NoError(t, err)
	defer client.Close()
	d := driver{client: client, cfg: backend.Config{Database: "test-project", DefaultDataset: "logs", Location: "EU", MaxQueryBytes: 100, QueryTimeout: time.Minute}}
	res, err := d.Query(ctx, "SELECT @id, @s", backend.QueryOptions{DryRun: true, MaxBytesBilled: 200, Timeout: time.Hour,
		Params: []backend.QueryParam{{Name: "id", Type: backend.TypeInt64, IsNull: true}, {Name: "s", Type: backend.TypeString, Value: ""}}})
	require.NoError(t, err)
	require.Nil(t, res.Batches)
	require.Equal(t, int64(80), res.Job.Stats.BytesScanned)
	require.Len(t, res.Schema, 1)
	require.Equal(t, backend.TypeInt64, res.Schema[0].Type)
	request := <-requests
	config := request["configuration"].(map[string]any)
	q := config["query"].(map[string]any)
	require.Equal(t, true, config["dryRun"])
	require.Equal(t, "60000", config["jobTimeoutMs"])
	require.Equal(t, "100", q["maximumBytesBilled"])
	require.Equal(t, map[string]any{"projectId": "test-project", "datasetId": "logs"}, q["defaultDataset"])
	require.Equal(t, []any{
		map[string]any{"name": "id", "parameterType": map[string]any{"type": "INT64"}, "parameterValue": map[string]any{"value": nil}},
		map[string]any{"name": "s", "parameterType": map[string]any{"type": "STRING"}, "parameterValue": map[string]any{"value": ""}},
	}, q["queryParameters"])
}

func TestQueryRejectsInvalidParameters(t *testing.T) {
	for _, params := range [][]backend.QueryParam{
		{{Name: "a", Type: backend.TypeStruct}},
		{{Name: "a", Type: backend.TypeString}, {Name: "A", Type: backend.TypeString}},
		{{Type: backend.TypeBool}},
	} {
		require.Equal(t, serr.InvalidArgument, serr.CodeOf(configureQuery(&bq.Query{}, backend.Config{}, backend.QueryOptions{Params: params})))
	}
}

type sampleArrow struct {
	bq.ArrowIterator
	next func() (*bq.ArrowRecordBatch, error)
}

func (s sampleArrow) Next() (*bq.ArrowRecordBatch, error) { return s.next() }

func TestArrowBatchForwardsDataWithoutRepeatingSchema(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	next := 0
	reader := arrowBatches{it: sampleArrow{next: func() (*bq.ArrowRecordBatch, error) {
		next++
		if next == 1 {
			return &bq.ArrowRecordBatch{Data: []byte("batch"), Schema: []byte("schema")}, nil
		}
		return nil, iterator.Done
	}}, cancel: cancel}
	got, err := reader.Next()
	require.NoError(t, err)
	require.Equal(t, []byte("batch"), got)
	_, err = reader.Next()
	require.ErrorIs(t, err, io.EOF)
	require.NoError(t, reader.Close())
	require.ErrorIs(t, ctx.Err(), context.Canceled)
}

func TestGetAndCancelRegionalJob(t *testing.T) {
	var cancelled atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("location") != "EU" {
			http.Error(w, "missing location", 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET":
			io.WriteString(w, `{"jobReference":{"jobId":"job1","projectId":"test-project","location":"EU"},"status":{"state":"DONE","errorResult":{"reason":"stopped","message":"cancelled"}}}`)
		case r.Method == "POST":
			cancelled.Store(true)
			io.WriteString(w, `{}`)
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	client, err := bq.NewClient(ctx, "test-project", option.WithEndpoint(srv.URL), option.WithoutAuthentication())
	require.NoError(t, err)
	defer client.Close()
	d := driver{client: client, cfg: backend.Config{Location: "EU"}}
	job, err := d.GetJob(ctx, "job1")
	require.NoError(t, err)
	require.Equal(t, backend.JobCancelled, job.State)
	require.NoError(t, d.CancelJob(ctx, "job1"))
	require.True(t, cancelled.Load())
}
