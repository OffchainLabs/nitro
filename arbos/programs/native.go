// Copyright 2022-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//go:build !wasm

package programs

/*
#cgo CFLAGS: -g -I../../target/include/
#cgo LDFLAGS: ${SRCDIR}/../../target/lib/libstylus.a -ldl -lm
#include "arbitrator.h"

typedef uint8_t u8;
typedef uint16_t u16;
typedef uint32_t u32;
typedef uint64_t u64;
typedef size_t usize;
*/
import "C"

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/burn"
	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/util/containers"
)

type u8 = C.uint8_t
type u16 = C.uint16_t
type u32 = C.uint32_t
type u64 = C.uint64_t
type usize = C.size_t
type cbool = C._Bool
type bytes20 = C.Bytes20
type bytes32 = C.Bytes32
type rustBytes = C.RustBytes
type rustSlice = C.RustSlice

// savedState captures the contract state before a Stylus call so it can be
// restored if the call hits a native stack overflow and needs to be retried
// with cranelift (at the original or doubled stack size, depending on whether
// this is the first overflow).
type savedState struct {
	gas       vm.GasBudget
	openPages uint16
	everPages uint16
	snapshot  int
}

// saveState captures a checkpoint of the contract gas, Stylus page counters,
// and a StateDB snapshot. Call restore() to revert to this checkpoint.
func saveState(scope *vm.ScopeContext, db vm.StateDB) savedState {
	openPages, everPages := db.GetStylusPages()
	return savedState{
		gas:       scope.Contract.Gas,
		openPages: openPages,
		everPages: everPages,
		snapshot:  db.Snapshot(),
	}
}

// restore reverts the StateDB to the saved snapshot and restores the contract
// gas and Stylus page counters. openWasmPages/everWasmPages are not journaled,
// so RevertToSnapshot alone does not restore them.
func (s *savedState) restore(scope *vm.ScopeContext, db vm.StateDB) {
	db.RevertToSnapshot(s.snapshot)
	scope.Contract.Gas = s.gas
	db.SetStylusPages(s.openPages, s.everPages)
}

// allowFallback controls whether compilation failures fall back to an alternative compiler.
// Set once at startup via SetAllowFallback; defaults to true (fallback enabled).
var allowFallback atomic.Bool

func init() {
	allowFallback.Store(true)
}

// SetAllowFallback configures whether to fall back to an alternative compiler on failure.
func SetAllowFallback(enabled bool) {
	allowFallback.Store(enabled)
	log.Info("Compiler fallback for Stylus compilation configured", "enabled", enabled)
}

// GetAllowFallback returns the current compiler fallback setting.
func GetAllowFallback() bool {
	return allowFallback.Load()
}

// nativeStackBaseline stores the stack size set at startup so that
// doubleNativeStackSize can double from a known baseline. A non-zero value
// means doubling is available; doubleNativeStackSize atomically CAS's it to 0
// to claim the one-time doubling. Zero means either not yet initialized or
// already doubled.
var nativeStackBaseline atomic.Uint64

// SetInitialNativeStackSize configures the Wasmer coroutine stack size and
// records it as the baseline for overflow recovery. Call once at node startup.
// Storing a non-zero baseline re-enables doubleNativeStackSize.
func SetInitialNativeStackSize(size uint64) {
	SetNativeStackSize(size)
	// Stacks pooled before the size change keep their old size, so drop them
	// the same way doubleNativeStackSize does.
	DrainStackPool()
	// Always capture the true Wasmer stack size (whether newly set or the
	// existing default when size == 0) so doubleNativeStackSize can
	// double from a real baseline.
	nativeStackBaseline.Store(GetNativeStackSize())
}

// doubleNativeStackSize doubles the process-wide Wasmer coroutine stack size
// from the configured baseline, capped at MaxNativeStackSize. The CAS on the
// baseline is performed after SetNativeStackSize and DrainStackPool, so that
// concurrent callers cannot observe a half-updated state. Only the goroutine
// that wins the CAS logs; all others are silent no-ops.
func doubleNativeStackSize() {
	baseStackSize := nativeStackBaseline.Load()
	if baseStackSize == 0 {
		// Zero means either not yet initialized (SetInitialNativeStackSize
		// was never called) or already doubled. Both cases correctly mean
		// "don't double": uninitialized has no baseline to double from,
		// and already-doubled must not double again.
		return
	}
	newStackSize := baseStackSize * 2
	if newStackSize > MaxNativeStackSize {
		newStackSize = MaxNativeStackSize
	}
	if newStackSize <= baseStackSize {
		return
	}
	SetNativeStackSize(newStackSize)
	DrainStackPool()
	if nativeStackBaseline.CompareAndSwap(baseStackSize, 0) {
		log.Warn("native stack overflow, doubled stack size",
			"newSize", newStackSize)
	}
}

// SetNativeStackSize configures the Wasmer coroutine stack size for Stylus execution.
// If size is 0, the existing default (1 MB) is kept.
// Does NOT update the configured baseline — use SetInitialNativeStackSize at startup.
func SetNativeStackSize(size uint64) {
	C.stylus_set_native_stack_size(u64(size))
}

