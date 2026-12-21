// Copyright 2023-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//go:build !wasm

package programs

/*
#cgo CFLAGS: -g -I../../target/include/
#cgo LDFLAGS: ${SRCDIR}/../../target/lib/libstylus.a -ldl -lm
#include "arbitrator.h"

typedef uint16_t u16;
typedef uint32_t u32;
typedef uint64_t u64;
typedef size_t usize;

void handleReqImpl(usize api, u32 req_type, RustSlice *data, u64 *out_cost, GoSliceData *out_result, GoSliceData *out_raw_data);
void handleReqWrap(usize api, u32 req_type, RustSlice *data, u64 *out_cost, GoSliceData *out_result, GoSliceData *out_raw_data) {
    return handleReqImpl(api, req_type, data, out_cost, out_result, out_raw_data);
}
*/
import "C"

import (
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/vm"

	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/arbutil"
)

var apiObjects sync.Map
var apiIds atomic.Uintptr // atomic and sequential

type NativeApi struct {
	handler      RequestHandler
	cNative      C.NativeRequestHandler
	pinner       runtime.Pinner
	handlerPanic *any
}

func newApi(
	evm *vm.EVM,
	tracingInfo *util.TracingInfo,
	scope *vm.ScopeContext,
	memoryModel *MemoryModel,
	runCtx *core.MessageRunContext,
	stylusParams *StylusParams,
) NativeApi {
	handler := newApiClosures(evm, tracingInfo, scope, memoryModel, runCtx, stylusParams)
	apiId := apiIds.Add(1)
	id := usize(apiId)
	api := NativeApi{
		handler: handler,
		cNative: C.NativeRequestHandler{
			handle_request_fptr: (*[0]byte)(C.handleReqWrap),
			id:                  id,
		},
		pinner:       runtime.Pinner{},
		handlerPanic: new(any),
	}
	api.pinner.Pin(&api)
	apiObjects.Store(apiId, api)
	return api
}

func getApi(id usize) NativeApi {
	any, ok := apiObjects.Load(uintptr(id))
	if !ok {
		panic("failed to load stylus Go API id: " + strconv.Itoa(int(id)))
	}
	api, ok := any.(NativeApi)
	if !ok {
		panic("wrong type for stylus Go API id: " + strconv.Itoa(int(id)))
	}
	return api
}

// Free the API object, and any saved request payloads.
func (api *NativeApi) drop() {
	api.pinner.Unpin()
	apiObjects.Delete(uintptr(api.cNative.id))
}

// Every Rust reader of a response rejects or ignores 0xff without panicking.
func (api *NativeApi) writeAbortResponse(costPtr *u64, response *C.GoSliceData, rawData *C.GoSliceData) {
	*costPtr = 0
	api.pinAndRef([]byte{0xff}, response)
	api.pinAndRef(nil, rawData)
}

// Pins a slice until program exit during the call to `drop`.
func (api *NativeApi) pinAndRef(data []byte, goSlice *C.GoSliceData) {
	if len(data) > 0 {
		dataPointer := arbutil.SliceToPointer(data)
		api.pinner.Pin(dataPointer)
		goSlice.ptr = (*u8)(dataPointer)
	} else {
		goSlice.ptr = (*u8)(nil)
	}
	goSlice.len = usize(len(data))
}
