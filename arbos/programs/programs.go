// Copyright 2022-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package programs

import (
	"errors"
	"fmt"
	"math"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	gethMath "github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
	gethParams "github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbcompress"
	"github.com/offchainlabs/nitro/arbos/addressSet"
	"github.com/offchainlabs/nitro/arbos/burn"
	"github.com/offchainlabs/nitro/arbos/storage"
	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/util/arbmath"
)

type Programs struct {
	ArbosVersion   uint64
	backingStorage *storage.Storage
	programs       *storage.Storage
	moduleHashes   *storage.Storage
	dataPricer     *DataPricer
	cacheManagers  *addressSet.AddressSet
	activationGas  storage.StorageBackedUint64
	activators     *addressSet.AddressSet
	deactivators   *addressSet.AddressSet
}

type Program struct {
	version       uint16
	initCost      uint16
	cachedCost    uint16
	footprint     uint16
	asmEstimateKb uint24 // Predicted size of the asm
	activatedAt   uint24 // Hours since Arbitrum began
	ageSeconds    uint64 // Not stored in state
	cached        bool
}

type uint24 = arbmath.Uint24

var paramsKey = []byte{0}
var programDataKey = []byte{1}
var moduleHashesKey = []byte{2}
var dataPricerKey = []byte{3}
var cacheManagersKey = []byte{4}
var activationGasKey = []byte{5}
var activatorsKey = []byte{6}
var deactivatorsKey = []byte{7}

var ErrProgramActivation = errors.New("program activation failed")
var ErrNativeStackOverflow = errors.New("native stack overflow")
var ErrStylusSystem = errors.New("stylus system error")
var ErrStorageCacheLimitExceeded = errors.New("storage cache limit exceeded")

var ProgramNotWasmError func() error
var ProgramNotActivatedError func() error
var ProgramNeedsUpgradeError func(version, stylusVersion uint16) error
var ProgramExpiredError func(age uint64) error
var ProgramUpToDateError func() error
var ProgramKeepaliveTooSoon func(age uint64) error

func Initialize(arbosVersion uint64, sto *storage.Storage) {
	initStylusParams(arbosVersion, sto.OpenSubStorage(paramsKey))
	initDataPricer(sto.OpenSubStorage(dataPricerKey))
	_ = addressSet.Initialize(sto.OpenCachedSubStorage(cacheManagersKey))
}

func Open(arbosVersion uint64, sto *storage.Storage) *Programs {
	return &Programs{
		ArbosVersion:   arbosVersion,
		backingStorage: sto,
		programs:       sto.OpenSubStorage(programDataKey),
		moduleHashes:   sto.OpenSubStorage(moduleHashesKey),
		dataPricer:     openDataPricer(sto.OpenCachedSubStorage(dataPricerKey)),
		cacheManagers:  addressSet.OpenAddressSet(sto.OpenCachedSubStorage(cacheManagersKey)),
		activationGas:  sto.OpenSubStorage(activationGasKey).OpenStorageBackedUint64(0),
		activators:     addressSet.OpenAddressSet(sto.OpenCachedSubStorage(activatorsKey)),
		deactivators:   addressSet.OpenAddressSet(sto.OpenCachedSubStorage(deactivatorsKey)),
	}
}

// ActivationGas returns the constant gas charge burned at the start of each Stylus activation.
func (p Programs) ActivationGas() (uint64, error) {
	if p.ArbosVersion < gethParams.ArbosVersion_59 {
		return 0, nil
	}
	return p.activationGas.Get()
}

// SetActivationGas sets the constant gas charge burned at the start of each Stylus activation.
func (p Programs) SetActivationGas(gas uint64) error {
	return p.activationGas.Set(gas)
}

func (p Programs) DataPricer() *DataPricer {
	return p.dataPricer
}

func (p Programs) CacheManagers() *addressSet.AddressSet {
	return p.cacheManagers
}

func (p Programs) Activators() *addressSet.AddressSet {
	return p.activators
}

func (p Programs) Deactivators() *addressSet.AddressSet {
	return p.deactivators
}

func (p Programs) ActivationPermitted(caller common.Address, codeHash common.Hash, time uint64) (bool, error) {
	params, err := p.Params()
	if err != nil {
		return false, err
	}
	version, expired, _, err := p.programExists(codeHash, time, params)
	if err != nil {
		return false, err
	}
	if version != 0 && !expired {
		return true, nil
	}
	return p.activators.IsMember(caller)
}

