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

package firestore

import (
	"errors"
	"fmt"
	"reflect"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
)

// WindowField represents an aliased aggregate or window function that can be
// added by [Pipeline.AddWindowFields]. It is implemented by pointers to
// [AliasedAggregate] and [AliasedWindowFunction].
type WindowField interface {
	toWindowFieldProto() (alias string, val *pb.Value, err error)
	isWindowField()
}

// WindowFunction represents a window function evaluated over a window of
// documents in a [Pipeline.AddWindowFields] stage.
type WindowFunction interface {
	toProto() (*pb.Value, error)
	isWindowFunction()
	// As assigns an output field alias to the result of this window function.
	As(alias string) *AliasedWindowFunction
}

type baseWindowFunction struct {
	pbVal *pb.Value
	err   error
}

func (b *baseWindowFunction) toProto() (*pb.Value, error) {
	if b.err != nil {
		return nil, b.err
	}
	return b.pbVal, nil
}

func newOverWindowFunction(agg AggregateFunction, frame WindowFrame) WindowFunction {
	if isNilInterfaceValue(agg) {
		return &baseWindowFunction{err: errors.New("firestore: aggregate function cannot be nil")}
	}
	aggPb, err := agg.toProto()
	if err != nil {
		return &baseWindowFunction{err: err}
	}
	if isNilInterfaceValue(frame) {
		return &baseWindowFunction{err: errors.New("firestore: window frame cannot be nil")}
	}
	frameKey, framePb, err := frame.toWindowFrameProto()
	if err != nil {
		return &baseWindowFunction{err: err}
	}
	return &baseWindowFunction{
		pbVal: &pb.Value{
			ValueType: &pb.Value_FunctionValue{
				FunctionValue: &pb.Function{
					Name: "over",
					Args: []*pb.Value{
						aggPb,
						{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{
							Fields: map[string]*pb.Value{frameKey: framePb},
						}}},
					},
				},
			},
		},
	}
}

func (b *baseWindowFunction) isWindowFunction() {}

func (b *baseWindowFunction) As(alias string) *AliasedWindowFunction {
	return &AliasedWindowFunction{fn: b, alias: alias}
}

var _ WindowFunction = (*baseWindowFunction)(nil)

// AliasedWindowFunction is an aliased [WindowFunction].
// It assigns an output field name to the result of a window function in
// [Pipeline.AddWindowFields].
type AliasedWindowFunction struct {
	fn    WindowFunction
	alias string
}

func (a *AliasedWindowFunction) isWindowField() {}

func (a *AliasedWindowFunction) toWindowFieldProto() (string, *pb.Value, error) {
	if a == nil || isNilInterfaceValue(a.fn) {
		return "", nil, errors.New("firestore: aliased window function cannot be nil")
	}
	val, err := a.fn.toProto()
	if err != nil {
		return "", nil, fmt.Errorf("firestore: error converting window function for alias %q to proto: %w", a.alias, err)
	}
	return a.alias, val, nil
}

var _ WindowField = (*AliasedWindowFunction)(nil)

// Rank creates a window function that computes the 1-based rank of each
// document within its partition according to the window's sort order. Documents
// with equal sort values receive the same rank, and the following rank is
// skipped (for example, 1, 1, 3).
//
// The enclosing [Pipeline.AddWindowFields] stage must specify exactly one sort
// ordering via [WithAddWindowFieldsSort], and Rank cannot be combined with a
// stage-level [WithAddWindowFieldsFrame]. Sibling aggregates in the same stage
// may still specify their own frames with [AggregateFunction.Over].
//
// Example:
//
//	Rank().As("sales_rank")
func Rank() WindowFunction {
	return &baseWindowFunction{
		pbVal: &pb.Value{
			ValueType: &pb.Value_FunctionValue{
				FunctionValue: &pb.Function{
					Name: "rank",
				},
			},
		},
	}
}

// WindowBound represents a symbolic boundary keyword for a [WindowFrame].
type WindowBound string

const (
	// WindowBoundCurrent refers to the current document's position in a
	// [DocumentWindowFrame] (without automatically including peers with
	// equal sort values), or the current document's sort value in a
	// [RangeWindowFrame] (including all peers with equal sort values).
	WindowBoundCurrent WindowBound = "current"

	// WindowBoundUnbounded extends the frame boundary to the start of the
	// partition (when used as Preceding) or the end of the partition (when used
	// as Following).
	WindowBoundUnbounded WindowBound = "unbounded"
)

