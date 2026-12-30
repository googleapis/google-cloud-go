// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package stream

import (
	"slices"
	"time"

	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	proto3 "google.golang.org/protobuf/types/known/structpb"
)

var (
	// ErrEarlyReadEnd indicates the stream ended while a row or chunked value
	// was still incomplete.
	ErrEarlyReadEnd = status.Error(codes.FailedPrecondition, "read completed with active stream")
	// ErrChunkedEmptyRow indicates a chunked continuation arrived with no prior
	// buffered value to merge into.
	ErrChunkedEmptyRow = status.Error(codes.FailedPrecondition, "got invalid chunked PartialResultSet with empty Row")
	// ErrMissingRowType indicates PartialResultSet values arrived before any
	// non-empty ResultSetMetadata.RowType was observed.
	ErrMissingRowType = status.Error(codes.Internal, "missing row_type in PartialResultSet metadata")
)

// PartialResultSetDecoder assembles PartialResultSet values (including values
// split across chunked PartialResultSets) into complete row value slices.
type PartialResultSetDecoder struct {
	fields  []*sppb.StructType_Field
	vals    []*proto3.Value
	tx      *sppb.Transaction
	chunked bool
	ts      time.Time
}

// Fields returns the column definitions observed from ResultSetMetadata.
func (p *PartialResultSetDecoder) Fields() []*sppb.StructType_Field {
	return p.fields
}

// Timestamp returns the read timestamp extracted from the observed Transaction
// metadata, or the zero time if none was present.
func (p *PartialResultSetDecoder) Timestamp() time.Time {
	return p.ts
}

// Done reports whether no partial row or pending chunked value remains buffered.
func (p *PartialResultSetDecoder) Done() bool {
	return len(p.vals) == 0 && !p.chunked
}

// ObserveMetadata records the row type and transaction metadata from the first
// PartialResultSet that carries them.
func (p *PartialResultSetDecoder) ObserveMetadata(metadata *sppb.ResultSetMetadata) {
	if metadata == nil {
		return
	}
	if p.fields == nil && metadata.RowType != nil {
		p.fields = metadata.RowType.Fields
	}
	if p.tx == nil && metadata.Transaction != nil {
		p.tx = metadata.Transaction
		if p.tx.ReadTimestamp != nil {
			p.ts = time.Unix(p.tx.ReadTimestamp.Seconds, int64(p.tx.ReadTimestamp.Nanos))
		}
	}
}

// Add assembles r into complete row value slices. Complete rows that do not
// span chunk boundaries are sub-sliced directly from r.Values without copying.
func (p *PartialResultSetDecoder) Add(r *sppb.PartialResultSet) ([][]*proto3.Value, *sppb.ResultSetMetadata, error) {
	return p.AppendRows(nil, r)
}

// AppendRows appends complete row value slices assembled from r to dst.
// Complete rows that do not cross a PartialResultSet boundary alias r.Values
// directly (zero per-row allocation); rows assembled across a boundary receive
// a fresh slice so internal buffering does not alias yielded rows.
func (p *PartialResultSetDecoder) AppendRows(dst [][]*proto3.Value, r *sppb.PartialResultSet) ([][]*proto3.Value, *sppb.ResultSetMetadata, error) {
	p.ObserveMetadata(r.Metadata)
	values := r.Values
	if len(values) == 0 {
		return dst, r.Metadata, nil
	}
	numCols := len(p.fields)
	if numCols == 0 {
		return dst, r.Metadata, ErrMissingRowType
	}

	if p.chunked {
		p.chunked = false
		last := len(p.vals) - 1
		if last < 0 {
			return dst, nil, ErrChunkedEmptyRow
		}
		merged, err := MergeValues(p.vals[last], values[0])
		if err != nil {
			return dst, r.Metadata, err
		}
		p.vals[last] = merged
		values = values[1:]
		if len(p.vals) == numCols && (!r.ChunkedValue || len(values) > 0) {
			dst = append(dst, p.flushBufferedRow())
		}
	}

	// Finish any in-progress partial row carried over from the previous chunk.
	if len(p.vals) > 0 && len(values) > 0 {
		need := numCols - len(p.vals)
		if len(values) < need {
			p.vals = append(p.vals, values...)
			values = nil
		} else {
			p.vals = append(p.vals, values[:need]...)
			values = values[need:]
			if !r.ChunkedValue || len(values) > 0 {
				dst = append(dst, p.flushBufferedRow())
			}
		}
	}

	// Slice all remaining complete rows directly out of values without copying.
	if len(values) > 0 {
		safe := len(values)
		if r.ChunkedValue {
			safe--
		}
		completeRows := safe / numCols
		if completeRows > 0 {
			dst = slices.Grow(dst, completeRows)
			end := completeRows * numCols
			for i := 0; i < end; i += numCols {
				dst = append(dst, values[i:i+numCols:i+numCols])
			}
			values = values[end:]
		}
		if len(values) > 0 {
			if p.vals == nil {
				p.vals = make([]*proto3.Value, 0, numCols)
			}
			p.vals = append(p.vals, values...)
		}
	}

	if r.ChunkedValue {
		p.chunked = true
	}
	return dst, r.Metadata, nil
}