// GetNativeStackSize returns the current process-wide default Wasmer coroutine stack size in bytes.
func GetNativeStackSize() uint64 {
	return uint64(C.stylus_get_native_stack_size())
}

// WasmerSerializeVersion returns wasmer's MetadataHeader::CURRENT_VERSION
func WasmerSerializeVersion() uint32 {
	return uint32(C.stylus_wasmer_serialize_version())
}

// RustWavmFormatVersion returns the WAVM wire-format version Rust will
// produce and accept. `reconcileWavmSerializeVersion` in
// cmd/nitro/init compares this against `WavmSerializeVersion` on startup
// and refuses to proceed on mismatch.
func RustWavmFormatVersion() uint32 {
	return uint32(C.stylus_wavm_format_version())
}

// DrainStackPool discards all cached Wasmer coroutine stacks so that
// subsequent allocations use the current process-wide stack size.
func DrainStackPool() {
	C.stylus_drain_stack_pool()
}

var (
	stylusLRUCacheSizeBytesGauge    = metrics.NewRegisteredGauge("arb/arbos/stylus/cache/lru/size_bytes", nil)
	stylusLRUCacheCountGauge        = metrics.NewRegisteredGauge("arb/arbos/stylus/cache/lru/count", nil)
	stylusLRUCacheHitsCounter       = metrics.NewRegisteredCounter("arb/arbos/stylus/cache/lru/hits", nil)
	stylusLRUCacheMissesCounter     = metrics.NewRegisteredCounter("arb/arbos/stylus/cache/lru/misses", nil)
	stylusLRUCacheDoesNotFitCounter = metrics.NewRegisteredCounter("arb/arbos/stylus/cache/lru/does_not_fit", nil)

	stylusLongTermCacheSizeBytesGauge = metrics.NewRegisteredGauge("arb/arbos/stylus/cache/long_term/size_bytes", nil)
	stylusLongTermCacheCountGauge     = metrics.NewRegisteredGauge("arb/arbos/stylus/cache/long_term/count", nil)
	stylusLongTermCacheHitsCounter    = metrics.NewRegisteredCounter("arb/arbos/stylus/cache/long_term/hits", nil)
	stylusLongTermCacheMissesCounter  = metrics.NewRegisteredCounter("arb/arbos/stylus/cache/long_term/misses", nil)
)

func activateProgram(
	db vm.StateDB,
	program common.Address,
	codehash common.Hash,
	wasm []byte,
	page_limit uint16,
	stylusVersion uint16,
	arbosVersionForGas uint64,
	debug bool,
	burner burn.Burner,
	runCtx *core.MessageRunContext,
) (*activationInfo, error) {
	nodeConfig := GetStylusConfig(db)
	if !runCtx.IsExecutedOnChain() && !nodeConfig.AllowOffchainActivation {
		return nil, fmt.Errorf("%w: %w", ErrProgramActivation, ErrOffchainActivationNotAllowed)
	}

	moduleActivationMandatory := true
	suppliedGas := burner.GasLeft()
	gasLeft := suppliedGas
	shouldAllowFallback := GetAllowFallback() && runCtx.IsExecutedOnChain()

	info, asmMap, err := activateProgramInternal(program, codehash, wasm, page_limit, stylusVersion, arbosVersionForGas, debug, &gasLeft, runCtx.WasmTargets(), moduleActivationMandatory, shouldAllowFallback, nodeConfig, runCtx)
	if gasLeft < suppliedGas {
		// Ignore the out-of-gas error because we want to return the error above
		burner.Burn(suppliedGas - gasLeft) //nolint:errcheck
	}
	if err != nil {
		return nil, err
	}
	if err := db.ActivateWasm(info.moduleHash, asmMap); err != nil {
		return nil, err
	}
	return info, nil
}

func activateModule(
	addressForLogging common.Address,
	codehash common.Hash,
	wasm []byte,
	page_limit uint16,
	stylusVersion uint16,
	arbosVersionForGas uint64,
	debug bool,
	gasLeft *uint64,
) (*activationInfo, []byte, error) {
	output := &rustBytes{}
	moduleHash := &bytes32{}
	stylusData := &C.StylusData{}
	codeHash := hashToBytes32(codehash)

	status_mod := userStatus(C.stylus_activate(
		goSlice(wasm),
		u16(page_limit),
		u16(stylusVersion),
		u64(arbosVersionForGas),
		cbool(debug),
		output,
		&codeHash,
		moduleHash,
		stylusData,
		(*u64)(gasLeft),
	))

	module, msg, err := status_mod.toResult(rustBytesIntoBytes(output), debug)
	if err != nil {
		if debug {
			log.Warn("activation failed", "err", err, "msg", msg, "program", addressForLogging)
		}
		if errors.Is(err, vm.ErrExecutionReverted) {
			return nil, nil, fmt.Errorf("%w: %s", ErrProgramActivation, msg)
		}
		return nil, nil, err
	}
	info := &activationInfo{
		moduleHash:    bytes32ToHash(moduleHash),
		initGas:       uint16(stylusData.init_cost),
		cachedInitGas: uint16(stylusData.cached_init_cost),
		asmEstimate:   uint32(stylusData.asm_estimate),
		footprint:     uint16(stylusData.footprint),
	}
	return info, module, nil
}