func (p Programs) ActivateProgram(evm *vm.EVM, address common.Address, runCtx *core.MessageRunContext, debugMode bool) (
	uint16, common.Hash, common.Hash, *big.Int, bool, error,
) {
	statedb := evm.StateDB
	codeHash := statedb.GetCodeHash(address)
	burner := p.programs.Burner()
	time := evm.Context.Time

	if statedb.HasSelfDestructed(address) {
		return 0, codeHash, common.Hash{}, nil, false, errors.New("self destructed")
	}

	params, err := p.Params()
	if err != nil {
		return 0, codeHash, common.Hash{}, nil, false, err
	}

	stylusVersion := params.Version
	currentVersion, expired, cached, err := p.programExists(codeHash, time, params)
	if err != nil {
		return 0, codeHash, common.Hash{}, nil, false, err
	}
	if currentVersion == stylusVersion && !expired {
		// already activated and up to date
		return 0, codeHash, common.Hash{}, nil, false, ProgramUpToDateError()
	}
	charger, err := newFragmentReadCharger(burner, evm.ChainConfig().MaxCodeSize())
	if err != nil {
		return 0, codeHash, common.Hash{}, nil, false, err
	}
	wasm, err := getWasm(statedb, address, params, charger)
	if err != nil {
		return 0, codeHash, common.Hash{}, nil, false, err
	}

	// require the program's footprint not exceed the remaining memory budget
	pageLimit := arbmath.SaturatingUSub(params.PageLimit, statedb.GetStylusPagesOpen())

	info, err := activateProgram(statedb, address, codeHash, wasm, pageLimit, stylusVersion, p.ArbosVersion, debugMode, burner, runCtx)
	if err != nil {
		return 0, codeHash, common.Hash{}, nil, true, err
	}

	// remove prev asm
	if cached {
		oldModuleHash, err := p.moduleHashes.Get(codeHash)
		if err != nil {
			return 0, codeHash, common.Hash{}, nil, true, err
		}

		evictProgram(statedb, oldModuleHash, currentVersion, debugMode, runCtx, expired)
	}
	if err := p.moduleHashes.Set(codeHash, info.moduleHash); err != nil {
		return 0, codeHash, common.Hash{}, nil, true, err
	}

	estimateKb, err := arbmath.IntToUint24(arbmath.DivCeil(info.asmEstimate, 1024)) // stored in kilobytes
	if err != nil {
		return 0, codeHash, common.Hash{}, nil, true, err
	}

	dataFee, err := p.dataPricer.UpdateModel(info.asmEstimate, time)
	if err != nil {
		return 0, codeHash, common.Hash{}, nil, true, err
	}

	programData := Program{
		version:       stylusVersion,
		initCost:      info.initGas,
		cachedCost:    info.cachedInitGas,
		footprint:     info.footprint,
		asmEstimateKb: estimateKb,
		activatedAt:   hoursSinceArbitrum(time),
		cached:        cached,
	}
	// replace the cached asm
	if cached {
		code := statedb.GetCode(address)
		cacheProgram(statedb, info.moduleHash, programData, address, code, codeHash, params, debugMode, time, runCtx)
	}

	return stylusVersion, codeHash, info.moduleHash, dataFee, false, p.setProgram(codeHash, programData)
}

