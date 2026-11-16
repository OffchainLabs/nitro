// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package fakecontract fakes contract calls for unit tests of code that reads
// contracts through generated bindings.
package fakecontract

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
)

var ErrUnexpectedCall = errors.New("unexpected contract call")

// Caller answers each contract call from results set by Answer or Fail, keyed
// by contract address and method selector. A call with no result fails the
// test, so a test also proves which calls are not made.
type Caller struct {
	t       testing.TB
	results map[callKey]result
}

var _ bind.ContractCaller = (*Caller)(nil)

func NewCaller(t testing.TB) *Caller {
	return &Caller{t: t, results: make(map[callKey]result)}
}

// Answer makes method on contract return outputs, packed with the method's
// ABI from meta. A later Answer or Fail for the same method replaces it.
func (c *Caller) Answer(contract common.Address, meta *bind.MetaData, method string, outputs ...any) {
	c.t.Helper()
	abiMethod := c.method(meta, method)
	packed, err := abiMethod.Outputs.Pack(outputs...)
	if err != nil {
		c.t.Fatalf("packing outputs of %s: %v", method, err)
	}
	c.results[callKey{contract, [4]byte(abiMethod.ID)}] = result{out: packed}
}

// Fail makes method on contract return err. A later Answer or Fail for the
// same method replaces it.
func (c *Caller) Fail(contract common.Address, meta *bind.MetaData, method string, err error) {
	c.t.Helper()
	c.results[callKey{contract, [4]byte(c.method(meta, method).ID)}] = result{err: err}
}

func (c *Caller) CallContract(_ context.Context, msg ethereum.CallMsg, _ *big.Int) ([]byte, error) {
	if msg.To == nil || len(msg.Data) < 4 {
		return nil, c.unexpected(fmt.Errorf("%w: to %v with data %x", ErrUnexpectedCall, msg.To, msg.Data))
	}
	r, ok := c.results[callKey{*msg.To, [4]byte(msg.Data[:4])}]
	if !ok {
		return nil, c.unexpected(fmt.Errorf("%w: to %v with selector %x", ErrUnexpectedCall, *msg.To, msg.Data[:4]))
	}
	return r.out, r.err
}

// CodeAt returns placeholder code for every address. The bindings check only
// that code is non-empty, and only when a call returns no data.
func (c *Caller) CodeAt(context.Context, common.Address, *big.Int) ([]byte, error) {
	return []byte{0x60}, nil
}

type callKey struct {
	contract common.Address
	selector [4]byte
}

type result struct {
	out []byte
	err error
}

func (c *Caller) method(meta *bind.MetaData, name string) abi.Method {
	c.t.Helper()
	parsed, err := meta.GetAbi()
	if err != nil {
		c.t.Fatalf("parsing ABI: %v", err)
	}
	m, ok := parsed.Methods[name]
	if !ok {
		c.t.Fatalf("ABI has no method %s", name)
	}
	return m
}

// unexpected reports err without stopping the test, since the call may run on
// a goroutine other than the test's.
func (c *Caller) unexpected(err error) error {
	c.t.Error(err)
	return err
}