func compileNative(
	wasm []byte,
	stylusVersion uint16,
	debug bool,
	target rawdb.WasmTarget,
	cranelift bool,
	maxSinglepassOutputSize uint64,
	timeout time.Duration,
) ([]byte, error) {
	result := containers.NewPromise[[]byte](func() {})
	go func() {
		output := &rustBytes{}
		status_asm := C.stylus_compile(
			goSlice(wasm),
			u16(stylusVersion),
			cbool(debug),
			goSlice([]byte(target)),
			cbool(cranelift),
			u64(maxSinglepassOutputSize),
			output,
		)
		asm := rustBytesIntoBytes(output)
		if status_asm != 0 {
			result.ProduceError(fmt.Errorf("%w: %s", ErrProgramActivation, string(asm)))
		} else {
			result.Produce(asm)
		}
	}()
	select {
	case <-result.ReadyChan():
	case <-time.After(timeout):
	}
	return result.Current()
}

func activateProgramInternal(
	addressForLogging common.Address,
	codehash common.Hash,
	wasm []byte,
	page_limit uint16,
	stylusVersion uint16,
	arbosVersionForGas uint64,
	debug bool,
	gasLeft *uint64,
	targets []rawdb.WasmTarget,
	moduleActivationMandatory bool,
	useFallback bool,
	nodeConfig *StylusTargetConfig,
	_runCtx *core.MessageRunContext,
) (*activationInfo, map[rawdb.WasmTarget][]byte, error) {
	var wavmFound bool
	var nativeTargets []rawdb.WasmTarget
	for _, target := range targets {
		if target == rawdb.TargetWavm {
			wavmFound = true
		} else {
			nativeTargets = append(nativeTargets, target)
		}
	}
	type result struct {
		target rawdb.WasmTarget
		asm    []byte
		err    error
	}
	results := make(chan result)
	// info will be set in separate thread, make sure to wait before reading
	var info *activationInfo
	asmMap := make(map[rawdb.WasmTarget][]byte, len(nativeTargets)+1)
	if moduleActivationMandatory || wavmFound {
		go func() {
			var err error
			var module []byte
			info, module, err = activateModule(addressForLogging, codehash, wasm, page_limit, stylusVersion, arbosVersionForGas, debug, gasLeft)
			results <- result{target: rawdb.TargetWavm, asm: module, err: err}
		}()
	}
	if moduleActivationMandatory {
		// wait for the module activation before starting compilation for other targets
		res := <-results
		if res.err != nil {
			return nil, nil, res.err
		} else if wavmFound {
			asmMap[res.target] = res.asm
		}
	}
	for _, target := range nativeTargets {
		go func() {
			if target == rawdb.TargetWasm {
				results <- result{target: target, asm: wasm}
			} else {
				cranelift := rawdb.IsCraneliftTarget(target)
				timeout := time.Second * 15
				asm, err := compileNative(wasm, stylusVersion, debug, target, cranelift, nodeConfig.MaxSinglepassOutputSize, timeout)
				if err != nil {
					var fallbackTarget rawdb.WasmTarget
					var fallbackErr error
					if cranelift {
						fallbackTarget, fallbackErr = rawdb.BaseTarget(target)
					} else {
						fallbackTarget, fallbackErr = rawdb.CraneliftTarget(target)
					}
					if useFallback && fallbackErr == nil {
						log.Warn("stylus compilation failed, falling back to alternative compiler", "address", addressForLogging, "target", target, "fallbackTarget", fallbackTarget, "timeout", timeout, "err", err)
						asm, err = compileNative(wasm, stylusVersion, debug, fallbackTarget, !cranelift, nodeConfig.MaxSinglepassOutputSize, timeout)
						results <- result{target: fallbackTarget, asm: asm, err: err}
						return
					} else if !useFallback {
						log.Warn("stylus compilation failed and fallback is disabled", "address", addressForLogging, "target", target, "timeout", timeout, "err", err)
					} else {
						log.Error("stylus compilation failed and fallback target lookup also failed",
							"address", addressForLogging, "target", target, "compileErr", err, "fallbackTargetErr", fallbackErr)
					}
				}
				results <- result{target: target, asm: asm, err: err}
			}
		}()
	}
	expectedResults := len(nativeTargets)
	if !moduleActivationMandatory && wavmFound {
		// we didn't wait for module activation result, so wait for it too
		expectedResults++
	}
	var err error
	for i := 0; i < expectedResults; i++ {
		res := <-results
		if res.err != nil {
			err = errors.Join(err, fmt.Errorf("%s: %w", res.target, res.err))
		} else {
			asmMap[res.target] = res.asm
		}
	}
	if err != nil && moduleActivationMandatory {
		log.Error(
			"Compilation failed for one or more targets despite activation succeeding",
			"address", addressForLogging,
			"codehash", codehash,
			"moduleHash", info.moduleHash,
			"targets", targets,
			"useFallback", useFallback,
			"err", err,
		)
		panic(fmt.Sprintf("Compilation of %v failed for one or more targets despite activation succeeding (useFallback=%v): %v", addressForLogging, useFallback, err))
	}
	return info, asmMap, err
}