func (p Programs) CallProgram(
	scope *vm.ScopeContext,
	statedb vm.StateDB,
	evm *vm.EVM,
	tracingInfo *util.TracingInfo,
	calldata []byte,
	reentrant bool,
	runCtx *core.MessageRunContext,
) ([]byte, error) {
	contract := scope.Contract
	codeHash := contract.CodeHash
	startingGas := contract.Gas.ExecutionGas
	debugMode := evm.ChainConfig().DebugMode()

	params, err := p.Params()
	if err != nil {
		return nil, err
	}

	program, err := p.getActiveProgram(codeHash, evm.Context.Time, params)
	if err != nil {
		return nil, err
	}
	moduleHash, err := p.moduleHashes.Get(codeHash)
	if err != nil {
		return nil, err
	}
	goParams := p.progParams(program.version, debugMode, params)
	l1BlockNumber, err := evm.ProcessingHook.L1BlockNumber(evm.Context)
	if err != nil {
		return nil, err
	}

	// pay for memory init
	open, ever := statedb.GetStylusPages()
	model := NewMemoryModel(params.FreePages, params.PageGas)
	callCost := model.GasCost(program.footprint, open, ever)

	// pay for program init

	recentWasmsCacheHit := false
	if p.ArbosVersion >= gethParams.ArbosVersion_60 {
		recentWasmsCacheHit = statedb.GetRecentWasms().Insert(codeHash, params.BlockCacheSize)
	}
	cached := program.cached || recentWasmsCacheHit
	if cached || program.version > 1 { // in version 1 cached cost is part of init cost
		callCost = arbmath.SaturatingUAdd(callCost, program.cachedGas(params))
	}
	if !cached {
		callCost = arbmath.SaturatingUAdd(callCost, program.initGas(params))
	}
	// Check the cumulative open-pages total this frame would reach — the
	// outer frames' `open` plus this program's static footprint — against
	// both page caps. The static-footprint reservation (AddStylusPages
	// below) bypasses the addPages hostio, so a program that never grows
	// memory at runtime could otherwise push the cumulative total above
	// PageLimit undetected. On exceed, the helper returns math.MaxUint64
	// which saturates callCost so BurnGas below fails with vm.ErrOutOfGas.
	newOpen := arbmath.SaturatingUAdd(open, program.footprint)
	penalty := enforceStylusPageLimit(evm, statedb, runCtx, newOpen, contract.Address(), params, pageLimitCallProgram)
	callCost = arbmath.SaturatingUAdd(callCost, penalty)

	if err := contract.BurnGas(callCost); err != nil {
		if p.ArbosVersion >= gethParams.ArbosVersion_MultiGasConstraintsVersion && p.ArbosVersion < gethParams.ArbosVersion_MultiGasRefundFix {
			if recorder, ok := evm.ProcessingHook.(MultiGasUnattributedGasRecorder); ok {
				recorder.RecordMultiGasUnattributedGas(startingGas)
			}
		}
		return nil, err
	}
	statedb.AddStylusPages(program.footprint)
	defer statedb.SetStylusPagesOpen(open)

	localAsm := handleProgramPrepare(statedb, moduleHash, contract.Address(), contract.Code, contract.CodeHash, params, evm.Context.Time, debugMode, program, runCtx)

	evmData := &EvmData{
		arbosVersion:      evm.Context.ArbOSVersion,
		blockBasefee:      common.BigToHash(evm.Context.BaseFee),
		chainId:           evm.ChainConfig().ChainID.Uint64(),
		blockCoinbase:     evm.Context.Coinbase,
		blockGasLimit:     evm.Context.GasLimit,
		blockNumber:       l1BlockNumber,
		blockTimestamp:    evm.Context.Time,
		contractAddress:   scope.Contract.Address(),
		moduleHash:        moduleHash,
		msgSender:         scope.Contract.Caller(),
		msgValue:          scope.Contract.Value().Bytes32(),
		txGasPrice:        common.BigToHash(evm.TxContext.GasPrice.ToBig()),
		txOrigin:          evm.TxContext.Origin,
		reentrant:         arbmath.BoolToUint32(reentrant),
		storageCacheLimit: stylusStorageCacheLimit(statedb, runCtx),
		cached:            program.cached,
		tracing:           tracingInfo != nil,
	}

	address := contract.Address()
	metrics.GetOrRegisterCounter(fmt.Sprintf("arb/arbos/stylus/program_calls/%s", runCtx.RunModeMetricName()), nil).Inc(1)
	ret, err := callProgram(address, moduleHash, localAsm, scope, evm, tracingInfo, calldata, evmData, goParams, model, runCtx, contract.Code, params, program)
	if len(ret) > 0 && p.ArbosVersion >= gethParams.ArbosVersion_StylusFixes {
		// Ensure that return data costs as least as much as it would in the EVM.
		evmCost := evmMemoryCost(uint64(len(ret)))
		if startingGas < evmCost {
			// Burn all remaining gas for this call. Arbitrum chains do not
			// enable EIP-8037, so the state-gas reservoir is always empty and
			// zeroing it directly matches the EVM's exceptional-halt handling
			// (GasBudget.ExitHalt restores the reservoir to its initial value
			// and books the burn under UsedExecutionGas).
			contract.Gas.ExecutionGas = 0
			contract.Gas.StateGas = 0
			// #nosec G115
			metrics.GetOrRegisterCounter(fmt.Sprintf("arb/arbos/stylus/gas_used/%s", runCtx.RunModeMetricName()), nil).Inc(int64(startingGas))
			return nil, vm.ErrOutOfGas
		}

		maxGasToReturn := startingGas - evmCost
		contract.Gas.ExecutionGas = arbmath.MinInt(contract.Gas.ExecutionGas, maxGasToReturn)
	}

	// #nosec G115
	metrics.GetOrRegisterCounter(fmt.Sprintf("arb/arbos/stylus/gas_used/%s", runCtx.RunModeMetricName()), nil).Inc(int64(startingGas - contract.Gas.ExecutionGas))
	return ret, err
}