func (p *PartialResultSetDecoder) flushBufferedRow() []*proto3.Value {
	row := p.vals[:len(p.vals):len(p.vals)]
	p.vals = nil
	return row
}

// sameMergeableKind reports whether a and b are protobuf Values of the same
// mergeable kind (StringValue or ListValue).
func sameMergeableKind(a, b *proto3.Value) bool {
	if a == nil || b == nil {
		return false
	}
	switch a.Kind.(type) {
	case *proto3.Value_StringValue:
		_, ok := b.Kind.(*proto3.Value_StringValue)
		return ok
	case *proto3.Value_ListValue:
		_, ok := b.Kind.(*proto3.Value_ListValue)
		return ok
	default:
		return false
	}
}

func valueKind(v *proto3.Value) any {
	if v == nil {
		return nil
	}
	return v.Kind
}

func errIncompatibleMergeTypes(a, b *proto3.Value) error {
	return status.Errorf(codes.FailedPrecondition, "incompatible type in chunked PartialResultSet. expected (%T), got (%T)", valueKind(a), valueKind(b))
}

func errUnsupportedMergeType(a *proto3.Value) error {
	return status.Errorf(codes.FailedPrecondition, "unsupported type merge (%T)", valueKind(a))
}

// MergeValues combines two chunked protobuf Values (strings or lists) across
// PartialResultSet chunk boundaries. For list merges, MergeValues may mutate
// a.GetListValue().Values in place and may return a or b directly.
func MergeValues(a, b *proto3.Value) (*proto3.Value, error) {
	if a == nil {
		return nil, errUnsupportedMergeType(a)
	}
	switch t := a.Kind.(type) {
	case *proto3.Value_StringValue:
		if t == nil {
			return nil, errUnsupportedMergeType(a)
		}
		if b == nil {
			return nil, errIncompatibleMergeTypes(a, b)
		}
		s, ok := b.Kind.(*proto3.Value_StringValue)
		if !ok {
			return nil, errIncompatibleMergeTypes(a, b)
		}
		if s == nil {
			return nil, errUnsupportedMergeType(b)
		}
		return &proto3.Value{
			Kind: &proto3.Value_StringValue{StringValue: t.StringValue + s.StringValue},
		}, nil
	case *proto3.Value_ListValue:
		if t == nil {
			return nil, errUnsupportedMergeType(a)
		}
		if b == nil {
			return nil, errIncompatibleMergeTypes(a, b)
		}
		l, ok := b.Kind.(*proto3.Value_ListValue)
		if !ok {
			return nil, errIncompatibleMergeTypes(a, b)
		}
		if l == nil {
			return nil, errUnsupportedMergeType(b)
		}
		if l.ListValue == nil || len(l.ListValue.Values) <= 0 {
			return a, nil
		}
		if t.ListValue == nil || len(t.ListValue.Values) <= 0 {
			return b, nil
		}
		bVals := l.ListValue.Values
		if la := len(t.ListValue.Values) - 1; sameMergeableKind(t.ListValue.Values[la], bVals[0]) {
			// When the last item in a and the first item in b are the same
			// mergeable kind (String, List, or Struct encoded as List), merge
			// them before concatenating the remaining elements.
			merged, err := MergeValues(t.ListValue.Values[la], bVals[0])
			if err != nil {
				return nil, err
			}
			t.ListValue.Values[la] = merged
			bVals = bVals[1:]
		}
		return &proto3.Value{
			Kind: &proto3.Value_ListValue{
				ListValue: &proto3.ListValue{
					Values: append(t.ListValue.Values, bVals...),
				},
			},
		}, nil
	default:
		return nil, errUnsupportedMergeType(a)
	}
}