// getCompiledProgram gets compiled wasm for all targets and recompiles missing ones.
func getCompiledProgram(statedb vm.StateDB, moduleHash common.Hash, addressForLogging common.Address, code []byte, codehash common.Hash, params *StylusParams, time uint64, debugMode bool, program Program, runCtx *core.MessageRunContext) (map[rawdb.WasmTarget][]byte, error) {
	targets := runCtx.WasmTargets()
	// even though we need only asm for local target, make sure that all configured targets are available as they are needed during multi-target recording of a program call
	asmMap, missingTargets, err := statedb.ActivatedAsmMap(targets, moduleHash)
	if err != nil {
		// exit early in case of an unexpected error
		// e.g. caused by inconsistent recent activations stored in statedb (not yet committed activation that doesn't contain asms for all targets)
		log.Error("unexpected error reading asm map", "err", err)
		return nil, err
	}
	if len(missingTargets) == 0 {
		return asmMap, nil
	}

	// addressForLogging may be empty or may not correspond to the code, so we need to be careful to use the code passed in separately
	wasm, err := getWasmFromContractCode(statedb, code, params, nil)
	if err != nil {
		log.Error("Failed to reactivate program: getWasm", "address", addressForLogging, "expected moduleHash", moduleHash, "err", err)
		return nil, fmt.Errorf("failed to reactivate program address: %v err: %w", addressForLogging, err)
	}

	// don't charge gas
	zeroArbosVersion := uint64(0)
	zeroGas := uint64(0)

	// we know program is activated, so it must be in correct version and not use too much memory
	moduleActivationMandatory := false
	// compile only missing targets
	shouldAllowFallback := GetAllowFallback() && runCtx.IsExecutedOnChain()
	info, newlyBuilt, err := activateProgramInternal(addressForLogging, codehash, wasm, params.PageLimit, program.version, zeroArbosVersion, debugMode, &zeroGas, missingTargets, moduleActivationMandatory, shouldAllowFallback, GetStylusConfig(statedb), runCtx)
	if err != nil {
		log.Error("failed to reactivate program", "address", addressForLogging, "expected moduleHash", moduleHash, "err", err)
		return nil, fmt.Errorf("failed to reactivate program address: %v err: %w", addressForLogging, err)
	}

	if info != nil && info.moduleHash != moduleHash {
		log.Error("failed to reactivate program", "address", addressForLogging, "expected moduleHash", moduleHash, "got", info.moduleHash)
		return nil, fmt.Errorf("failed to reactivate program. address: %v, expected ModuleHash: %v", addressForLogging, moduleHash)
	}

	// merge in the newly built asms (includes both regular and cranelift targets)
	for target, asm := range newlyBuilt {
		asmMap[target] = asm
	}
	currentHoursSince := hoursSinceArbitrum(time)
	if currentHoursSince > program.activatedAt {
		// stylus program is active on-chain, and was activated in the past
		// so we store it directly to database (including cranelift entries)
		batch := statedb.Database().CodeDB().WasmStore().NewBatch()
		// rawdb.WriteActivation iterates over the asms map and writes each entry separately to wasmdb, so the writes for the same module hash can be incremental
		// we know that all targets for which asms were found initially, were read from disk as oppose to from newly activated asms from memory, as otherwise statedb.ActivatedAsmMap would have failed with an error because of missing targets within newly activated asms
		if err := rawdb.WriteActivation(batch, moduleHash, newlyBuilt); err != nil {
			log.Error("failed writing re-activation to batch", "address", addressForLogging, "err", err)
		}
		if err := batch.Write(); err != nil {
			log.Error("failed writing re-activation to disk", "address", addressForLogging, "err", err)
		}
	} else {
		// we need to add asms for all targets to the newly activated targets (not only the newly built) to maintain consistency the newly activated targets map
		if err := statedb.ActivateWasm(moduleHash, asmMap); err != nil {
			log.Error("Failed to store recent activation of wasm in statedb", "err", err)
			return nil, err
		}
	}
	return asmMap, nil
}