// MultiGasUnattributedGasRecorder is implemented by the ArbOS tx processor.
// The ArbOS 60 multi-gas refund is priced from the multi-dimensional gas
// attributed to each call frame, and a Stylus frame that runs out of gas
// before its WASM starts has nothing attributed. Replaying those blocks
// needs the size of that gap.
type MultiGasUnattributedGasRecorder interface {
	RecordMultiGasUnattributedGas(amount uint64)
}

// toWordSize returns the ceiled word size required for memory expansion.
func ToWordSize(size uint64) uint64 {
	if size > math.MaxUint64-31 {
		return math.MaxUint64/32 + 1
	}

	return (size + 31) / 32
}

func evmMemoryCost(size uint64) uint64 {
	// It would take 100GB to overflow this calculation, so no need to worry about that
	words := ToWordSize(size)
	linearCost := words * gethParams.MemoryGas
	squareCost := (words * words) / gethParams.QuadCoeffDiv
	return linearCost + squareCost
}

type fragmentReadCharger struct {
	burner      burn.Burner
	maxCodeSize uint64
}

func newFragmentReadCharger(burner burn.Burner, maxCodeSize uint64) (*fragmentReadCharger, error) {
	if burner == nil {
		if maxCodeSize != 0 {
			return nil, errors.New("maxCodeSize requires fragment read burner")
		}
		return nil, nil
	}
	if maxCodeSize == 0 {
		return nil, errors.New("fragment read burner requires maxCodeSize")
	}
	return &fragmentReadCharger{
		burner:      burner,
		maxCodeSize: maxCodeSize,
	}, nil
}

func (charger *fragmentReadCharger) canReadNewFragment(statedb vm.StateDB, addr common.Address) error {
	if charger == nil {
		return nil
	}
	cost, err := fragmentReadGasCost(statedb.AddressInAccessList(addr), charger.maxCodeSize)
	if err != nil {
		return err
	}
	if charger.burner.GasLeft() < cost {
		return charger.burner.BurnOut()
	}
	return nil
}

func (charger *fragmentReadCharger) chargeForReadingFragment(statedb vm.StateDB, addr common.Address, codeSize uint64) error {
	if charger == nil {
		return nil
	}
	warm := statedb.AddressInAccessList(addr)
	if !warm {
		statedb.AddAddressToAccessList(addr)
	}
	cost, err := fragmentReadGasCost(warm, codeSize)
	if err != nil {
		log.Trace("fragment copy gas overflow", "address", addr, "codeSize", codeSize, "err", err)
		return err
	}
	return charger.burner.Burn(cost)
}

func getWasm(statedb vm.StateDB, program common.Address, params *StylusParams, charger *fragmentReadCharger) ([]byte, error) {
	prefixedWasm := statedb.GetCode(program)
	return getWasmFromContractCode(statedb, prefixedWasm, params, charger)
}

