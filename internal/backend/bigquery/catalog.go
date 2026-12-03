package bigquery

import (
	bq "cloud.google.com/go/bigquery"
	"context"
	"fmt"
	"github.com/codefly-dev/service-warehouse/internal/backend"
	"github.com/codefly-dev/service-warehouse/internal/serr"
	"google.golang.org/api/iterator"
)

var portable = map[bq.FieldType]backend.ColumnType{
	bq.StringFieldType: backend.TypeString, bq.BytesFieldType: backend.TypeBytes, bq.IntegerFieldType: backend.TypeInt64, bq.FloatFieldType: backend.TypeFloat64, bq.BooleanFieldType: backend.TypeBool, bq.TimestampFieldType: backend.TypeTimestampTZ, bq.DateTimeFieldType: backend.TypeTimestamp, bq.DateFieldType: backend.TypeDate, bq.TimeFieldType: backend.TypeTime, bq.NumericFieldType: backend.TypeNumeric, bq.BigNumericFieldType: backend.TypeNumeric, bq.RecordFieldType: backend.TypeStruct, bq.GeographyFieldType: backend.TypeGeography, bq.JSONFieldType: backend.TypeJSON, bq.IntervalFieldType: backend.TypeInterval,
}

func columns(s bq.Schema) []backend.Column {
	var out []backend.Column
	for _, f := range s {
		c := backend.Column{Name: f.Name, Type: portable[f.Type], NativeType: string(f.Type), Nullable: !f.Required, Description: f.Description, Precision: int32(f.Precision), Scale: int32(f.Scale), Fields: columns(f.Schema)}
		if f.Repeated {
			element := c
			c.Type = backend.TypeArray
			c.Nullable = false
			c.Fields = []backend.Column{element}
		}
		out = append(out, c)
	}
	return out
}
func fields(cs []backend.Column) (bq.Schema, error) {
	var result bq.Schema
	for _, c := range cs {
		elem := c
		repeated := c.Type == backend.TypeArray
		if repeated {
			if len(c.Fields) != 1 {
				return nil, fmt.Errorf("%s: expected one array element type", c.Name)
			}
			elem = c.Fields[0]
		}
		typ := bq.FieldType(elem.NativeType)
		if typ == "" {
			for k, v := range portable {
				if elem.Type == v && k != bq.BigNumericFieldType {
					typ = k
					break
				}
			}
		}
		if mapped, ok := portable[typ]; !ok || mapped != elem.Type {
			return nil, fmt.Errorf("%s: unsupported field type", c.Name)
		}
		sub, err := fields(elem.Fields)
		if err != nil {
			return nil, err
		}
		result = append(result, &bq.FieldSchema{Name: c.Name, Type: typ, Required: !repeated && !c.Nullable, Repeated: repeated, Schema: sub, Description: c.Description, Precision: int64(elem.Precision), Scale: int64(elem.Scale)})
	}
	return result, nil
}
func (d *driver) dataset(name string) *bq.Dataset {
	if name == "" {
		name = d.cfg.DefaultDataset
	}
	return d.client.Dataset(name)
}
func (d *driver) table(ref backend.TableRef) *bq.Table {
	return d.dataset(ref.Dataset).Table(ref.Table)
}
func pageSize(n int32) int {
	if n == 0 {
		return 100
	}
	return int(n)
}
func (d *driver) ListDatasets(ctx context.Context, o backend.ListDatasetsOptions) (*backend.ListDatasetsResult, error) {
	if o.Limit < 0 {
		return nil, serr.New(serr.InvalidArgument, "list datasets", "negative limit")
	}
	var ds []*bq.Dataset
	token, err := iterator.NewPager(d.client.Datasets(ctx), pageSize(o.Limit), o.PageToken).NextPage(&ds)
	if err != nil {
		return nil, normalize("list datasets", err)
	}
	out := &backend.ListDatasetsResult{NextPageToken: token}
	for _, v := range ds {
		out.Datasets = append(out.Datasets, backend.Dataset{Name: v.DatasetID})
	}
	return out, nil
}
func (d *driver) ListTables(ctx context.Context, o backend.ListTablesOptions) (*backend.ListTablesResult, error) {
	if o.Limit < 0 {
		return nil, serr.New(serr.InvalidArgument, "list tables", "negative limit")
	}
	var ts []*bq.Table
	token, err := iterator.NewPager(d.dataset(o.Dataset).Tables(ctx), pageSize(o.Limit), o.PageToken).NextPage(&ts)
	if err != nil {
		return nil, normalize("list tables", err)
	}
	out := &backend.ListTablesResult{NextPageToken: token}
	for _, t := range ts {
		schema, err := d.GetTable(ctx, backend.TableRef{Dataset: t.DatasetID, Table: t.TableID})
		if err != nil {
			return nil, err
		}
		out.Tables = append(out.Tables, schema.Info)
	}
	return out, nil
}
func (d *driver) GetTable(ctx context.Context, ref backend.TableRef) (*backend.TableSchema, error) {
	t := d.table(ref)
	m, err := t.Metadata(ctx)
	if err != nil {
		return nil, normalize("get table", err)
	}
	kinds := map[bq.TableType]backend.TableKind{bq.RegularTable: backend.KindTable, bq.ViewTable: backend.KindView, bq.MaterializedView: backend.KindMaterializedView, bq.ExternalTable: backend.KindExternal}
	ref.Dataset = t.DatasetID
	out := &backend.TableSchema{Info: backend.TableInfo{Ref: ref, Kind: kinds[m.Type], NumBytes: m.NumBytes, NumRows: int64(m.NumRows), Created: m.CreationTime, Modified: m.LastModifiedTime}, Columns: columns(m.Schema)}
	if m.Clustering != nil {
		out.ClusterBy = m.Clustering.Fields
	}
	if m.TimePartitioning != nil {
		out.PartitionBy = []string{m.TimePartitioning.Field}
	}
	if m.RangePartitioning != nil {
		out.PartitionBy = []string{m.RangePartitioning.Field}
	}
	return out, nil
}
func (d *driver) CreateDataset(ctx context.Context, name string, o backend.CreateDatasetOptions) (*backend.Dataset, error) {
	ds := d.client.Dataset(name)
	loc := o.Location
	if loc == "" {
		loc = d.cfg.Location
	}
	err := normalize("create dataset", ds.Create(ctx, &bq.DatasetMetadata{Location: loc, Description: o.Description, Labels: o.Labels}))
	if err != nil && !(o.IfNotExists && serr.Is(err, serr.AlreadyExists)) {
		return nil, err
	}
	m, e := ds.Metadata(ctx)
	if e != nil {
		return nil, normalize("get dataset", e)
	}
	return &backend.Dataset{Name: name, Location: m.Location, Labels: m.Labels, Description: m.Description}, nil
}
func (d *driver) DropDataset(ctx context.Context, name string, o backend.DropDatasetOptions) error {
	ds := d.client.Dataset(name)
	var err error
	if o.Cascade {
		err = ds.DeleteWithContents(ctx)
	} else {
		err = ds.Delete(ctx)
	}
	return dropError(err, o.IfExists)
}
func dropError(err error, ifExists bool) error {
	err = normalize("drop", err)
	if ifExists && serr.Is(err, serr.NotFound) {
		return nil
	}
	return err
}
func (d *driver) DropTable(ctx context.Context, ref backend.TableRef, o backend.DropTableOptions) error {
	return dropError(d.table(ref).Delete(ctx), o.IfExists)
}
func (d *driver) CreateTable(ctx context.Context, ref backend.TableRef, o backend.CreateTableOptions) (*backend.TableSchema, error) {
	if o.AsSelect != "" {
		return nil, serr.New(serr.Unsupported, "create table", "CTAS via CreateTable is unavailable")
	}
	schema, err := fields(o.Columns)
	if err != nil {
		return nil, serr.Wrap(serr.InvalidArgument, "create table", err)
	}
	m := &bq.TableMetadata{Schema: schema}
	if len(o.PartitionBy) > 1 {
		return nil, serr.New(serr.InvalidArgument, "create table", "expected one time partition field")
	}
	if len(o.PartitionBy) == 1 {
		m.TimePartitioning = &bq.TimePartitioning{Field: o.PartitionBy[0]}
	}
	if len(o.ClusterBy) > 0 {
		m.Clustering = &bq.Clustering{Fields: o.ClusterBy}
	}
	err = normalize("create table", d.table(ref).Create(ctx, m))
	if err != nil && !(o.IfNotExists && serr.Is(err, serr.AlreadyExists)) {
		return nil, err
	}
	return d.GetTable(ctx, ref)
}