// selectLocalAsm returns the best available ASM for the local target from an asmMap.
// When allowFallback is enabled and cranelift ASM exists, cranelift is preferred.
// Cranelift ASM may be present from compile-time fallback (singlepass compilation
// failed, so cranelift was used instead during activation).
func selectLocalAsm(asmMap map[rawdb.WasmTarget][]byte) ([]byte, bool) {
	if asmMap == nil {
		return nil, false
	}
	localTarget := rawdb.LocalTarget()
	craneliftTarget, ctErr := rawdb.CraneliftTarget(localTarget)

	// When fallback is enabled and cranelift ASM exists, prefer it.
	if GetAllowFallback() && ctErr == nil {
		if asm, ok := asmMap[craneliftTarget]; ok && len(asm) > 0 {
			return asm, true
		}
	}

	// Default: use singlepass ASM.
	if asm, ok := asmMap[localTarget]; ok && len(asm) > 0 {
		return asm, true
	}

	return nil, false
}

func handleProgramPrepare(statedb vm.StateDB, moduleHash common.Hash, addressForLogging common.Address, code []byte, codehash common.Hash, params *StylusParams, time uint64, debugMode bool, program Program, runCtx *core.MessageRunContext) []byte {
	asmMap, err := getCompiledProgram(statedb, moduleHash, addressForLogging, code, codehash, params, time, debugMode, program, runCtx)
	localAsm, ok := selectLocalAsm(asmMap)
	if err != nil || !ok {
		panic(fmt.Sprintf("failed to get compiled program for activated program, program: %v, local target missing: %v, err: %v", addressForLogging.Hex(), !ok, err))
	}

	return localAsm
}

// doStylusCall performs a single CGo call to stylus_call and returns the status and output.
// Each invocation creates a fresh NativeApi because the Go-side API object is
// deregistered on drop, so the handler ID cannot be reused across calls.
func doStylusCall(
	asm []byte,
	calldata []byte,
	progParams *ProgParams,
	evm *vm.EVM,
	tracingInfo *util.TracingInfo,
	scope *vm.ScopeContext,
	memoryModel *MemoryModel,
	evmData *EvmData,
	debug bool,
	runCtx *core.MessageRunContext,
	stylusParams *StylusParams,
) (userStatus, []byte) {
	evmApi := newApi(evm, tracingInfo, scope, memoryModel, runCtx, stylusParams)
	defer evmApi.drop()

	output := &rustBytes{}
	status := userStatus(C.stylus_call(
		goSlice(asm),
		goSlice(calldata),
		progParams.encode(),
		evmApi.cNative,
		evmData.encode(),
		cbool(debug),
		output,
		(*u64)(&scope.Contract.Gas.ExecutionGas),
		u32(runCtx.WasmCacheTag()),
	))
	result := rustBytesIntoBytes(output)
	if recovered := *evmApi.handlerPanic; recovered != nil {
		panic(recovered)
	}
	return status, result
}

func callProgram(
	address common.Address,
	moduleHash common.Hash,
	localAsm []byte,
	scope *vm.ScopeContext,
	evm *vm.EVM,
	tracingInfo *util.TracingInfo,
	calldata []byte,
	evmData *EvmData,
	progParams *ProgParams,
	memoryModel *MemoryModel,
	runCtx *core.MessageRunContext,
	code []byte,
	stylusParams *StylusParams,
	program Program,
) ([]byte, error) {
	db := evm.StateDB
	debug := progParams.DebugMode

	if len(localAsm) == 0 {
		log.Error("missing asm", "program", address, "module", moduleHash)
		panic("missing asm")
	}

	if runCtx.IsRecording() {
		if stateDB, ok := db.(*state.StateDB); ok {
			if err := stateDB.RecordProgram(runCtx.WasmTargets(), moduleHash); err != nil {
				log.Error("failed to record program", "program", address, "module", moduleHash, "err", err)
				panic(fmt.Sprintf("failed to record program: %v", err))
			}
		}
	}

	saved := saveState(scope, db)

	// First attempt with the locally-compiled ASM (singlepass or cranelift, depending on activation).
	status, output := doStylusCall(localAsm, calldata, progParams, evm, tracingInfo, scope, memoryModel, evmData, debug, runCtx, stylusParams)

	if status == userNativeStackOverflow || status == userSystemError {
		status, output = handleSystemError(
			address, moduleHash,
			scope, evm, tracingInfo, calldata, evmData, progParams,
			memoryModel, runCtx, &saved, debug, db,
			code, stylusParams, program, status, output,
		)
	}

	depth := evm.Depth()
	// Panic if native stack overflow was not resolved after all recovery
	// attempts (cranelift retry + stack doubling). An activated program that
	// cannot execute would cause this node to produce wrong state — diverging
	// from nodes that CAN run it — which is a consensus failure. This matches
	// the panics in handleProgramPrepare and cacheProgram for the same reason.
	if status == userNativeStackOverflow {
		panic(fmt.Sprintf("native stack overflow not resolved (program=%v, module=%v, depth=%d, allowFallback=%v, onChain=%v, stackSize=%d)",
			address, moduleHash, depth, GetAllowFallback(), runCtx.IsExecutedOnChain(), GetNativeStackSize()))
	}
	if status == userSystemError {
		panic(fmt.Sprintf("stylus system error not resolved (program=%v, module=%v, depth=%d, allowFallback=%v, onChain=%v, stackSize=%d): %s",
			address, moduleHash, depth, GetAllowFallback(), runCtx.IsExecutedOnChain(), GetNativeStackSize(), arbutil.ToStringOrHex(output)))
	}
	data, msg, err := status.toResult(output, debug)

	// The memory.fill value overflow error is a known issue in ArbOS versions
	// prior to 59.
	if err != nil && strings.Contains(msg, "memory.fill value exceeds 8 bits") {
		if evmData.arbosVersion < params.ArbosVersion_59 {
			log.Error("memory.fill value overflow triggered, filtering tx",
				"program", address, "depth", depth)
			evm.StateDB.FilterTx()
		} else {
			log.Debug("memory.fill overflow message in revert data, processing normally",
				"program", address, "depth", depth, "arbosVersion", evmData.arbosVersion)
		}
	}

	if status == userStorageCacheLimitExceeded {
		log.Info("stylus storage cache limit exceeded", "program", address,
			"limit", evmData.storageCacheLimit, "runMode", runCtx.RunModeMetricName())
		evm.StateDB.FilterTx()
	}

	if status == userFailure && debug {
		log.Warn("program failure", "err", err, "msg", msg, "program", address, "depth", depth)
	}
	if tracingInfo != nil {
		tracingInfo.CaptureStylusExit(uint8(status), data, err, scope.Contract.Gas.ExecutionGas)
	}
	return data, err
}