// charger is used to charge gas for reading fragments. If it is present activation is assumed, and activation checks are enforced.
// Only pass a charger if activating the program.
func getWasmFromContractCode(statedb vm.StateDB, prefixedWasm []byte, params *StylusParams, charger *fragmentReadCharger) ([]byte, error) {
	if len(prefixedWasm) == 0 {
		return nil, ProgramNotWasmError()
	}

	if state.IsStylusClassicProgramPrefix(prefixedWasm) {
		return getWasmFromClassicStylus(prefixedWasm, params.MaxWasmSize)
	}

	if params.arbosVersion >= gethParams.ArbosVersion_StylusContractLimit {
		if state.IsStylusRootProgramPrefix(prefixedWasm) {
			return getWasmFromRootStylus(statedb, prefixedWasm, params.MaxWasmSize, params.MaxFragmentCount, params.arbosVersion, charger)
		}

		if state.IsStylusFragmentPrefix(prefixedWasm) {
			return nil, errors.New("fragmented stylus programs cannot be activated directly; activate the root program instead")
		}
	} else {
		return nil, errors.New("specified bytecode is not a Stylus program") // Old arbOS behavior - this is not a solidity error (uses less gas)
	}

	return nil, ProgramNotWasmError()
}

func getWasmFromClassicStylus(data []byte, maxSize uint32) ([]byte, error) {
	wasm, dictByte, err := state.StripStylusPrefix(data)
	if err != nil {
		return nil, err
	}

	dict, err := getStylusCompressionDict(dictByte)
	if err != nil {
		return nil, err
	}

	return arbcompress.DecompressWithDictionary(wasm, int(maxSize), dict)
}

// charger is used to charge gas for reading fragments. If it is present activation is assumed, and activation checks are enforced.
// Only pass a charger if activating the program.
func getWasmFromRootStylus(statedb vm.StateDB, data []byte, maxSize uint32, maxFragments uint8, arbosVersion uint64, charger *fragmentReadCharger) ([]byte, error) {
	root, err := state.NewStylusRoot(data)
	if err != nil {
		return nil, err
	}

	if charger != nil {
		if root.DecompressedLength > maxSize {
			return nil, fmt.Errorf("invalid wasm: decompressedLength %d is greater then MaxWasmSize %d", root.DecompressedLength, maxSize)
		}
		if len(root.Addresses) > int(maxFragments) {
			return nil, fmt.Errorf("invalid wasm: fragment count exceeds limit of %d", maxFragments)
		}
	}

	if len(root.Addresses) == 0 {
		return nil, fmt.Errorf("invalid wasm: fragment count cannot be zero")
	}

	var compressedWasm []byte
	for _, addr := range root.Addresses {
		// Fail before touching state unless the caller can afford a max-sized fragment
		// read; once the fragment length is known, charge only the actual read cost.
		if err := charger.canReadNewFragment(statedb, addr); err != nil {
			return nil, err
		}

		fragCode := statedb.GetCode(addr)
		if err := charger.chargeForReadingFragment(statedb, addr, uint64(len(fragCode))); err != nil {
			return nil, err
		}
		if charger != nil && arbosVersion >= gethParams.ArbosVersion_70 && statedb.HasSelfDestructed(addr) {
			return []byte{}, nil
		}

		payload, err := state.StripStylusFragmentPrefix(fragCode)
		if err != nil {
			return nil, err
		}

		compressedWasm = append(compressedWasm, payload...)
	}

	dict, err := getStylusCompressionDict(root.DictionaryType)
	if err != nil {
		return nil, err
	}

	wasm, err := arbcompress.DecompressWithDictionary(compressedWasm, int(root.DecompressedLength), dict)
	if err != nil {
		return nil, err
	}

	if len(wasm) != int(root.DecompressedLength) {
		return nil, fmt.Errorf("invalid wasm: decompressed length %d does not match expected length %d", len(wasm), root.DecompressedLength)
	}

	return wasm, nil
}

func fragmentReadGasCost(warm bool, codeSize uint64) (uint64, error) {
	var cost uint64
	if warm {
		cost = gethParams.WarmStorageReadCostEIP2929
	} else {
		cost = gethParams.ColdAccountAccessCostEIP2929
	}
	words := ToWordSize(codeSize)
	copyGas, overflow := gethMath.SafeMul(words, gethParams.CopyGas)
	if overflow {
		log.Trace("fragment copy gas overflow", "codeSize", codeSize, "words", words, "copyGas", gethParams.CopyGas)
		return 0, vm.ErrGasUintOverflow
	}
	if cost, overflow = gethMath.SafeAdd(cost, copyGas); overflow {
		log.Trace("fragment copy gas overflow", "codeSize", codeSize, "copyGas", copyGas)
		return 0, vm.ErrGasUintOverflow
	}
	return cost, nil
}

