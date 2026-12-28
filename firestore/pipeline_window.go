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
}

func (b *baseWindowFunction) toProto() (*pb.Value, error) {
	return b.pbVal, nil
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
// window frame.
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