// handleSystemError handles a host side failure by compiling cranelift ASM and
// retrying. Native stack overflows also double the process wide Wasmer
// coroutine stack size on the first retry.
//
// Returns the original status without retrying when fallback is disabled,
// off-chain, or cranelift ASM is unavailable — the caller panics in that case.
func handleSystemError(
	address common.Address,
	moduleHash common.Hash,
	scope *vm.ScopeContext,
	evm *vm.EVM,
	tracingInfo *util.TracingInfo,
	calldata []byte,
	evmData *EvmData,
	stylusParams *ProgParams,
	memoryModel *MemoryModel,
	runCtx *core.MessageRunContext,
	saved *savedState,
	debug bool,
	db vm.StateDB,
	code []byte,
	params *StylusParams,
	program Program,
	systemStatus userStatus,
	systemError []byte,
) (userStatus, []byte) {
	if !GetAllowFallback() {
		log.Warn("stylus system failure, fallback disabled",
			"program", address, "module", moduleHash, "err", arbutil.ToStringOrHex(systemError))
		return systemStatus, systemError
	}
	if !runCtx.IsExecutedOnChain() {
		log.Info("stylus system failure, no retry for off-chain execution",
			"program", address, "module", moduleHash, "err", arbutil.ToStringOrHex(systemError))
		return systemStatus, systemError
	}

	craneliftAsm, err := getCraneliftAsm(moduleHash, address, db, code, params, program.version, debug)
	if err != nil || len(craneliftAsm) == 0 {
		log.Error("stylus system failure, cranelift ASM unavailable",
			"program", address, "module", moduleHash, "err", err, "systemErr", arbutil.ToStringOrHex(systemError))
		return systemStatus, systemError
	}

	if systemStatus == userNativeStackOverflow {
		// On the first overflow, double the process-wide Wasmer coroutine stack size.
		// On subsequent overflows doubleNativeStackSize is a no-op (baseline already
		// consumed via CAS) — we still retry with cranelift at the already-doubled size.
		doubleNativeStackSize()
	}

	// Revert any partial state changes the previous attempt may have made via
	// host I/O before the system failure, then retry with cranelift.
	saved.restore(scope, db)
	C.stylus_replace_module(goSlice(craneliftAsm), hashToBytes32(moduleHash), u16(program.version), cbool(debug))

	return doStylusCall(craneliftAsm, calldata, stylusParams, evm, tracingInfo, scope, memoryModel, evmData, debug, runCtx, params)
}

// getCraneliftAsm returns cranelift-compiled ASM for the given module.
// It first checks the persistent wasm store. If not found, it compiles
// with cranelift and persists the result to the wasm store.
func getCraneliftAsm(
	moduleHash common.Hash,
	address common.Address,
	db vm.StateDB,
	code []byte,
	params *StylusParams,
	version uint16,
	debug bool,
) ([]byte, error) {
	craneliftTarget, err := rawdb.CraneliftTarget(rawdb.LocalTarget())
	if err != nil {
		return nil, fmt.Errorf("failed to determine cranelift target: %w", err)
	}

	// Check in-memory activatedWasms (same-block activation) then persistent wasm store.
	if asm := db.ActivatedAsm(craneliftTarget, moduleHash); len(asm) > 0 {
		return asm, nil
	}

	// Compile with cranelift from the contract code.
	if len(code) == 0 || params == nil {
		return nil, fmt.Errorf("cranelift ASM not cached and contract code/params unavailable for compilation")
	}

	log.Warn("stylus system failure, compiling with cranelift",
		"program", address, "module", moduleHash)

	wasm, err := getWasmFromContractCode(db, code, params, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get wasm for cranelift compilation: %w", err)
	}
	asm, err := compileNative(wasm, version, debug, craneliftTarget, true, 0, 15*time.Second)
	if err != nil {
		return nil, fmt.Errorf("cranelift compilation failed: %w", err)
	}

	// Persist to wasm store.
	wasmStore := db.Database().CodeDB().WasmStore()
	if wasmStore != nil {
		batch := wasmStore.NewBatch()
		err := rawdb.WriteActivatedAsm(batch, craneliftTarget, moduleHash, asm)
		if err == nil {
			err = batch.Write()
		}
		if err != nil {
			log.Warn("failed to persist cranelift ASM to wasm store, will recompile on next retry",
				"program", address, "err", err)
		}
	}

	return asm, nil
}