func getStylusCompressionDict(id byte) (arbcompress.Dictionary, error) {
	switch id {
	case 0:
		return arbcompress.EmptyDictionary, nil
	case 1:
		return arbcompress.StylusProgramDictionary, nil
	default:
		return 0, fmt.Errorf("unsupported dictionary type: %d", id)
	}
}

// Gets a program entry, which may be expired or not yet activated.
func (p Programs) getProgram(codeHash common.Hash, time uint64) (Program, error) {
	data, err := p.programs.Get(codeHash)
	program := Program{
		version:       arbmath.BytesToUint16(data[:2]),
		initCost:      arbmath.BytesToUint16(data[2:4]),
		cachedCost:    arbmath.BytesToUint16(data[4:6]),
		footprint:     arbmath.BytesToUint16(data[6:8]),
		activatedAt:   arbmath.BytesToUint24(data[8:11]),
		asmEstimateKb: arbmath.BytesToUint24(data[11:14]),
		cached:        arbmath.BytesToBool(data[14:15]),
	}
	program.ageSeconds = hoursToAge(time, program.activatedAt)
	return program, err
}

// Gets a program entry. Errors if not active.
func (p Programs) getActiveProgram(codeHash common.Hash, time uint64, params *StylusParams) (Program, error) {
	program, err := p.getProgram(codeHash, time)
	if err != nil {
		return program, err
	}
	if program.version == 0 {
		return program, ProgramNotActivatedError()
	}

	// check that the program is up to date
	stylusVersion := params.Version
	if program.version != stylusVersion {
		return program, ProgramNeedsUpgradeError(program.version, stylusVersion)
	}

	// ensure the program hasn't expired
	if program.ageSeconds > arbmath.DaysToSeconds(params.ExpiryDays) {
		return program, ProgramExpiredError(program.ageSeconds)
	}
	return program, nil
}

func (p Programs) setProgram(codehash common.Hash, program Program) error {
	data := common.Hash{}
	copy(data[0:], arbmath.Uint16ToBytes(program.version))
	copy(data[2:], arbmath.Uint16ToBytes(program.initCost))
	copy(data[4:], arbmath.Uint16ToBytes(program.cachedCost))
	copy(data[6:], arbmath.Uint16ToBytes(program.footprint))
	copy(data[8:], arbmath.Uint24ToBytes(program.activatedAt))
	copy(data[11:], arbmath.Uint24ToBytes(program.asmEstimateKb))
	copy(data[14:], arbmath.BoolToBytes(program.cached))
	return p.programs.Set(codehash, data)
}

func (p Programs) programExists(codeHash common.Hash, time uint64, params *StylusParams) (uint16, bool, bool, error) {
	program, err := p.getProgram(codeHash, time)
	if err != nil {
		return 0, false, false, err
	}
	activatedAt := program.activatedAt
	expired := activatedAt == 0 || hoursToAge(time, activatedAt) > arbmath.DaysToSeconds(params.ExpiryDays)
	return program.version, expired, program.cached, err
}

func (p Programs) ProgramKeepalive(codeHash common.Hash, time uint64, params *StylusParams) (*big.Int, error) {
	program, err := p.getActiveProgram(codeHash, time, params)
	if err != nil {
		return nil, err
	}
	if program.ageSeconds < arbmath.DaysToSeconds(params.KeepaliveDays) {
		return nil, ProgramKeepaliveTooSoon(program.ageSeconds)
	}

	stylusVersion := params.Version
	if program.version != stylusVersion {
		return nil, ProgramNeedsUpgradeError(program.version, stylusVersion)
	}

	dataFee, err := p.dataPricer.UpdateModel(program.asmSize(), time)
	if err != nil {
		return nil, err
	}
	program.activatedAt = hoursSinceArbitrum(time)
	return dataFee, p.setProgram(codeHash, program)
}

// Gets whether a program is cached. Note that the program may be expired.
func (p Programs) ProgramCached(codeHash common.Hash) (bool, error) {
	data, err := p.programs.Get(codeHash)
	return arbmath.BytesToBool(data[14:15]), err
}