// WindowFrame defines the subset of documents within a partition evaluated
// relative to the current document in [Pipeline.AddWindowFields]. It is
// implemented by [DocumentWindowFrame] and [RangeWindowFrame].
type WindowFrame interface {
	toWindowFrameProto() (key string, val *pb.Value, err error)
	isWindowFrame()
}

// DocumentWindowFrame defines a document-count window frame relative to the
// current document's position within its partition.
//
// Both Preceding and Following are required. Each may be a [WindowBound]
// ([WindowBoundCurrent] or [WindowBoundUnbounded]), an integer offset (int,
// int8, int16, int32, int64, uint8, uint16, or uint32; must fit in a 32-bit
// signed integer), or an [Expression]. Raw strings are not accepted; use
// [WindowBound] for symbolic bounds. Only constant expressions (such as
// [ConstantOf]) are currently supported by the Firestore backend; dynamic
// expressions are rejected.
//
// Offsets are distances from the current document: the inclusive frame covers
// positions from (current - Preceding) through (current + Following). Positive
// Preceding looks backward and positive Following looks forward; negative
// offsets shift a bound to the opposite side of the current document. When
// neither bound is [WindowBoundUnbounded], Preceding + Following must be at
// least 0 (treating [WindowBoundCurrent] as 0).
//
// Unlike [RangeWindowFrame], [WindowBoundCurrent] refers only to the current
// document's position and does not automatically include peers with equal sort
// values. Sorting via [WithAddWindowFieldsSort] is optional; when omitted,
// documents are evaluated in the order they reach the stage.
//
// Example:
//
//	DocumentWindowFrame{
//		Preceding: 2,
//		Following: WindowBoundCurrent,
//	}
type DocumentWindowFrame struct {
	// Preceding is the required lower bound of the frame (distance before the
	// current document, [WindowBound], or [Expression]).
	Preceding any
	// Following is the required upper bound of the frame (distance after the
	// current document, [WindowBound], or [Expression]).
	Following any
}

func (DocumentWindowFrame) isWindowFrame() {}

func (f DocumentWindowFrame) toWindowFrameProto() (string, *pb.Value, error) {
	val, err := windowFrameToMapValue("DocumentWindowFrame", f.Preceding, f.Following, "", false)
	if err != nil {
		return "", nil, err
	}
	return "documents", val, nil
}

var _ WindowFrame = DocumentWindowFrame{}

// RangeWindowFrame defines a value-based or time-based window frame relative to
// the current document's sort value within its partition.
//
// Both Preceding and Following are required. Each may be a [WindowBound]
// ([WindowBoundCurrent] or [WindowBoundUnbounded]), a numeric offset (int,
// int8, int16, int32, int64, uint8, uint16, uint32, float32, or float64), or
// an [Expression]. Raw strings are not accepted; use [WindowBound] for symbolic
// bounds. Only constant expressions (such as [ConstantOf]) are currently
// supported by the Firestore backend; dynamic expressions are rejected. Without
// Unit, numeric offsets must be finite (not NaN or infinity). With Unit set,
// offsets must be whole numbers fitting in a 64-bit signed integer.
//
// Offsets are distances relative to the sort direction: for an ascending sort,
// the inclusive frame covers sort values from (current - Preceding) through
// (current + Following); for a descending sort, the direction reverses to cover
// values from (current + Preceding) down to (current - Following). Negative
// offsets shift a bound to the opposite side of the current value. When neither
// bound is [WindowBoundUnbounded], Preceding + Following must be at least 0
// (treating [WindowBoundCurrent] as 0).
//
// Unlike [DocumentWindowFrame], [WindowBoundCurrent] is peer-inclusive and
// includes every document with the same sort value as the current document.
//
// The enclosing [Pipeline.AddWindowFields] stage must specify at least one sort
// ordering via [WithAddWindowFieldsSort]. Frames with numeric or time offsets
// require a single sort ordering on a numeric field (when Unit is empty) or a
// timestamp field (when Unit is set). Setting Unit requires timestamp sort
// values even when both bounds are symbolic. Unitless frames using only
// [WindowBoundCurrent] and [WindowBoundUnbounded] support multiple sort
// orderings and non-numeric sort values.
//
// Example:
//
//	RangeWindowFrame{
//		Preceding: 12,
//		Following: WindowBoundCurrent,
//		Unit:      "hour",
//	}
type RangeWindowFrame struct {
	// Preceding is the required lower bound of the frame (distance backward in
	// sort order, [WindowBound], or [Expression]).
	Preceding any
	// Following is the required upper bound of the frame (distance forward in
	// sort order, [WindowBound], or [Expression]).
	Following any
	// Unit is an optional lowercase time unit for range frames over timestamp
	// sort values. Leave empty for numeric or unitless symbolic range frames.
	// Supported values are "microsecond", "millisecond", "second", "minute",
	// "hour", "day", "week", "month", "quarter", and "year". The value is
	// validated by the Firestore backend.
	Unit string
}