//export handleReqImpl
func handleReqImpl(apiId usize, req_type u32, data *rustSlice, costPtr *u64, out_response *C.GoSliceData, out_raw_data *C.GoSliceData) {
	api := getApi(apiId)
	// A panic must not unwind through the calling Rust frames: their destructors would not run.
	defer func() {
		if recovered := recover(); recovered != nil {
			*api.handlerPanic = recovered
			api.writeAbortResponse(costPtr, out_response, out_raw_data)
		}
	}()
	if *api.handlerPanic != nil {
		api.writeAbortResponse(costPtr, out_response, out_raw_data)
		return
	}
	reqData := readRustSlice(data)
	reqType := RequestType(req_type - EvmApiMethodReqOffset)
	response, raw_data, cost := api.handler(reqType, reqData)
	*costPtr = u64(cost)
	api.pinAndRef(response, out_response)
	api.pinAndRef(raw_data, out_raw_data)
}

// Caches a program in Rust. We write a record so that we can undo on revert.
// For gas estimation and eth_call, we ignore permanent updates and rely on Rust's LRU.
func cacheProgram(db vm.StateDB, module common.Hash, program Program, addressForLogging common.Address, code []byte, codehash common.Hash, params *StylusParams, debug bool, time uint64, runCtx *core.MessageRunContext) {
	if runCtx.IsCommitMode() {
		// address is only used for logging
		asmMap, err := getCompiledProgram(db, module, addressForLogging, code, codehash, params, time, debug, program, runCtx)
		localAsm, ok := selectLocalAsm(asmMap)
		if err != nil || !ok {
			panic(fmt.Sprintf("failed to get compiled program for caching, program: %v, local target missing: %v, err: %v", addressForLogging.Hex(), !ok, err))
		}
		tag := runCtx.WasmCacheTag()
		state.CacheWasmRust(localAsm, module, program.version, tag, debug)
		db.RecordCacheWasm(state.CacheWasm{ModuleHash: module, Version: program.version, Tag: tag, Debug: debug})
	}
}

// Evicts a program in Rust. We write a record so that we can undo on revert, unless we don't need to (e.g. expired)
// For gas estimation and eth_call, we ignore permanent updates and rely on Rust's LRU.
func evictProgram(db vm.StateDB, module common.Hash, version uint16, debug bool, runCtx *core.MessageRunContext, forever bool) {
	if runCtx.IsCommitMode() {
		tag := runCtx.WasmCacheTag()
		state.EvictWasmRust(module, version, tag, debug)
		if !forever {
			db.RecordEvictWasm(state.EvictWasm{ModuleHash: module, Version: version, Tag: tag, Debug: debug})
		}
	}
}

func init() {
	state.CacheWasmRust = func(asm []byte, moduleHash common.Hash, version uint16, tag uint32, debug bool) {
		C.stylus_cache_module(goSlice(asm), hashToBytes32(moduleHash), u16(version), u32(tag), cbool(debug))
	}
	state.EvictWasmRust = func(moduleHash common.Hash, version uint16, tag uint32, debug bool) {
		C.stylus_evict_module(hashToBytes32(moduleHash), u16(version), u32(tag), cbool(debug))
	}
}

func SetWasmLruCacheCapacity(capacityBytes uint64) {
	C.stylus_set_cache_lru_capacity(u64(capacityBytes))
}

func UpdateWasmCacheMetrics() {
	metrics := &C.CacheMetrics{}
	C.stylus_get_cache_metrics(metrics)

	stylusLRUCacheSizeBytesGauge.Update(int64(metrics.lru.size_bytes))
	stylusLRUCacheCountGauge.Update(int64(metrics.lru.count))
	stylusLRUCacheHitsCounter.Inc(int64(metrics.lru.hits))
	stylusLRUCacheMissesCounter.Inc(int64(metrics.lru.misses))
	stylusLRUCacheDoesNotFitCounter.Inc(int64(metrics.lru.does_not_fit))

	stylusLongTermCacheSizeBytesGauge.Update(int64(metrics.long_term.size_bytes))
	stylusLongTermCacheCountGauge.Update(int64(metrics.long_term.count))
	stylusLongTermCacheHitsCounter.Inc(int64(metrics.long_term.hits))
	stylusLongTermCacheMissesCounter.Inc(int64(metrics.long_term.misses))
}