// Sets whether a program is cached. Errors if trying to cache an expired program.
// `address` must be present if setting cache to true as of ArbOS 31,
// and if `address` is present it must have the specified codeHash.
func (p Programs) SetProgramCached(
	emitEvent func() error,
	db vm.StateDB,
	codeHash common.Hash,
	address common.Address,
	cache bool,
	time uint64,
	params *StylusParams,
	runCtx *core.MessageRunContext,
	debug bool,
) error {
	program, err := p.getProgram(codeHash, time)
	if err != nil {
		return err
	}
	expired := program.ageSeconds > arbmath.DaysToSeconds(params.ExpiryDays)

	if program.version != params.Version && cache {
		return ProgramNeedsUpgradeError(program.version, params.Version)
	}
	if expired && cache {
		return ProgramExpiredError(program.ageSeconds)
	}
	if program.cached == cache {
		return nil
	}
	if err := emitEvent(); err != nil {
		return err
	}

	// pay to cache the program, or to re-cache in case of upcoming revert
	if err := p.programs.Burner().Burn(uint64(program.initCost)); err != nil {
		return err
	}
	moduleHash, err := p.moduleHashes.Get(codeHash)
	if err != nil {
		return err
	}
	if cache {
		// Not passing in an address is supported pre-Verkle, as in Blockchain's ContractCodeWithPrefix method.
		code := db.Reader().Code(common.Address{}, codeHash)
		if len(code) == 0 {
			return fmt.Errorf("code not found for codeHash: %x", codeHash)
		}
		cacheProgram(db, moduleHash, program, address, code, codeHash, params, debug, time, runCtx)
	} else {
		evictProgram(db, moduleHash, program.version, debug, runCtx, expired)
	}
	program.cached = cache
	return p.setProgram(codeHash, program)
}

func (p Programs) DeactivateProgram(
	emitEvent func() error,
	db vm.StateDB,
	codeHash common.Hash,
	time uint64,
	runCtx *core.MessageRunContext,
	debug bool,
) error {
	program, err := p.getProgram(codeHash, time)
	if err != nil {
		return err
	}
	if program.version == 0 {
		return ProgramNotActivatedError()
	}
	if err := emitEvent(); err != nil {
		return err
	}
	moduleHash, err := p.moduleHashes.Get(codeHash)
	if err != nil {
		return err
	}
	if err := p.moduleHashes.Clear(codeHash); err != nil {
		return err
	}
	if err := p.programs.Clear(codeHash); err != nil {
		return err
	}
	if program.cached {
		if err := p.programs.Burner().Burn(uint64(program.initCost)); err != nil {
			return err
		}
		evictProgram(db, moduleHash, program.version, debug, runCtx, false)
	}
	return nil
}

func (p Programs) CodehashVersion(codeHash common.Hash, time uint64, params *StylusParams) (uint16, error) {
	program, err := p.getActiveProgram(codeHash, time, params)
	if err != nil {
		return 0, err
	}
	return program.version, nil
}

// Gets the number of seconds left until expiration. Errors if it's already happened.
func (p Programs) ProgramTimeLeft(codeHash common.Hash, time uint64, params *StylusParams) (uint64, error) {
	program, err := p.getActiveProgram(codeHash, time, params)
	if err != nil {
		return 0, err
	}
	age := hoursToAge(time, program.activatedAt)
	expirySeconds := arbmath.DaysToSeconds(params.ExpiryDays)
	if age > expirySeconds {
		return 0, ProgramExpiredError(age)
	}
	return arbmath.SaturatingUSub(expirySeconds, age), nil
}

func (p Programs) ProgramInitGas(codeHash common.Hash, time uint64, params *StylusParams) (uint64, uint64, error) {
	program, err := p.getActiveProgram(codeHash, time, params)
	cachedGas := program.cachedGas(params)
	initGas := program.initGas(params)
	if params.Version > 1 {
		initGas += cachedGas
	}
	return initGas, cachedGas, err
}

func (p Programs) ProgramMemoryFootprint(codeHash common.Hash, time uint64, params *StylusParams) (uint16, error) {
	program, err := p.getActiveProgram(codeHash, time, params)
	return program.footprint, err
}

