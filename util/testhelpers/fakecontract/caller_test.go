// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package fakecontract

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
)

func TestCaller_CallContract_ReturnsAnswerPackedWithABI(t *testing.T) {
	caller := NewCaller(t)
	caller.Answer(contractA, testMetaData, "owner", ownerA)

	out, err := caller.CallContract(context.Background(), callMsg(t, contractA, "owner"), nil)
	require.NoError(t, err)
	require.Equal(t, common.LeftPadBytes(ownerA.Bytes(), 32), out)
}

func TestCaller_CallContract_KeysAnswersByContractAddress(t *testing.T) {
	caller := NewCaller(t)
	caller.Answer(contractA, testMetaData, "owner", ownerA)
	caller.Answer(contractB, testMetaData, "owner", ownerB)

	out, err := caller.CallContract(context.Background(), callMsg(t, contractB, "owner"), nil)
	require.NoError(t, err)
	require.Equal(t, common.LeftPadBytes(ownerB.Bytes(), 32), out)
}

func TestCaller_CallContract_LaterAnswerReplacesEarlier(t *testing.T) {
	caller := NewCaller(t)
	caller.Answer(contractA, testMetaData, "owner", ownerA)
	caller.Answer(contractA, testMetaData, "owner", ownerB)

	out, err := caller.CallContract(context.Background(), callMsg(t, contractA, "owner"), nil)
	require.NoError(t, err)
	require.Equal(t, common.LeftPadBytes(ownerB.Bytes(), 32), out)
}

func TestCaller_CallContract_ReturnsFailError(t *testing.T) {
	caller := NewCaller(t)
	reverted := errors.New("execution reverted")
	caller.Fail(contractA, testMetaData, "owner", reverted)

	_, err := caller.CallContract(context.Background(), callMsg(t, contractA, "owner"), nil)
	require.ErrorIs(t, err, reverted)
}

func TestCaller_CallContract_FailsTestOnUnexpectedCall(t *testing.T) {
	ownerSelector := callMsg(t, contractA, "owner").Data
	for _, tc := range []struct {
		name string
		msg  ethereum.CallMsg
	}{
		{"unknown contract", callMsg(t, contractB, "owner")},
		{"unknown method", callMsg(t, contractA, "paused")},
		{"no contract address", ethereum.CallMsg{Data: ownerSelector}},
		{"truncated selector", ethereum.CallMsg{To: &contractA, Data: ownerSelector[:3]}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &errorRecorder{TB: t}
			caller := NewCaller(recorder)
			caller.Answer(contractA, testMetaData, "owner", ownerA)

			_, err := caller.CallContract(context.Background(), tc.msg, nil)
			require.ErrorIs(t, err, ErrUnexpectedCall)
			require.Len(t, recorder.errors, 1)
			require.ErrorIs(t, recorder.errors[0], ErrUnexpectedCall)
		})
	}
}

func TestCaller_CodeAt_ReturnsNonEmptyCode(t *testing.T) {
	code, err := NewCaller(t).CodeAt(context.Background(), contractA, nil)
	require.NoError(t, err)
	require.NotEmpty(t, code)
}

// Test fixtures

var (
	contractA = common.HexToAddress("0xa")
	contractB = common.HexToAddress("0xb")
	ownerA    = common.HexToAddress("0xa0")
	ownerB    = common.HexToAddress("0xb0")
)

var testMetaData = &bind.MetaData{
	ABI: `[
		{"type":"function","name":"owner","inputs":[],"outputs":[{"name":"","type":"address"}],"stateMutability":"view"},
		{"type":"function","name":"paused","inputs":[],"outputs":[{"name":"","type":"bool"}],"stateMutability":"view"}
	]`,
}

func callMsg(t *testing.T, contract common.Address, method string) ethereum.CallMsg {
	t.Helper()
	parsed, err := testMetaData.GetAbi()
	require.NoError(t, err)
	return ethereum.CallMsg{To: &contract, Data: parsed.Methods[method].ID}
}

// errorRecorder records the errors passed to Error in place of failing the test.
type errorRecorder struct {
	testing.TB
	errors []error
}

func (r *errorRecorder) Error(args ...any) {
	for _, arg := range args {
		err, ok := arg.(error)
		if !ok {
			err = fmt.Errorf("%v", arg)
		}
		r.errors = append(r.errors, err)
	}
}
