// Copyright 2024-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbmath

import (
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/offchainlabs/nitro/bold/testing/casttest"
)

var benchResult int

func TestBisectionPoint(t *testing.T) {
	type bpTestCase struct {
		pre      uint64
		post     uint64
		expected uint64
	}

	errorTestCases := []bpTestCase{
		{12, 13, 0},
		{13, 9, 0},
	}
	for _, testCase := range errorTestCases {
		_, err := Bisect(testCase.pre, testCase.post)
		require.ErrorIs(t, err, ErrUnableToBisect, testCase)
	}
	testCases := []bpTestCase{
		{0, 2, 1},
		{1, 3, 2},
		{31, 33, 32},
		{32, 34, 33},
		{13, 15, 14},
		{0, 9, 8},
		{0, 13, 8},
		{0, 15, 8},
		{13, 17, 16},
		{13, 31, 16},
		{15, 31, 16},
	}
	for _, testCase := range testCases {
		res, err := Bisect(testCase.pre, testCase.post)
		require.NoError(t, err, testCase)
		require.Equal(t, testCase.expected, res)
	}
}

func TestUnsignedIntegerLog2Floor(t *testing.T) {
	type log2TestCase struct {
		input    uint64
		expected int
	}

	testCases := []log2TestCase{
		{input: 1, expected: 0},
		{input: 2, expected: 1},
		{input: 4, expected: 2},
		{input: 6, expected: 2},
		{input: 8, expected: 3},
		{input: 24601, expected: 14},
	}
	for _, tc := range testCases {
		t.Run(fmt.Sprintf("%d", tc.input), func(t *testing.T) {
			res := Log2Floor(tc.input)
			require.Equal(t, tc.expected, res)
		})
	}
}

func TestUnsignedIntegerLog2FloorPanicsOnZero(t *testing.T) {
	require.Panics(t, func() {
		Log2Floor(0)
	})
}

func FuzzUnsignedIntegerLog2Floor(f *testing.F) {
	testcases := []uint64{0, 2, 4, 6, 8}
	for _, tc := range testcases {
		f.Add(tc)
	}
	f.Fuzz(func(t *testing.T, input uint64) {
		if input == 0 {
			require.Panics(t, func() {
				Log2Floor(input)
			})
			t.Skip()
		}
		r := Log2Floor(input)
		fr := math.Log2(float64(input))
		require.Equal(t, int(math.Floor(fr)), r)
	})
}

func BenchmarkUnsignedIntegerLog2Floor(b *testing.B) {
	var r int
	for i := 1; i < b.N; i++ {
		r = Log2Floor(casttest.ToUint64(b, i))
	}
	benchResult = r
}

func BenchmarkMathLog2Floor(b *testing.B) {
	var r int
	for i := 1; i < b.N; i++ {
		r = int(math.Log2(float64(i)))
	}
	benchResult = r
}

func TestUnsignedIntegerLog2Ceil(t *testing.T) {
	type log2TestCase struct {
		input    uint64
		expected int
	}

	testCases := []log2TestCase{
		{input: 1, expected: 0},
		{input: 2, expected: 1},
		{input: 4, expected: 2},
		{input: 6, expected: 3},
		{input: 8, expected: 3},
		{input: 24601, expected: 15},
	}
	for _, tc := range testCases {
		t.Run(fmt.Sprintf("%d", tc.input), func(t *testing.T) {
			res := Log2Ceil(tc.input)
			require.Equal(t, tc.expected, res)
		})
	}
}

func TestUnsignedIntegerLog2CeilPanicsOnZero(t *testing.T) {
	require.Panics(t, func() {
		Log2Ceil(0)
	})
}

func FuzzUnsignedIntegerLog2Ceil(f *testing.F) {
	testcases := []uint64{0, 2, 4, 6, 8}
	for _, tc := range testcases {
		f.Add(tc)
	}
	f.Fuzz(func(t *testing.T, input uint64) {
		if input == 0 {
			require.Panics(t, func() {
				Log2Ceil(input)
			})
			t.Skip()
		}
		r := Log2Ceil(input)
		fr := math.Log2(float64(input))
		require.Equal(t, int(math.Ceil(fr)), r)
	})
}

func BenchmarkUnsignedIntegerLog2Ceil(b *testing.B) {
	var r int
	for i := 1; i < b.N; i++ {
		r = Log2Ceil(casttest.ToUint64(b, i))
	}
	benchResult = r
}

func BenchmarkMathLog2Ceil(b *testing.B) {
	var r int
	for i := 1; i < b.N; i++ {
		r = int(math.Ceil(math.Log2(float64(i))))
	}
	benchResult = r
}

func TestBisectOverflow(t *testing.T) {
	errorTestCases := []struct {
		pre  uint64
		post uint64
	}{
		{math.MaxUint64, math.MaxUint64},
		{math.MaxUint64 - 1, math.MaxUint64},
		{math.MaxUint64 - 1, 0},
		{math.MaxUint64, 1},
		{math.MaxUint64, 5},
	}
	for _, tc := range errorTestCases {
		res, err := Bisect(tc.pre, tc.post)
		if !errors.Is(err, ErrUnableToBisect) {
			t.Fatalf("Bisect(%d, %d) = (%d, %v), want ErrUnableToBisect", tc.pre, tc.post, res, err)
		}
	}
}