func (p Programs) ProgramAsmSize(codeHash common.Hash, time uint64, params *StylusParams) (uint32, error) {
	program, err := p.getActiveProgram(codeHash, time, params)
	if err != nil {
		return 0, err
	}
	return program.asmSize(), nil
}

func (p Program) asmSize() uint32 {
	return arbmath.SaturatingUMul(p.asmEstimateKb.ToUint32(), 1024)
}

func (p Program) initGas(params *StylusParams) uint64 {
	base := uint64(params.MinInitGas) * MinInitGasUnits
	dyno := arbmath.SaturatingUMul(uint64(p.initCost), uint64(params.InitCostScalar)*CostScalarPercent)
	return arbmath.SaturatingUAdd(base, arbmath.DivCeil(dyno, 100))
}

func (p Program) cachedGas(params *StylusParams) uint64 {
	base := uint64(params.MinCachedInitGas) * MinCachedGasUnits
	dyno := arbmath.SaturatingUMul(uint64(p.cachedCost), uint64(params.CachedCostScalar)*CostScalarPercent)
	return arbmath.SaturatingUAdd(base, arbmath.DivCeil(dyno, 100))
}

type ProgParams struct {
	Version   uint16
	MaxDepth  uint32
	InkPrice  uint24
	DebugMode bool
}

func (p Programs) progParams(version uint16, debug bool, params *StylusParams) *ProgParams {
	return &ProgParams{
		Version:   version,
		MaxDepth:  params.MaxStackDepth,
		InkPrice:  params.InkPrice,
		DebugMode: debug,
	}
}

type EvmData struct {
	arbosVersion      uint64
	blockBasefee      common.Hash
	chainId           uint64
	blockCoinbase     common.Address
	blockGasLimit     uint64
	blockNumber       uint64
	blockTimestamp    uint64
	contractAddress   common.Address
	moduleHash        common.Hash
	msgSender         common.Address
	msgValue          common.Hash
	txGasPrice        common.Hash
	txOrigin          common.Address
	reentrant         uint32
	storageCacheLimit uint32
	cached            bool
	tracing           bool
}

type activationInfo struct {
	moduleHash    common.Hash
	initGas       uint16
	cachedInitGas uint16
	asmEstimate   uint32
	footprint     uint16
}

type userStatus uint8

const (
	userSuccess userStatus = iota
	userRevert
	userFailure
	userOutOfInk
	userOutOfStack
	userNativeStackOverflow
	userStorageCacheLimitExceeded
	userSystemError
)

func (status userStatus) toResult(data []byte, _debug bool) ([]byte, string, error) {
	msg := arbutil.ToStringOrHex(data)
	switch status {
	case userSuccess:
		return data, "", nil
	case userRevert:
		return data, msg, vm.ErrExecutionReverted
	case userFailure:
		return nil, msg, vm.ErrExecutionReverted
	case userOutOfInk:
		return nil, "", vm.ErrOutOfGas
	case userOutOfStack:
		return nil, "", vm.ErrDepth
	case userNativeStackOverflow:
		// This should never be reached — callProgram panics
		// before calling toResult when status is userNativeStackOverflow.
		log.Error("unexpected userNativeStackOverflow in toResult", "data", msg)
		return nil, "", ErrNativeStackOverflow
	case userSystemError:
		log.Error("unexpected userSystemError in toResult", "data", msg)
		return nil, msg, ErrStylusSystem
	case userStorageCacheLimitExceeded:
		return nil, ErrStorageCacheLimitExceeded.Error(), ErrStorageCacheLimitExceeded
	default:
		log.Error("program errored with unknown status", "status", status, "data", msg)
		return nil, msg, vm.ErrExecutionReverted
	}
}

// Hours since Arbitrum began, rounded down.
func hoursSinceArbitrum(time uint64) uint24 {
	return arbmath.SaturatingUUCast[uint24]((arbmath.SaturatingUSub(time, ArbitrumStartTime)) / 3600)
}

// Computes program age in seconds from the hours passed since Arbitrum began.
func hoursToAge(time uint64, hours uint24) uint64 {
	seconds := arbmath.SaturatingUMul(uint64(hours), 3600)
	activatedAt := arbmath.SaturatingUAdd(ArbitrumStartTime, seconds)
	return arbmath.SaturatingUSub(time, activatedAt)
}
