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

package bigquery

import (
	"math/big"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/decimal256"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

func arrowDecimalColumn(t testing.TB, typ FieldType, scale int32, unscaled string) arrow.Array {
	t.Helper()
	n, ok := new(big.Int).SetString(unscaled, 10)
	if !ok {
		t.Fatal("invalid test value", unscaled)
	}
	var col arrow.Array
	if typ == NumericFieldType {
		b := array.NewDecimal128Builder(memory.DefaultAllocator, &arrow.Decimal128Type{Precision: NumericPrecisionDigits, Scale: scale})
		defer b.Release()
		b.Append(decimal128.FromBigInt(n))
		col = b.NewDecimal128Array()
	} else {
		b := array.NewDecimal256Builder(memory.DefaultAllocator, &arrow.Decimal256Type{Precision: BigNumericPrecisionDigits, Scale: scale})
		defer b.Release()
		b.Append(decimal256.FromBigInt(n))
		col = b.NewDecimal256Array()
	}
	t.Cleanup(col.Release)
	return col
}

func TestConvertArrowDecimal(t *testing.T) {
	for _, tc := range []struct {
		typ      FieldType
		scale    int32
		unscaled string
		want     string
	}{
		{NumericFieldType, 9, "-123456789123456789", "-123456789.123456789"},
		{NumericFieldType, 9, "1", "0.000000001"},
		{NumericFieldType, 0, "0", "0"},
		{NumericFieldType, 2, "1200", "12"},
		{BigNumericFieldType, 38, "-12345678901234567890123456789012345678901234567890", "-123456789012.34567890123456789012345678901234567890"},
		{BigNumericFieldType, 38, "1", "0.00000000000000000000000000000000000001"},
		{BigNumericFieldType, -2, "-17", "-1700"},
	} {
		col := arrowDecimalColumn(t, tc.typ, tc.scale, tc.unscaled)
		got, err := convertArrowValue(col, 0, col.DataType(), &FieldSchema{Type: tc.typ})
		if err != nil {
			t.Fatal(err)
		}
		want, ok := new(big.Rat).SetString(tc.want)
		if !ok || got.(*big.Rat).Cmp(want) != 0 {
			t.Errorf("%s with scale %d: got %v, want %s", tc.unscaled, tc.scale, got, tc.want)
		}
	}
}

func BenchmarkConvertArrowDecimal(b *testing.B) {
	for _, tc := range []struct {
		typ      FieldType
		scale    int32
		unscaled string
	}{
		{NumericFieldType, 9, "-123456789123456789"},
		{BigNumericFieldType, 38, "-12345678901234567890123456789012345678901234567890"},
	} {
		b.Run(string(tc.typ), func(b *testing.B) {
			col := arrowDecimalColumn(b, tc.typ, tc.scale, tc.unscaled)
			fs := &FieldSchema{Type: tc.typ}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := convertArrowValue(col, 0, col.DataType(), fs); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
