package bigquery

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	pb "cloud.google.com/go/bigquery/storage/apiv1/storagepb"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	"github.com/codefly-dev/service-warehouse/internal/backend"
	"github.com/codefly-dev/service-warehouse/internal/serr"
	"google.golang.org/grpc/status"
)

// unpack accepts either a header schema plus an IPC batch or a self-describing
// first batch. BigQuery expects separate encapsulated IPC messages.
func unpack(schema, data []byte) ([]byte, []byte, int64, error) {
	if len(schema) == 0 {
		src := bytes.NewReader(data)
		r := ipc.NewMessageReader(src)
		defer r.Release()
		msg, err := r.Message()
		if err != nil {
			return nil, nil, 0, err
		}
		if msg.Type() != ipc.MessageSchema {
			return nil, nil, 0, errors.New("expected an IPC schema")
		}
		n := len(data) - src.Len()
		schema, data = data[:n], data[n:]
	}
	src := bytes.NewReader(data)
	r, err := ipc.NewReader(io.MultiReader(bytes.NewReader(schema), src))
	if err != nil {
		return nil, nil, 0, err
	}
	defer r.Release()
	if !r.Next() {
		if r.Err() != nil {
			return nil, nil, 0, r.Err()
		}
		return nil, nil, 0, errors.New("expected an IPC record batch")
	}
	n := r.RecordBatch().NumRows()
	end := len(data) - src.Len()
	if r.Next() {
		return nil, nil, 0, errors.New("expected one IPC record batch")
	}
	if r.Err() != nil {
		return nil, nil, 0, r.Err()
	}
	return schema, data[:end], n, nil
}

func (d *driver) InsertRows(ctx context.Context, ref backend.TableRef, schema []byte, batches backend.BatchReader) (*backend.InsertResult, error) {
	t := d.table(ref)
	for _, id := range []string{t.ProjectID, t.DatasetID, t.TableID} {
		if id == "" || strings.Contains(id, "/") {
			return nil, serr.New(serr.InvalidArgument, "insert", "invalid table reference")
		}
	}
	name := fmt.Sprintf("projects/%s/datasets/%s/tables/%s/streams/_default", t.ProjectID, t.DatasetID, t.TableID)
	stream, err := d.writer.AppendRows(ctx)
	if err != nil {
		return nil, normalize("append", err)
	}
	defer stream.CloseSend()
	out := &backend.InsertResult{}
	var offset int64
	for {
		data, err := batches.Next()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		var n int64
		schema, data, n, err = unpack(schema, data)
		if err != nil {
			return nil, serr.Wrap(serr.InvalidArgument, "insert", err)
		}
		rows := &pb.AppendRowsRequest_ArrowData{Rows: &pb.ArrowRecordBatch{SerializedRecordBatch: data}}
		req := &pb.AppendRowsRequest{Rows: &pb.AppendRowsRequest_ArrowRows{ArrowRows: rows}}
		if offset == 0 {
			req.WriteStream = name
			rows.WriterSchema = &pb.ArrowSchema{SerializedSchema: schema}
		}
		if err := stream.Send(req); err != nil {
			return nil, normalize("append", err)
		}
		resp, err := stream.Recv()
		if err != nil {
			return nil, normalize("append", err)
		}
		if failure := resp.GetError(); failure != nil {
			// A rejected AppendRows request commits none of its rows.
			if len(resp.GetRowErrors()) == 0 {
				return nil, normalize("append", status.ErrorProto(failure))
			}
			for i := int64(0); i < n; i++ {
				out.Errors = append(out.Errors, backend.RowError{RowIndex: offset + i, Error: "batch rejected"})
			}
		} else if resp.GetAppendResult() == nil {
			return nil, serr.New(serr.Internal, "append", "missing append acknowledgement")
		} else {
			out.RowsInserted += n
		}
		offset += n
	}
}
