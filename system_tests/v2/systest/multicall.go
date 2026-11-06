// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"encoding/binary"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"

	"github.com/offchainlabs/nitro/util/arbmath"
)

// ArgsForMulticall encodes one call action for the multicall test program.
func ArgsForMulticall(opcode vm.OpCode, address common.Address, value *big.Int, calldata []byte) []byte {
	kinds := map[vm.OpCode]byte{vm.CALL: 0x00, vm.DELEGATECALL: 0x01, vm.STATICCALL: 0x02}

	args := []byte{0x01}
	length := 21 + len(calldata)
	if opcode == vm.CALL {
		length += 32
	}
	// #nosec G115
	args = append(args, arbmath.Uint32ToBytes(uint32(length))...)
	args = append(args, kinds[opcode])
	if opcode == vm.CALL {
		if value == nil {
			value = common.Big0
		}
		args = append(args, common.BigToHash(value).Bytes()...)
	}
	args = append(args, address.Bytes()...)
	return append(args, calldata...)
}

func MulticallEmptyArgs() []byte {
	return []byte{0} // number of actions
}

func MulticallAppend(calls []byte, opcode vm.OpCode, address common.Address, inner []byte) []byte {
	calls[0] += 1
	return append(calls, ArgsForMulticall(opcode, address, nil, inner)[1:]...)
}

func MulticallAppendStore(args []byte, key, value common.Hash, emitLog bool, notFlush bool) []byte {
	var action byte = 0x10
	if emitLog {
		action |= 0x08
	}
	if notFlush {
		action |= 0x02
	}
	args[0] += 1
	args = binary.BigEndian.AppendUint32(args, 1+64) // length
	args = append(args, action)
	args = append(args, key.Bytes()...)
	return append(args, value.Bytes()...)
}

func MulticallAppendLoad(args []byte, key common.Hash, emitLog bool) []byte {
	var action byte = 0x11
	if emitLog {
		action |= 0x08
	}
	args[0] += 1
	args = binary.BigEndian.AppendUint32(args, 1+32) // length
	args = append(args, action)
	return append(args, key.Bytes()...)
}

func MulticallAppendClearCache(args []byte) []byte {
	args[0] += 1
	args = binary.BigEndian.AppendUint32(args, 1) // length
	return append(args, 0x20)
}