func (RangeWindowFrame) isWindowFrame() {}

func (f RangeWindowFrame) toWindowFrameProto() (string, *pb.Value, error) {
	val, err := windowFrameToMapValue("RangeWindowFrame", f.Preceding, f.Following, f.Unit, true)
	if err != nil {
		return "", nil, err
	}
	return "range", val, nil
}

var _ WindowFrame = RangeWindowFrame{}

func windowFrameToMapValue(frameName string, preceding, following any, unit string, allowFloat bool) (*pb.Value, error) {
	precedingPb, err := windowBoundToProto(frameName, "Preceding", preceding, allowFloat)
	if err != nil {
		return nil, err
	}
	followingPb, err := windowBoundToProto(frameName, "Following", following, allowFloat)
	if err != nil {
		return nil, err
	}
	fields := map[string]*pb.Value{
		"preceding": precedingPb,
		"following": followingPb,
	}
	if unit != "" {
		fields["unit"] = stringToProtoValue(unit)
	}
	return &pb.Value{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: fields}}}, nil
}

func windowBoundToProto(frameName, boundName string, bound any, allowFloat bool) (*pb.Value, error) {
	if bound == nil {
		return nil, fmt.Errorf("firestore: %s %s bound is required", frameName, boundName)
	}
	switch v := bound.(type) {
	case WindowBound:
		return stringToProtoValue(string(v)), nil
	case int, int8, int16, int32, int64, uint8, uint16, uint32:
		pbVal, _, err := toProtoValue(reflect.ValueOf(v))
		return pbVal, err
	case float32, float64:
		if allowFloat {
			pbVal, _, err := toProtoValue(reflect.ValueOf(v))
			return pbVal, err
		}
	case Expression:
		if isNilInterfaceValue(v) {
			return nil, fmt.Errorf("firestore: %s %s bound expression cannot be nil", frameName, boundName)
		}
		pbVal, err := v.toProto()
		if err != nil {
			return nil, fmt.Errorf("firestore: error converting %s %s bound to proto: %w", frameName, boundName, err)
		}
		return pbVal, nil
	}
	if allowFloat {
		return nil, fmt.Errorf("firestore: %s %s bound must be a WindowBound, int, int8, int16, int32, int64, uint8, uint16, uint32, float32, float64, or Expression, got %T", frameName, boundName, bound)
	}
	return nil, fmt.Errorf("firestore: %s %s bound must be a WindowBound, int, int8, int16, int32, int64, uint8, uint16, uint32, or Expression, got %T", frameName, boundName, bound)
}

// windowFieldsToMapValue converts a slice of WindowField items into a single
// protobuf MapValue, rejecting nil entries and duplicate aliases.
func windowFieldsToMapValue(fields []WindowField) (*pb.Value, error) {
	fieldsProto := make(map[string]*pb.Value, len(fields))
	for _, f := range fields {
		if isNilInterfaceValue(f) {
			return nil, errors.New("firestore: window field cannot be nil")
		}
		alias, protoVal, err := f.toWindowFieldProto()
		if err != nil {
			return nil, err
		}
		if _, exists := fieldsProto[alias]; exists {
			return nil, fmt.Errorf("firestore: duplicate alias %q in window fields", alias)
		}
		fieldsProto[alias] = protoVal
	}
	return &pb.Value{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: fieldsProto}}}, nil
}

// isNilInterfaceValue reports whether v is nil or holds a typed nil pointer.
func isNilInterfaceValue(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	return rv.Kind() == reflect.Pointer && rv.IsNil()
}
