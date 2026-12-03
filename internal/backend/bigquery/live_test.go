package bigquery

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	"github.com/apache/arrow-go/v18/arrow/memory"
	wh "github.com/codefly-dev/service-warehouse/gen/codefly/warehouse/v0"
	"github.com/codefly-dev/service-warehouse/internal/backend"
	"github.com/codefly-dev/service-warehouse/internal/server"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

// TestLiveBigQueryRoundTrip exercises the public RPC through the Google SDK.
// It operates only in an explicitly selected existing dataset, creates one
// uniquely named table, and removes it on exit.
func TestLiveBigQueryRoundTrip(t *testing.T) {
	project := os.Getenv("SWH_TEST_BIGQUERY_PROJECT")
	dataset := os.Getenv("SWH_TEST_BIGQUERY_DATASET")
	if project == "" && dataset == "" {
		t.Skip("live test requires SWH_TEST_BIGQUERY_PROJECT and SWH_TEST_BIGQUERY_DATASET")
	}
	require.NotEmpty(t, project)
	require.NotEmpty(t, dataset)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	driver, err := backend.Open(ctx, backend.Config{Kind: "bigquery", Database: project, DefaultDataset: dataset, Location: os.Getenv("SWH_TEST_BIGQUERY_LOCATION")})
	require.NoError(t, err)
	defer driver.Close()
	listener := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	wh.RegisterWarehouseServer(srv, server.New(driver))
	go srv.Serve(listener)
	defer srv.Stop()
	conn, err := grpc.NewClient("passthrough:///warehouse", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	require.NoError(t, err)
	defer conn.Close()
	client := wh.NewWarehouseClient(conn)
	var id [16]byte
	_, err = rand.Read(id[:])
	require.NoError(t, err)
	eventID := hex.EncodeToString(id[:])
	table := &wh.TableRef{Dataset: dataset, Table: "audit_validation_" + eventID}
	_, err = client.CreateTable(ctx, &wh.CreateTableRequest{Ref: table, Columns: []*wh.Column{{Name: "event_id", Type: wh.ColumnType_COLUMN_TYPE_STRING}}})
	require.NoError(t, err)
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		_, err := client.DropTable(cleanup, &wh.DropTableRequest{Ref: table})
		if err != nil {
			t.Errorf("cleanup %s.%s.%s: %v", project, dataset, table.Table, err)
		}
	}()
	schema := arrow.NewSchema([]arrow.Field{{Name: "event_id", Type: arrow.BinaryTypes.String}}, nil)
	builder := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer builder.Release()
	builder.Field(0).(*array.StringBuilder).Append(eventID)
	record := builder.NewRecordBatch()
	defer record.Release()
	var encoded bytes.Buffer
	writer := ipc.NewWriter(&encoded, ipc.WithSchema(schema))
	require.NoError(t, writer.Write(record))
	require.NoError(t, writer.Close())
	insert, err := client.InsertRows(ctx)
	require.NoError(t, err)
	require.NoError(t, insert.Send(&wh.InsertRowsRequest{Kind: &wh.InsertRowsRequest_Header{Header: &wh.InsertHeader{Table: table}}}))
	require.NoError(t, insert.Send(&wh.InsertRowsRequest{Kind: &wh.InsertRowsRequest_ArrowBatch{ArrowBatch: encoded.Bytes()}}))
	result, err := insert.CloseAndRecv()
	require.NoError(t, err)
	require.Empty(t, result.Errors)
	require.EqualValues(t, 1, result.RowsInserted)
	query, err := client.Query(ctx, &wh.QueryRequest{Sql: "SELECT event_id FROM " + table.Table + " WHERE event_id = @id", Params: []*wh.QueryParam{{Name: "id", Type: wh.ColumnType_COLUMN_TYPE_STRING, Value: eventID}}})
	require.NoError(t, err)
	header, err := query.Recv()
	require.NoError(t, err)
	var stream bytes.Buffer
	stream.Write(header.GetHeader().GetArrowIpcSchema())
	for {
		msg, err := query.Recv()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		stream.Write(msg.GetArrowBatch())
	}
	reader, err := ipc.NewReader(&stream)
	require.NoError(t, err)
	defer reader.Release()
	var ids []string
	for reader.Next() {
		values := reader.RecordBatch().Column(0).(*array.String)
		for i := 0; i < values.Len(); i++ {
			ids = append(ids, values.Value(i))
		}
	}
	require.NoError(t, reader.Err())
	require.Equal(t, []string{eventID}, ids)
}