// Used for testing
type WasmLruCacheMetrics struct {
	SizeBytes uint64
	Count     uint32
}

// Used for testing
type WasmLongTermCacheMetrics struct {
	SizeBytes uint64
	Count     uint32
}

// Used for testing
type WasmCacheMetrics struct {
	Lru      WasmLruCacheMetrics
	LongTerm WasmLongTermCacheMetrics
}

// Used for testing
func GetWasmCacheMetrics() *WasmCacheMetrics {
	metrics := &C.CacheMetrics{}
	C.stylus_get_cache_metrics(metrics)

	return &WasmCacheMetrics{
		Lru: WasmLruCacheMetrics{
			SizeBytes: uint64(metrics.lru.size_bytes),
			Count:     uint32(metrics.lru.count),
		},
		LongTerm: WasmLongTermCacheMetrics{
			SizeBytes: uint64(metrics.long_term.size_bytes),
			Count:     uint32(metrics.long_term.count),
		},
	}
}

// Used for testing
func ClearWasmLruCache() {
	C.stylus_clear_lru_cache()
}

// Used for testing
func ClearWasmLongTermCache() {
	C.stylus_clear_long_term_cache()
}

// Used for testing
func GetEntrySizeEstimateBytes(module []byte, version uint16, debug bool) uint64 {
	return uint64(C.stylus_get_entry_size_estimate_bytes(goSlice(module), u16(version), cbool(debug)))
}

func SetTarget(name rawdb.WasmTarget, description string, native bool) error {
	output := &rustBytes{}
	status := userStatus(C.stylus_target_set(
		goSlice([]byte(name)),
		goSlice([]byte(description)),
		output,
		cbool(native),
	))
	if status != userSuccess {
		msg := arbutil.ToStringOrHex(rustBytesIntoBytes(output))
		log.Error("failed to set stylus compilation target", "status", status, "msg", msg)
		return fmt.Errorf("failed to set stylus compilation target, status %v: %v", status, msg)
	}
	return nil
}

func bytes32ToHash(value *bytes32) common.Hash {
	hash := common.Hash{}
	for index, b := range value.bytes {
		hash[index] = byte(b)
	}
	return hash
}

func hashToBytes32(hash common.Hash) bytes32 {
	value := bytes32{}
	for index, b := range hash.Bytes() {
		value.bytes[index] = u8(b)
	}
	return value
}

func addressToBytes20(addr common.Address) bytes20 {
	value := bytes20{}
	for index, b := range addr.Bytes() {
		value.bytes[index] = u8(b)
	}
	return value
}

func readRustSlice(slice *rustSlice) []byte {
	if slice.len == 0 {
		return nil
	}
	return arbutil.PointerToSlice((*byte)(slice.ptr), int(slice.len))
}

func readRustBytes(vec *rustBytes) []byte {
	if vec.len == 0 {
		return nil
	}
	return arbutil.PointerToSlice((*byte)(vec.ptr), int(vec.len))
}

func rustBytesIntoBytes(vec *rustBytes) []byte {
	slice := readRustBytes(vec)
	dropRustBytes(vec)
	return slice
}

func dropRustBytes(vec *rustBytes) {
	C.free_rust_bytes(*vec)
}

func goSlice(slice []byte) C.GoSliceData {
	return C.GoSliceData{
		ptr: (*u8)(arbutil.SliceToPointer(slice)),
		len: usize(len(slice)),
	}
}

func (params *ProgParams) encode() C.StylusConfig {
	pricing := C.PricingParams{
		ink_price: u32(params.InkPrice.ToUint32()),
	}
	return C.StylusConfig{
		version:   u16(params.Version),
		max_depth: u32(params.MaxDepth),
		pricing:   pricing,
	}
}

func (data *EvmData) encode() C.EvmData {
	return C.EvmData{
		arbos_version:       u64(data.arbosVersion),
		block_basefee:       hashToBytes32(data.blockBasefee),
		chainid:             u64(data.chainId),
		block_coinbase:      addressToBytes20(data.blockCoinbase),
		block_gas_limit:     u64(data.blockGasLimit),
		block_number:        u64(data.blockNumber),
		block_timestamp:     u64(data.blockTimestamp),
		contract_address:    addressToBytes20(data.contractAddress),
		module_hash:         hashToBytes32(data.moduleHash),
		msg_sender:          addressToBytes20(data.msgSender),
		msg_value:           hashToBytes32(data.msgValue),
		tx_gas_price:        hashToBytes32(data.txGasPrice),
		tx_origin:           addressToBytes20(data.txOrigin),
		reentrant:           u32(data.reentrant),
		return_data_len:     0,
		storage_cache_limit: u32(data.storageCacheLimit),
		cached:              cbool(data.cached),
		tracing:             cbool(data.tracing),
	}
}
