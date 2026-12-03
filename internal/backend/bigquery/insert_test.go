package bigquery

import (
	"bytes"
	bq "cloud.google.com/go/bigquery"
	storage "cloud.google.com/go/bigquery/storage/apiv1"
	pb "cloud.google.com/go/bigquery/storage/apiv1/storagepb"
	"context"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/codefly-dev/service-warehouse/internal/backend"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"io"
	"net"
	"testing"
)

func TestInsertFrames(t *testing.T) {
	schema := arrow.NewSchema([]arrow.Field{{Name: "event", Type: arrow.BinaryTypes.String}}, nil)
	builder := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer builder.Release()
	builder.Field(0).(*array.StringBuilder).Append("event-id")
	record := builder.NewRecordBatch()
	defer record.Release()
	var encoded bytes.Buffer
	writer := ipc.NewWriter(&encoded, ipc.WithSchema(schema))
	require.NoError(t, writer.Write(record))
	require.NoError(t, writer.Close())
	header, batch, count, err := unpack(nil, encoded.Bytes())
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	_, again, count, err := unpack(header, batch)
	require.NoError(t, err)
	require.Equal(t, batch, again)
	require.EqualValues(t, 1, count)
	_, _, _, err = unpack(header, []byte("bad"))
	require.Error(t, err)
}

type batchList [][]byte

func (b *batchList) Next() ([]byte, error) {
	if len(*b) == 0 {
		return nil, io.EOF
	}
	next := (*b)[0]
	*b = (*b)[1:]
	return next, nil
}
func (b *batchList) Close() error { return nil }

type appendServer struct {
	pb.UnimplementedBigQueryWriteServer
	requests chan *pb.AppendRowsRequest
}

func (s *appendServer) AppendRows(stream pb.BigQueryWrite_AppendRowsServer) error {
	for {
		req, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		s.requests <- req
		err = stream.Send(&pb.AppendRowsResponse{Response: &pb.AppendRowsResponse_AppendResult_{AppendResult: &pb.AppendRowsResponse_AppendResult{}}})
		if err != nil {
			return err
		}
	}
}

func TestStorageWriteAPI(t *testing.T) {
	ctx := t.Context()
	listener := bufconn.Listen(1024 * 1024)
	srv := grpc.NewServer()
	fake := &appendServer{requests: make(chan *pb.AppendRowsRequest, 2)}
	pb.RegisterBigQueryWriteServer(srv, fake)
	go srv.Serve(listener)
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///test", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	require.NoError(t, err)
	defer conn.Close()
	writer, err := storage.NewBigQueryWriteClient(ctx, option.WithGRPCConn(conn))
	require.NoError(t, err)
	defer writer.Close()
	client, err := bq.NewClient(ctx, "test-project", option.WithoutAuthentication())
	require.NoError(t, err)
	defer client.Close()
	d := driver{writer: writer, client: client, cfg: backend.Config{DefaultDataset: "audit"}}
	schema := arrow.NewSchema([]arrow.Field{{Name: "id", Type: arrow.PrimitiveTypes.Int64}}, nil)
	rb := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer rb.Release()
	rb.Field(0).(*array.Int64Builder).Append(1)
	rec := rb.NewRecordBatch()
	defer rec.Release()
	var buf bytes.Buffer
	enc := ipc.NewWriter(&buf, ipc.WithSchema(schema))
	require.NoError(t, enc.Write(rec))
	require.NoError(t, enc.Close())
	header, batch, _, err := unpack(nil, buf.Bytes())
	require.NoError(t, err)
	inputs := batchList{batch, batch}
	result, err := d.InsertRows(ctx, backend.TableRef{Table: "events"}, header, &inputs)
	require.NoError(t, err)
	require.EqualValues(t, 2, result.RowsInserted)
	first := <-fake.requests
	require.Equal(t, "projects/test-project/datasets/audit/tables/events/streams/_default", first.WriteStream)
	require.Equal(t, header, first.GetArrowRows().WriterSchema.SerializedSchema)
	second := <-fake.requests
	require.Equal(t, batch, second.GetArrowRows().Rows.SerializedRecordBatch)
	require.Nil(t, second.GetArrowRows().WriterSchema)
}
