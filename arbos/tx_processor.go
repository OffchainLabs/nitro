// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbos

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/arbitrum/filter"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/arbosState"
	"github.com/offchainlabs/nitro/arbos/l1pricing"
	"github.com/offchainlabs/nitro/arbos/programs"
	"github.com/offchainlabs/nitro/arbos/retryables"
	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/util/arbmath"
)

var arbosAddress = types.ArbosAddress

var _ programs.MultiGasUnattributedGasRecorder = (*TxProcessor)(nil)

const GasEstimationL1PricePadding arbmath.Bips = 11000 // pad estimates by 10%

// A TxProcessor is created and freed for every L2 transaction.
// It tracks state for ArbOS, allowing it infuence in Geth's tx processing.
// Public fields are accessible in precompiles.
type TxProcessor struct {
	msg              *core.Message
	state            *arbosState.ArbosState
	PosterFee        *big.Int // set once in GasChargingHook to track L1 calldata costs
	posterGas        uint64
	computeHoldGas   uint64 // amount of gas temporarily held to prevent compute from exceeding the gas limit
	delayedInbox     bool   // whether this tx was submitted through the delayed inbox
	Contracts        []*vm.Contract
	Programs         map[common.Address]uint      // # of distinct context spans for each program
	stylusCallDepth  uint16                       // # of Stylus frames currently on the call stack
	arbNodeConfig    *programs.StylusTargetConfig // resolved once at construction; nil if unset
	TopTxType        *byte                        // set once in StartTxHook
	evm              *vm.EVM
	CurrentRetryable *common.Hash
	CurrentRefundTo  *common.Address

	// Gas consumed by Stylus frames that the ArbOS 60 multi-gas refund leaves
	// out of the multi-dimensional gas total. See RecordMultiGasUnattributedGas.
	multiGasUnattributedGas uint64

	// Caches for the latest L1 block number and hash,
	// for the NUMBER and BLOCKHASH opcodes.
	cachedL1BlockNumber *uint64
	cachedL1BlockHashes map[uint64]common.Hash
}

func NewTxProcessor(evm *vm.EVM, msg *core.Message) *TxProcessor {
	tracingInfo := util.NewTracingInfo(evm, msg.From, arbosAddress, util.TracingBeforeEVM)
	arbosState := arbosState.OpenSystemArbosStateOrPanic(evm.StateDB, tracingInfo, false)
	return &TxProcessor{
		msg:                 msg,
		state:               arbosState,
		PosterFee:           new(big.Int),
		posterGas:           0,
		delayedInbox:        evm.Context.Coinbase != l1pricing.BatchPosterAddress,
		Contracts:           []*vm.Contract{},
		Programs:            make(map[common.Address]uint),
		arbNodeConfig:       programs.GetStylusConfig(evm.StateDB),
		TopTxType:           nil,
		evm:                 evm,
		CurrentRetryable:    nil,
		CurrentRefundTo:     nil,
		cachedL1BlockNumber: nil,
		cachedL1BlockHashes: make(map[uint64]common.Hash),
	}
}

func (p *TxProcessor) PushContract(contract *vm.Contract) {
	p.Contracts = append(p.Contracts, contract)

	if !contract.IsDelegateOrCallcode() {
		p.Programs[contract.Address()]++
	}
}

func (p *TxProcessor) PopContract() {
	newLen := len(p.Contracts) - 1
	popped := p.Contracts[newLen]
	p.Contracts = p.Contracts[:newLen]

	if !popped.IsDelegateOrCallcode() {
		p.Programs[popped.Address()]--
	}
}

// Attempts to subtract up to `take` from `pool` without going negative.
// Returns the amount subtracted from `pool`.
func takeFunds(pool *big.Int, take *big.Int) *big.Int {
	if take.Sign() < 0 {
		panic("Attempted to take a negative amount of funds")
	}
	if arbmath.BigLessThan(pool, take) {
		oldPool := new(big.Int).Set(pool)
		pool.Set(common.Big0)
		return oldPool
	}
	pool.Sub(pool, take)
	return new(big.Int).Set(take)
}

func (p *TxProcessor) ExecuteWASM(scope *vm.ScopeContext, input []byte, evm *vm.EVM) ([]byte, error) {
	contract := scope.Contract
	acting := contract.Address()

	// Node-level Stylus call-depth cap (ArbNodeConfig.MaxStylusCallDepth).
	// Only the REJECT is off-chain-gated (IsExecutedOnChain → exempt).
	// Config is resolved once per tx in NewTxProcessor to keep this path
	// off the statedb interface.
	if cfg := p.arbNodeConfig; cfg != nil && cfg.MaxStylusCallDepth > 0 {
		if runCtx := p.RunContext(); runCtx != nil && !runCtx.IsExecutedOnChain() &&
			p.stylusCallDepth >= cfg.MaxStylusCallDepth {
			log.Info("stylus call depth limit exceeded",
				"depth", p.stylusCallDepth, "limit", cfg.MaxStylusCallDepth, "contract", acting)
			return nil, programs.ErrStylusCallDepthExceeded
		}
	}
	p.stylusCallDepth++
	defer func() { p.stylusCallDepth-- }()

	var tracingInfo *util.TracingInfo
	if evm.Config.Tracer != nil {
		caller := contract.Caller()
		tracingInfo = util.NewTracingInfo(evm, caller, acting, util.TracingDuringEVM)
	}

	// reentrant if more than one open same-actor context span exists
	reentrant := p.Programs[acting] > 1

	return p.state.Programs().CallProgram(
		scope,
		p.evm.StateDB,
		evm,
		tracingInfo,
		input,
		reentrant,
		p.RunContext(),
	)
}

// emitSkippedCallFrame fakes a balanced top-level call frame for txs whose real
// evm.Call/evm.Create is skipped: the deposit/retryable error short-circuits in
// StartTxHook (endTxNow=true) and the pre-recorded-revert / onchain-filtered paths in
// RevertedTxHook (vmerr != nil). Without it the tracer's callstack never gets its single
// top-level frame, so callTracer/erc7562Tracer fail in GetResult with "incorrect number of
// top-level calls" and flatCallTracer with "invalid number of calls".
//
// It emits OnEnter immediately followed by OnExit (no body in between) — the EVM-skipped
// analogue of the pair a real evm.Call produces, including the vm.VMErrorFromErr wrapping
// on the error. Because the pair is back-to-back with no statedb ops between, the tracing
// journal's revert (on reverted=true) iterates zero entries and is a no-op; callers must
// therefore invoke this as the LAST statement before the skip-return, after any nonce/gas
// mutation. depth is evm.Depth()==0 at every such site.
//
// reverted is true whenever err != nil: these paths do no EVM work and surface as failed
// txs, so the frame mirrors a reverted top-level call. (The deposit/internal/submit-retryable
// success paths use startTracer instead, which reports reverted=false because they do apply
// ArbOS state changes.) A nil tracer makes this a no-op. A nil `to` is a contract creation:
// it is traced as CREATE (matching a real evm.Create) with a zero address, since the
// would-be contract address is unknown for a skipped creation.
func (p *TxProcessor) emitSkippedCallFrame(to *common.Address, gasUsed uint64, err error) {
	tracer := p.evm.Config.Tracer
	if tracer == nil {
		return
	}
	typ := vm.CALL
	dest := common.Address{}
	if to != nil {
		dest = *to
	} else {
		typ = vm.CREATE
	}
	depth := p.evm.Depth()
	if tracer.OnEnter != nil {
		tracer.OnEnter(depth, byte(typ), p.msg.From, dest, p.msg.Data, p.msg.GasLimit, p.msg.Value.ToBig())
	}
	if tracer.OnExit != nil {
		// Wrap with VMErrorFromErr to match the real evm.Call (core/vm/evm.go), so tracers
		// that read ErrorCode()/type-assert *vm.VMError treat this skipped frame like a real
		// reverted call rather than diverging on the raw *core.ErrFilteredTx.
		tracer.OnExit(depth, nil, gasUsed, vm.VMErrorFromErr(err), err != nil)
	}
}

//nolint:staticcheck
func (p *TxProcessor) StartTxHook() (endTxNow bool, gasUsed uint64, err error, returnData []byte) {
	// This hook is called before gas charging and will end the state transition if endTxNow is set to true
	// Hence, we must charge for any l2 resources if endTxNow is returned true

	underlyingTx := p.msg.Tx
	if underlyingTx == nil {
		return false, 0, nil, nil
	}

	evm := p.evm
	var tracingInfo *util.TracingInfo
	tipe := underlyingTx.Type()
	p.TopTxType = &tipe

	startTracer := func() func() {
		tracer := evm.Config.Tracer
		if tracer == nil {
			return func() {}
		}
		from := p.msg.From
		if tracer.OnEnter != nil {
			tracer.OnEnter(evm.Depth(), byte(vm.CALL), from, *p.msg.To, p.msg.Data, p.msg.GasLimit, p.msg.Value.ToBig())
		}
		evm.IncrementDepth() // fake a call

		tracingInfo = util.NewTracingInfo(evm, from, *p.msg.To, util.TracingDuringEVM)
		p.state = arbosState.OpenSystemArbosStateOrPanic(evm.StateDB, tracingInfo, false)

		return func() {
			evm.DecrementDepth() // fake the return to the first faked call
			if tracer.OnExit != nil {
				tracer.OnExit(evm.Depth(), nil, p.state.Burner.Burned(), nil, false)
			}

			tracingInfo = util.NewTracingInfo(evm, from, *p.msg.To, util.TracingAfterEVM)
			p.state = arbosState.OpenSystemArbosStateOrPanic(evm.StateDB, tracingInfo, false)
		}
	}

	switch tx := underlyingTx.GetInner().(type) {
	case *types.ArbitrumDepositTx:
		from := p.msg.From
		to := p.msg.To
		value := p.msg.Value
		if to == nil {
			depErr := errors.New("eth deposit has no To address")
			p.emitSkippedCallFrame(nil, 0, depErr)
			return true, 0, depErr, nil
		}
		// Check if this deposit tx is in the onchain filter.
		// Deposits return endTxNow=true so RevertedTxHook (which normally
		// handles filtered txs) is never reached. We must check here instead.
		txHash := underlyingTx.Hash()
		var txnErr error
		if p.state.FilteredTransactions().IsFilteredFree(txHash) {
			recipient, err := p.state.FilteredFundsRecipientOrDefault()
			if err != nil {
				p.emitSkippedCallFrame(to, 0, err)
				return true, 0, err, nil
			}
			to = &recipient
			txnErr = &core.ErrFilteredOnChain{TxHash: txHash}
		}
		util.MintBalance(&from, value.ToBig(), evm, util.TracingBeforeEVM, tracing.BalanceIncreaseDeposit)
		defer (startTracer())()
		// This transfer is necessary because we don't actually invoke the EVM.
		// It is not traced through the Arbitrum tracer because it is
		// represented as the outer eth transaction, and it emits no EIP-7708
		// log because the mint above is not logged either.
		// Since MintBalance already called AddBalance on `from`,
		// we don't have EIP-161 concerns around not touching `from`.
		evm.StateDB.SubBalance(from, value, tracing.BalanceChangeTransfer)
		evm.StateDB.AddBalance(*to, value, tracing.BalanceChangeTransfer)
		return true, 0, txnErr, nil
	case *types.ArbitrumInternalTx:
		defer (startTracer())()
		if p.msg.From != arbosAddress {
			return true, 0, errors.New("internal tx not from arbAddress"), nil
		}
		err = ApplyInternalTxUpdate(tx, p.state, evm)
		return true, 0, err, nil
	case *types.ArbitrumSubmitRetryableTx:
		defer (startTracer())()
		statedb := evm.StateDB
		ticketId := underlyingTx.Hash()

		escrow := retryables.RetryableEscrowAddress(ticketId)
		networkFeeAccount, _ := p.state.NetworkFeeAccount()
		from := tx.From
		scenario := util.TracingDuringEVM

		// Check if this transaction is in the onchain filter. If so, redirect FeeRefundAddr
		// and Beneficiary to the filteredFundsRecipient (or networkFeeAccount as fallback).
		// filteredErr is set as result.Err so that PostTxFilter can detect the tx was
		// already handled by the onchain filter and skip halting.
		var filteredErr error
		isFiltered := false
		if p.state.FilteredTransactions().IsFilteredFree(ticketId) {
			recipient, err := p.state.FilteredFundsRecipientOrDefault()
			if err != nil {
				return true, 0, err, nil
			}
			// For symmetry with other filtered tx paths, deletion from the onchain filter
			// is handled by the external tx authority service rather than here.
			// Note: deletion here *would* be committed despite the ErrFilteredOnChain in
			// result.Err, because endTxNow=true means the outer error is nil and state
			// is not reverted. May move to direct deletion here in future.
			// p.state.FilteredTransactions().DeleteFree(ticketId)
			tx.FeeRefundAddr = recipient
			tx.Beneficiary = recipient
			isFiltered = true
			filteredErr = &core.ErrFilteredOnChain{TxHash: ticketId}
		}

		// For onchain-filtered txs, result.Err must be ErrFilteredOnChain even when
		// submission fails, so PostTxFilter treats the tx as already handled and the
		// delayed sequencer can advance past it.
		filteredErrOr := func(err error) error {
			if isFiltered {
				return filteredErr
			}
			return err
		}

		// mint funds with the deposit, then charge fees later
		availableRefund := new(big.Int).Set(tx.DepositValue)
		takeFunds(availableRefund, tx.RetryValue)
		util.MintBalance(&tx.From, tx.DepositValue, evm, scenario, tracing.BalanceIncreaseDeposit)

		transfer := func(from, to *common.Address, amount *big.Int, reason tracing.BalanceChangeReason) error {
			return util.TransferBalance(from, to, amount, evm, scenario, reason)
		}

		// Report addresses to the address filter as they receive funds or become
		// able to receive funds from this retryable. Also touch the de-aliased
		// address to catch L1 contract addresses aliased by the Inbox contract.
		// TouchAddress is a no-op unless an address checker is installed.
		touch := func(addr common.Address, reason filter.FilterReasonType, dealiasedReason filter.FilterReasonType) {
			statedb.TouchAddress(&filter.FilteredAddressWithReason{Address: addr, FilterReason: filter.FilterReason{Reason: reason, EventRuleMatch: nil}})
			statedb.TouchAddress(&filter.FilteredAddressWithReason{Address: util.InverseRemapL1Address(addr), FilterReason: filter.FilterReason{Reason: dealiasedReason, EventRuleMatch: nil}})
		}
		touchedFeeRefundAddr := false
		touchFeeRefundAddr := func() {
			if touchedFeeRefundAddr {
				return
			}
			touch(tx.FeeRefundAddr, filter.ReasonRetryableFeeRefund, filter.ReasonDealiasedRetryableFeeRefund)
			touchedFeeRefundAddr = true
		}

		// check that the user has enough balance to pay for the max submission fee
		balanceAfterMint := evm.StateDB.GetBalance(tx.From)
		if balanceAfterMint.ToBig().Cmp(tx.MaxSubmissionFee) < 0 {
			err := fmt.Errorf(
				"insufficient funds for max submission fee: address %v have %v want %v",
				tx.From, balanceAfterMint, tx.MaxSubmissionFee,
			)
			return true, 0, filteredErrOr(err), nil
		}

		submissionFee := retryables.RetryableSubmissionFee(len(tx.RetryData), tx.L1BaseFee)
		if arbmath.BigLessThan(tx.MaxSubmissionFee, submissionFee) {
			// should be impossible as this is checked at L1
			err := fmt.Errorf(
				"max submission fee %v is less than the actual submission fee %v",
				tx.MaxSubmissionFee, submissionFee,
			)
			return true, 0, filteredErrOr(err), nil
		}

		// collect the submission fee
		if err := transfer(&tx.From, &networkFeeAccount, submissionFee, tracing.BalanceIncreaseNetworkFee); err != nil {
			// should be impossible as we just checked that they have enough balance for the max submission fee,
			// and we also checked that the max submission fee is at least the actual submission fee
			log.Error("failed to transfer submissionFee", "err", err)
			return true, 0, filteredErrOr(err), nil
		}
		withheldSubmissionFee := takeFunds(availableRefund, submissionFee)

		// refund excess submission fee
		submissionFeeRefund := takeFunds(availableRefund, arbmath.BigSub(tx.MaxSubmissionFee, submissionFee))
		if err := transfer(&tx.From, &tx.FeeRefundAddr, submissionFeeRefund, tracing.BalanceChangeTransferRetryableExcessRefund); err != nil {
			// should never happen as from's balance should be at least availableRefund at this point
			log.Error("failed to transfer submissionFeeRefund", "err", err)
		} else if submissionFeeRefund.Sign() > 0 {
			touchFeeRefundAddr()
		}

		// move the callvalue into escrow
		if callValueErr := transfer(&tx.From, &escrow, tx.RetryValue, tracing.BalanceChangeEscrowTransfer); callValueErr != nil {
			// The sender doesn't have enough balance to pay for the retryable's callvalue.
			// Since we can't create the retryable, we should refund the submission fee.
			// First, we give the submission fee back to the transaction sender:
			if err := transfer(&networkFeeAccount, &tx.From, submissionFee, tracing.BalanceChangeTransferNetworkRefund); err != nil {
				log.Error("failed to refund submissionFee", "err", err)
			}
			// Then, as limited by availableRefund, we attempt to move the refund to the fee refund address.
			// If the deposit value was lower than the submission fee, only some (or none) of the submission fee may be moved.
			// In that case, any amount up to the deposit value will be refunded to the fee refund address,
			// with the rest remaining in the transaction sender's address (as that's where the funds were pulled from).
			if err := transfer(&tx.From, &tx.FeeRefundAddr, withheldSubmissionFee, tracing.BalanceChangeTransferRetryableExcessRefund); err != nil {
				log.Error("failed to refund withheldSubmissionFee", "err", err)
			} else if withheldSubmissionFee.Sign() > 0 {
				touchFeeRefundAddr()
			}
			return true, 0, filteredErrOr(callValueErr), nil
		}

		time := evm.Context.Time
		timeout := time + retryables.RetryableLifetimeSeconds

		// we charge for creating the retryable and reaping the next expired one on L1
		retryable, err := p.state.RetryableState().CreateRetryable(
			ticketId,
			timeout,
			tx.From,
			tx.RetryTo,
			tx.RetryValue,
			tx.Beneficiary,
			tx.RetryData,
		)
		p.state.Restrict(err)

		// The retryable now exists: the beneficiary can receive the escrowed
		// callvalue on cancel, RetryTo is called on redeem, and FeeRefundAddr
		// receives gas refunds.
		touch(tx.Beneficiary, filter.ReasonRetryableBeneficiary, filter.ReasonDealiasedRetryableBeneficiary)
		touchFeeRefundAddr()
		if tx.RetryTo != nil {
			statedb.TouchAddress(&filter.FilteredAddressWithReason{Address: *tx.RetryTo, FilterReason: filter.FilterReason{Reason: filter.ReasonRetryableTo, EventRuleMatch: nil}})
		}

		err = EmitTicketCreatedEvent(evm, ticketId)
		if err != nil {
			log.Error("failed to emit TicketCreated event", "err", err)
		}

		balance := statedb.GetBalance(tx.From)
		// evm.Context.BaseFee is already lowered to 0 when vm runs with NoBaseFee flag and 0 gas price
		effectiveBaseFee := evm.Context.BaseFee
		usergas := p.msg.GasLimit

		maxGasCost := arbmath.BigMulByUint(tx.GasFeeCap, usergas)
		maxFeePerGasTooLow := arbmath.BigLessThan(tx.GasFeeCap, effectiveBaseFee)
		if arbmath.BigLessThan(balance.ToBig(), maxGasCost) || usergas < params.TxGas || maxFeePerGasTooLow {
			// User either specified too low of a gas fee cap, didn't have enough balance to pay for gas,
			// or the specified gas limit is below the minimum transaction gas cost.
			// Either way, attempt to refund the gas costs, since we're not doing the auto-redeem.
			gasCostRefund := takeFunds(availableRefund, maxGasCost)
			if err := transfer(&tx.From, &tx.FeeRefundAddr, gasCostRefund, tracing.BalanceChangeTransferRetryableExcessRefund); err != nil {
				// should never happen as from's balance should be at least availableRefund at this point
				log.Error("failed to transfer gasCostRefund", "err", err)
			}
			return true, 0, filteredErr, ticketId.Bytes()
		}

		// pay for the retryable's gas and update the pools
		gascost := arbmath.BigMulByUint(effectiveBaseFee, usergas)
		networkCost := gascost
		if p.state.ArbOSVersion() >= params.ArbosVersion_11 {
			infraFeeAccount, err := p.state.InfraFeeAccount()
			p.state.Restrict(err)
			if infraFeeAccount != (common.Address{}) {
				minBaseFee, err := p.state.L2PricingState().MinBaseFeeWei()
				p.state.Restrict(err)
				infraFee := arbmath.BigMin(minBaseFee, effectiveBaseFee)
				infraCost := arbmath.BigMulByUint(infraFee, usergas)
				infraCost = takeFunds(networkCost, infraCost)
				if err := transfer(&tx.From, &infraFeeAccount, infraCost, tracing.BalanceIncreaseInfraFee); err != nil {
					log.Error("failed to transfer gas cost to infrastructure fee account", "err", err)
					return true, 0, filteredErr, ticketId.Bytes()
				}
			}
		}
		if arbmath.BigGreaterThan(networkCost, common.Big0) {
			if err := transfer(&tx.From, &networkFeeAccount, networkCost, tracing.BalanceIncreaseNetworkFee); err != nil {
				// should be impossible because we just checked the tx.From balance
				log.Error("failed to transfer gas cost to network fee account", "err", err)
				return true, 0, filteredErr, ticketId.Bytes()
			}
		}

		withheldGasFunds := takeFunds(availableRefund, gascost) // gascost is conceptually charged before the gas price refund
		gasPriceRefund := arbmath.BigMulByUint(arbmath.BigSub(tx.GasFeeCap, effectiveBaseFee), tx.Gas)
		if gasPriceRefund.Sign() < 0 {
			// This should only be possible during gas estimation mode
			gasPriceRefund.SetInt64(0)
		}
		gasPriceRefund = takeFunds(availableRefund, gasPriceRefund)
		if err := transfer(&tx.From, &tx.FeeRefundAddr, gasPriceRefund, tracing.BalanceChangeTransferRetryableExcessRefund); err != nil {
			log.Error("failed to transfer gasPriceRefund", "err", err)
		}
		availableRefund.Add(availableRefund, withheldGasFunds)
		availableRefund.Add(availableRefund, withheldSubmissionFee)

		// For filtered retryables, skip auto-redeem scheduling. The retryable
		// is created with a redirected beneficiary who can redeem manually.
		// This prevents the auto-redeem from executing calls against
		// potentially filtered addresses.
		if isFiltered {
			return true, usergas, filteredErr, ticketId.Bytes()
		}

		// emit RedeemScheduled event
		retryTxInner, err := retryable.MakeTx(
			underlyingTx.ChainId(),
			0,
			effectiveBaseFee,
			usergas,
			ticketId,
			tx.FeeRefundAddr,
			availableRefund,
			submissionFee,
		)
		p.state.Restrict(err)

		_, err = retryable.IncrementNumTries()
		p.state.Restrict(err)

		err = EmitReedeemScheduledEvent(
			evm,
			usergas,
			retryTxInner.Nonce,
			ticketId,
			types.NewTx(retryTxInner).Hash(),
			tx.FeeRefundAddr,
			availableRefund,
			submissionFee,
		)
		if err != nil {
			log.Error("failed to emit RedeemScheduled event", "err", err)
		}

		if tracer := evm.Config.Tracer; tracer != nil {
			redeem, err := util.PackArbRetryableTxRedeem(ticketId)
			if err == nil {
				tracingInfo.MockCall(redeem, usergas, from, types.ArbRetryableTxAddress, common.Big0)
			} else {
				log.Error("failed to abi-encode auto-redeem", "err", err)
			}
		}

		return true, usergas, nil, ticketId.Bytes()
	case *types.ArbitrumRetryTx:
		// Unlike the deposit/internal/submit-retryable cases above, this case does not
		// run startTracer: a successful redeem returns endTxNow=false and the real EVM
		// call supplies the top-level frame. The endTxNow=true error returns below skip
		// the EVM, so they must fake a balanced frame to keep the tracer callstack valid.
		retryable, err := p.state.RetryableState().OpenRetryable(tx.TicketId, p.evm.Context.Time)
		if err != nil {
			p.emitSkippedCallFrame(p.msg.To, 0, err)
			return true, 0, err, nil
		}
		if retryable == nil {
			retryErr := fmt.Errorf("retryable with ticketId: %v not found", tx.TicketId)
			p.emitSkippedCallFrame(p.msg.To, 0, retryErr)
			return true, 0, retryErr, nil
		}

		// Transfer callvalue from escrow
		escrow := retryables.RetryableEscrowAddress(tx.TicketId)
		scenario := util.TracingBeforeEVM
		if err := util.TransferBalance(&escrow, &tx.From, tx.Value, evm, scenario, tracing.BalanceChangeEscrowTransfer); err != nil {
			p.emitSkippedCallFrame(p.msg.To, 0, err)
			return true, 0, err, nil
		}

		// The redeemer has pre-paid for this tx's gas
		prepaid := arbmath.BigMulByUint(evm.Context.BaseFee, tx.Gas)
		util.MintBalance(&tx.From, prepaid, evm, scenario, tracing.BalanceIncreasePrepaid)
		ticketId := tx.TicketId
		refundTo := tx.RefundTo
		p.CurrentRetryable = &ticketId
		p.CurrentRefundTo = &refundTo
	}
	return false, 0, nil, nil
}

// GetPosterGas converts a poster's L1 calldata cost (in wei) into an equivalent
// number of L2 gas units at the given gas price. This allows the 1-dimensional
// gas model to account for L1 costs alongside L2 compute costs.
//
// During gas estimation, both the gas price and poster cost are adjusted
// conservatively: the price is reduced to 7/8 of the current value (simulating
// congestion) but floored at the minimum base fee, and the poster cost is padded
// by GasEstimationL1PricePadding to guard against L1 gas price increases between
// estimation and execution.
func GetPosterGas(state *arbosState.ArbosState, gasPrice *big.Int, runCtx *core.MessageRunContext, posterCost *big.Int) uint64 {
	if runCtx.IsGasEstimation() {
		// Suggest the amount of gas needed for a given amount of ETH is higher in case of congestion.
		// This will help the user pad the total they'll pay in case the price rises a bit.
		// Note, reducing the poster cost will increase share the network fee gets, not reduce the total.

		minGasPrice, _ := state.L2PricingState().MinBaseFeeWei()

		adjustedPrice := arbmath.BigMulByFrac(gasPrice, 7, 8) // assume congestion
		if arbmath.BigLessThan(adjustedPrice, minGasPrice) {
			adjustedPrice = minGasPrice
		}
		gasPrice = adjustedPrice

		// Pad the L1 cost in case the L1 gas price rises
		posterCost = arbmath.BigMulByBips(posterCost, GasEstimationL1PricePadding)
	}

	return arbmath.BigToUintSaturating(arbmath.BigDiv(posterCost, gasPrice))
}

func (p *TxProcessor) GasChargingHook(gasRemaining *uint64, intrinsicGas uint64) (common.Address, error) {
	// Because a user pays a 1-dimensional gas price, we must re-express poster L1 calldata costs
	// as if the user was buying an equivalent amount of L2 compute gas. This hook determines what
	// that cost looks like, ensuring the user can pay and saving the result for later reference.

	var gasNeededToStartEVM uint64
	tipReceipient, _ := p.state.NetworkFeeAccount()
	var basefee *big.Int
	if p.evm.Context.BaseFeeInBlock != nil {
		basefee = p.evm.Context.BaseFeeInBlock
	} else {
		basefee = p.evm.Context.BaseFee
	}

	var poster common.Address
	if !p.msg.TxRunContext.IsExecutedOnChain() {
		poster = l1pricing.BatchPosterAddress
	} else {
		poster = p.evm.Context.Coinbase
	}

	if p.msg.TxRunContext.IsExecutedOnChain() {
		p.msg.SkipL1Charging = false
	}
	if basefee.Sign() > 0 && !p.msg.SkipL1Charging {
		// When tips are collected, use the full gas price to convert poster L1 costs into gas
		// units. This avoids overcharging the user for the tip on the poster's data gas, since
		// each gas unit is worth more when tips are collected.
		actualGasPrice := p.GetPaidGasPrice()
		if actualGasPrice.Sign() == 0 { // fall back to basefee, in case of no paid gas price
			actualGasPrice = basefee
		}

		brotliCompressionLevel, err := p.state.BrotliCompressionLevel()
		if err != nil {
			return common.Address{}, fmt.Errorf("failed to get brotli compression level: %w", err)
		}
		posterCost, calldataUnits := p.state.L1PricingState().PosterDataCost(p.msg, poster, brotliCompressionLevel)
		if calldataUnits > 0 {
			p.state.Restrict(p.state.L1PricingState().AddToUnitsSinceUpdate(calldataUnits))
		}
		p.posterGas = GetPosterGas(p.state, actualGasPrice, p.msg.TxRunContext, posterCost)
		p.PosterFee = arbmath.BigMulByUint(actualGasPrice, p.posterGas) // round down
		gasNeededToStartEVM = p.posterGas
	}

	if *gasRemaining < gasNeededToStartEVM {
		// the user couldn't pay for call data, so give up
		return tipReceipient, core.ErrIntrinsicGas
	}
	*gasRemaining -= gasNeededToStartEVM

	if !p.msg.TxRunContext.IsEthcall() {
		var max uint64
		var err error
		if p.state.ArbOSVersion() < params.ArbosVersion_50 {
			// Before ArbOS 50, cap transaction gas to the block gas limit.
			max, err = p.state.L2PricingState().PerBlockGasLimit()
			if err != nil {
				return tipReceipient, err
			}
		} else {
			// ArbOS 50 implements a EIP-7825-like per-transaction limit.
			max, err = p.state.L2PricingState().PerTxGasLimit()
			if err != nil {
				return tipReceipient, err
			}
			// Reduce the max by intrinsicGas because it was already charged
			max = arbmath.SaturatingUSub(max, intrinsicGas)
		}
		if *gasRemaining > max {
			p.computeHoldGas = *gasRemaining - max
			*gasRemaining = max
		}
	}

	return tipReceipient, nil
}

func (p *TxProcessor) RunContext() *core.MessageRunContext {
	return p.msg.TxRunContext
}

func (p *TxProcessor) NonrefundableGas() uint64 {
	// EVM-incentivized activity like freeing storage should only refund amounts paid to the network address,
	// which represents the overall burden to node operators. A poster's costs, then, should not be eligible
	// for this refund.
	return p.posterGas
}

func (p *TxProcessor) HeldGas() uint64 {
	// Gas held back to limit computation, Must be refunded as soon as computation is complete.
	return p.computeHoldGas
}

func (p *TxProcessor) EndTxHook(gasLeft uint64, gasUsedBeforeRefund uint64, gasRefund uint64, success bool) {
	underlyingTx := p.msg.Tx
	networkFeeAccount, _ := p.state.NetworkFeeAccount()
	scenario := util.TracingAfterEVM

	if gasLeft > p.msg.GasLimit {
		panic("Tx somehow refunds gas after computation")
	}
	gasUsed := p.msg.GasLimit - gasLeft

	var basefee *big.Int
	if p.evm.Context.BaseFeeInBlock != nil {
		basefee = p.evm.Context.BaseFeeInBlock
	} else {
		basefee = p.evm.Context.BaseFee
	}

	// ArbOS 60 pays a multi-gas refund: the gas priced at the block base fee
	// minus the same gas priced per resource. No chain ever configured
	// multi-gas constraints, so every resource falls back to the state base
	// fee, which the start-of-block internal tx has already advanced to the
	// next block's value. Only that case is kept, so the refund reduces to
	// single-gas quantities.
	var multiGasRefundCost *big.Int
	arbosVersion := p.state.L2PricingState().ArbosVersion
	if arbosVersion >= params.ArbosVersion_MultiGasConstraintsVersion && arbosVersion < params.ArbosVersion_MultiGasRefundFix {
		multiGasRefundCost = p.multiGasRefundCost(gasUsed, gasUsedBeforeRefund, gasRefund)
	} else if arbosVersion >= params.ArbosVersion_MultiGasRefundFix && arbosVersion < params.ArbosVersion_70 {
		// From ArbOS 61, multi-gas replays read the gas model to decide on the refund.
		_, err := p.state.L2PricingState().GasModelToUse()
		p.state.Restrict(err)
	}

	if underlyingTx != nil && underlyingTx.Type() == types.ArbitrumRetryTxType {
		inner, _ := underlyingTx.GetInner().(*types.ArbitrumRetryTx)
		effectiveBaseFee := inner.GasFeeCap
		if p.msg.TxRunContext.IsExecutedOnChain() && !arbmath.BigEquals(effectiveBaseFee, p.evm.Context.BaseFee) {
			log.Error(
				"ArbitrumRetryTx GasFeeCap doesn't match basefee in commit mode",
				"txHash", underlyingTx.Hash(),
				"gasFeeCap", inner.GasFeeCap,
				"baseFee", p.evm.Context.BaseFee,
			)
			// revert to the old behavior to avoid diverging from older nodes
			effectiveBaseFee = p.evm.Context.BaseFee
		}

		// undo Geth's refund to the From address
		gasRefund := arbmath.BigMulByUint(effectiveBaseFee, gasLeft)
		err := util.BurnBalance(&inner.From, gasRefund, p.evm, scenario, tracing.BalanceDecreaseUndoRefund)
		if err != nil {
			log.Error("Uh oh, Geth didn't refund the user", "from", inner.From, "gasRefund", gasRefund, "err", err)
		}

		singleGasCost := arbmath.BigMulByUint(effectiveBaseFee, gasUsed)
		shouldRefundMultiGas := multiGasRefundCost != nil &&
			arbmath.BigGreaterThan(singleGasCost, multiGasRefundCost) &&
			effectiveBaseFee.Cmp(p.evm.Context.BaseFee) == 0 // don't refund retryable estimation

		maxRefund := new(big.Int).Set(inner.MaxRefund)
		touchedRefundTo := false
		refund := func(refundFrom common.Address, amount *big.Int, reason tracing.BalanceChangeReason) {
			const errLog = "fee address doesn't have enough funds to give user refund"

			logMissingRefund := func(err error) {
				if !errors.Is(err, vm.ErrInsufficientBalance) {
					log.Error("unexpected error refunding balance", "err", err, "feeAddress", refundFrom)
					return
				}
				logLevel := log.Error
				isContract := p.evm.StateDB.GetCodeSize(refundFrom) > 0
				if isContract {
					// It's expected that the balance might not still be in this address if it's a contract.
					logLevel = log.Debug
				}
				logLevel(errLog, "err", err, "feeAddress", refundFrom)
			}

			// Refund funds to the fee refund address without overdrafting the L1 deposit.
			toRefundAddr := takeFunds(maxRefund, amount)
			err = util.TransferBalance(&refundFrom, &inner.RefundTo, toRefundAddr, p.evm, scenario, reason)
			if err != nil {
				// Normally the network fee address should be holding any collected fees.
				// However, in theory, they could've been transferred out during the redeem attempt.
				// If the network fee address doesn't have the necessary balance, log an error and don't give a refund.
				logMissingRefund(err)
			} else if toRefundAddr.Sign() > 0 && !touchedRefundTo {
				// Report the refund recipient to the address filter once funds actually
				// flow to it; the guard keeps duplicate records out of filter reports.
				p.evm.StateDB.TouchAddress(&filter.FilteredAddressWithReason{Address: inner.RefundTo, FilterReason: filter.FilterReason{Reason: filter.ReasonRetryableRefundTo, EventRuleMatch: nil}})
				touchedRefundTo = true
			}
			// Any extra refund can't be given to the fee refund address if it didn't come from the L1 deposit.
			// Instead, give the refund to the retryable from address.
			err = util.TransferBalance(&refundFrom, &inner.From, arbmath.BigSub(amount, toRefundAddr), p.evm, scenario, reason)
			if err != nil {
				logMissingRefund(err)
			}
		}

		if success {
			// If successful, refund the submission fee.
			refund(networkFeeAccount, inner.SubmissionFeeRefund, tracing.BalanceChangeTransferNetworkRefund)
		} else {
			// The submission fee is still taken from the L1 deposit earlier, even if it's not refunded.
			takeFunds(maxRefund, inner.SubmissionFeeRefund)
		}

		// Conceptually, the gas charge is taken from the L1 deposit pool if possible.
		// This continues to use the simple-gas price; any multi-gas discount is handled
		// as an explicit refund below.
		takeFunds(maxRefund, singleGasCost)

		// Refund any unused gas, without overdrafting the L1 deposit.
		networkRefund := gasRefund
		if p.state.ArbOSVersion() >= params.ArbosVersion_11 {
			infraFeeAccount, err := p.state.InfraFeeAccount()
			p.state.Restrict(err)
			if infraFeeAccount != (common.Address{}) {
				minBaseFee, err := p.state.L2PricingState().MinBaseFeeWei()
				p.state.Restrict(err)
				// TODO MinBaseFeeWei change during RetryTx execution may cause incorrect calculation of the part of the refund that should be taken from infraFeeAccount. Unless the balances of network and infra fee accounts are too low, the amount transferred to refund address should remain correct.
				infraFee := arbmath.BigMin(minBaseFee, effectiveBaseFee)
				infraRefund := arbmath.BigMulByUint(infraFee, gasLeft)
				infraRefund = takeFunds(networkRefund, infraRefund)
				refund(infraFeeAccount, infraRefund, tracing.BalanceChangeTransferInfraRefund)
			}
		}
		refund(networkFeeAccount, networkRefund, tracing.BalanceChangeTransferNetworkRefund)

		// Multi-dimensional refund (retryable tx path)
		if shouldRefundMultiGas {
			amount := arbmath.BigSub(singleGasCost, multiGasRefundCost)
			refund(networkFeeAccount, amount, tracing.BalanceChangeMultiGasRefund)
		}

		if success {
			// we don't want to charge for this
			tracingInfo := util.NewTracingInfo(p.evm, arbosAddress, p.msg.From, scenario)
			state := arbosState.OpenSystemArbosStateOrPanic(p.evm.StateDB, tracingInfo, false)
			_, _ = state.RetryableState().DeleteRetryable(inner.TicketId, p.evm, scenario)
		} else {
			// return the Callvalue to escrow
			escrow := retryables.RetryableEscrowAddress(inner.TicketId)
			err := util.TransferBalance(&inner.From, &escrow, inner.Value, p.evm, scenario, tracing.BalanceChangeEscrowTransfer)
			if err != nil {
				// should be impossible because geth credited the inner.Value to inner.From before the transaction
				// and the transaction reverted
				panic(err)
			}
		}
		// we've already credited the network fee account, but we didn't charge the gas pool yet
		p.state.Restrict(p.state.L2PricingState().GrowBacklog(gasUsed))
		return
	}

	if gasUsed < p.posterGas {
		log.Error("gas used < poster gas", "gasUsed", gasUsed, "posterGas", p.posterGas)
	}
	computeGas := arbmath.SaturatingUSub(gasUsed, p.posterGas)
	computeCost := arbmath.BigMulByUint(basefee, computeGas) // network gets baseFee * computeGas

	if p.state.ArbOSVersion() > params.ArbosVersion_4 {
		infraFeeAccount, err := p.state.InfraFeeAccount()
		p.state.Restrict(err)
		if infraFeeAccount != (common.Address{}) {
			minBaseFee, err := p.state.L2PricingState().MinBaseFeeWei()
			p.state.Restrict(err)
			infraFee := arbmath.BigMin(minBaseFee, basefee)
			infraComputeCost := arbmath.BigMulByUint(infraFee, computeGas)
			util.MintBalance(&infraFeeAccount, infraComputeCost, p.evm, scenario, tracing.BalanceIncreaseInfraFee)
			computeCost = arbmath.BigSub(computeCost, infraComputeCost)
		}
	}
	if arbmath.BigGreaterThan(computeCost, common.Big0) {
		util.MintBalance(&networkFeeAccount, computeCost, p.evm, scenario, tracing.BalanceIncreaseNetworkFee)
	}
	posterFeeDestination := types.L1PricerFundsPoolAddress
	if p.state.ArbOSVersion() < params.ArbosVersion_2 {
		posterFeeDestination = p.evm.Context.Coinbase
	}
	util.MintBalance(&posterFeeDestination, p.PosterFee, p.evm, scenario, tracing.BalanceIncreaseL1PosterFee)
	if p.state.ArbOSVersion() >= params.ArbosVersion_10 {
		if _, err := p.state.L1PricingState().AddToL1FeesAvailable(p.PosterFee); err != nil {
			log.Error("failed to update L1FeesAvailable: ", "err", err)
		}
	}

	// Multi-dimensional refund (normal tx path)
	if multiGasRefundCost != nil {
		totalCost := arbmath.BigMulByUint(basefee, gasUsed) // baseFee * gasUsed for multi-gas refund calc
		amount := new(big.Int).Sub(totalCost, multiGasRefundCost)
		if amount.Sign() > 0 {
			err := util.TransferBalance(
				&networkFeeAccount,
				&p.msg.From,
				amount,
				p.evm,
				scenario,
				tracing.BalanceChangeMultiGasRefund,
			)
			p.state.Restrict(err)
		}
	}

	if p.msg.GasPrice.Sign() > 0 { // in tests, gas price could be 0
		// ArbOS's gas pool is meant to enforce the computational speed-limit.
		// We don't want to remove from the pool the poster's L1 costs (as expressed in L2 gas in this func)
		// Hence, we deduct the previously saved poster L2-gas-equivalent to reveal the compute-only gas

		var computeGas uint64
		if gasUsed > p.posterGas {
			// Don't include posterGas in computeGas as it doesn't represent processing time.
			computeGas = gasUsed - p.posterGas
		} else {
			// Somehow, the core message transition succeeded, but we didn't burn the posterGas.
			// An invariant was violated. To be safe, subtract the entire gas used from the gas pool.
			log.Error("total gas used < poster gas component", "gasUsed", gasUsed, "posterGas", p.posterGas)
			computeGas = gasUsed
		}
		p.state.Restrict(p.state.L2PricingState().GrowBacklog(computeGas))
	}
}

// multiGasRefundCost prices the transaction's gas at the state base fee the way
// the ArbOS 60 multi-gas refund does. The multi-dimensional gas total is the gas
// charged before the EIP-3529 refund, minus gas that Stylus frames consumed
// without attribution, except when the EIP-7623 calldata floor applies, where
// the total is the floor plus the refund.
func (p *TxProcessor) multiGasRefundCost(gasUsed uint64, gasUsedBeforeRefund uint64, gasRefund uint64) *big.Int {
	total := arbmath.SaturatingUSub(gasUsedBeforeRefund, p.multiGasUnattributedGas)
	if gasUsed != gasUsedBeforeRefund-gasRefund {
		total = arbmath.SaturatingUAdd(gasUsed, gasRefund)
	}
	stateBaseFee, err := p.state.L2PricingState().BaseFeeWei()
	p.state.Restrict(err)
	p.state.Restrict(p.state.L2PricingState().ReadMultiGasCurrentFees())
	return arbmath.BigMulByUint(stateBaseFee, total)
}

// RecordMultiGasUnattributedGas accumulates the gas a Stylus frame consumed at
// ArbOS 60 without it being attributed to the multi-dimensional gas total. A
// Stylus frame higher on the call stack attributes its whole residual on
// return, so only frames without one count.
func (p *TxProcessor) RecordMultiGasUnattributedGas(amount uint64) {
	if p.stylusCallDepth == 1 {
		p.multiGasUnattributedGas = arbmath.SaturatingUAdd(p.multiGasUnattributedGas, amount)
	}
}

func (p *TxProcessor) ScheduledTxes() types.Transactions {
	scheduled := types.Transactions{}
	time := p.evm.Context.Time
	// p.evm.Context.BaseFee is already lowered to 0 when vm runs with NoBaseFee flag and 0 gas price
	effectiveBaseFee := p.evm.Context.BaseFee
	chainID := p.evm.ChainConfig().ChainID

	logs := p.evm.StateDB.GetCurrentTxLogs()
	for _, l := range logs {
		if l.Address != ArbRetryableTxAddress || l.Topics[0] != RedeemScheduledEventID {
			continue
		}
		event, err := util.ParseRedeemScheduledLog(l)
		if err != nil {
			log.Error("Failed to parse RedeemScheduled log", "err", err)
			continue
		}
		retryable, err := p.state.RetryableState().OpenRetryable(event.TicketId, time)
		if err != nil || retryable == nil {
			continue
		}
		redeem, _ := retryable.MakeTx(
			chainID,
			event.SequenceNum,
			effectiveBaseFee,
			event.DonatedGas,
			event.TicketId,
			event.GasDonor,
			event.MaxRefund,
			event.SubmissionFeeRefund,
		)
		scheduled = append(scheduled, types.NewTx(redeem))
	}
	return scheduled
}

func (p *TxProcessor) L1BlockNumber(blockCtx vm.BlockContext) (uint64, error) {
	if p.cachedL1BlockNumber != nil {
		return *p.cachedL1BlockNumber, nil
	}
	tracingInfo := util.NewTracingInfo(p.evm, p.msg.From, arbosAddress, util.TracingDuringEVM)
	state, err := arbosState.OpenSystemArbosState(p.evm.StateDB, tracingInfo, false)
	if err != nil {
		return 0, err
	}
	blockNum, err := state.Blockhashes().L1BlockNumber()
	if err != nil {
		return 0, err
	}
	p.cachedL1BlockNumber = &blockNum
	return blockNum, nil
}

func (p *TxProcessor) L1BlockHash(blockCtx vm.BlockContext, l1BlockNumber uint64) (common.Hash, error) {
	hash, cached := p.cachedL1BlockHashes[l1BlockNumber]
	if cached {
		return hash, nil
	}
	tracingInfo := util.NewTracingInfo(p.evm, p.msg.From, arbosAddress, util.TracingDuringEVM)
	state, err := arbosState.OpenSystemArbosState(p.evm.StateDB, tracingInfo, false)
	if err != nil {
		return common.Hash{}, err
	}
	hash, err = state.Blockhashes().BlockHash(l1BlockNumber)
	if err != nil {
		return common.Hash{}, err
	}
	p.cachedL1BlockHashes[l1BlockNumber] = hash
	return hash, nil
}

func (p *TxProcessor) CollectTips() bool {
	// never collect tips on delayed inbox messages
	if p.delayedInbox {
		return false
	}

	version := p.state.ArbOSVersion()
	// v9: collect all tips
	if version == params.ArbosVersion_9 {
		return true
	}
	// up to v60: drop all tips
	if version < params.ArbosVersion_60 {
		return false
	}
	// v60+: collect tips if enabled
	collectTips, err := p.state.CollectTips()
	if err != nil {
		panic(fmt.Sprintf("failed to read collect tips setting: %v", err))
	}
	return collectTips
}

func (p *TxProcessor) PosterGas() uint64 {
	return p.posterGas
}

func (p *TxProcessor) GetPaidGasPrice() *big.Int {
	if p.CollectTips() {
		return p.evm.GasPrice.ToBig()
	}
	// p.evm.Context.BaseFee is already lowered to 0 when vm runs with NoBaseFee flag and 0 gas price
	return p.evm.Context.BaseFee
}

func (p *TxProcessor) GasPriceOp(evm *vm.EVM) *big.Int {
	if p.state.ArbOSVersion() >= params.ArbosVersion_3 {
		return p.GetPaidGasPrice()
	}
	return evm.GasPrice.ToBig()
}

func (p *TxProcessor) FillReceiptInfo(receipt *types.Receipt) {
	receipt.GasUsedForL1 = p.posterGas

	receipt.EffectiveGasPrice = p.evm.Context.BaseFee
	// Keep in sync with Receipt.DeriveFields. Messages built from RPC call arguments have no Tx.
	if p.CollectTips() && p.msg.Tx != nil {
		receipt.EffectiveGasPrice = p.msg.Tx.EffectiveGasPrice(p.evm.Context.BaseFee)
	}
}

func (p *TxProcessor) MsgIsNonMutating() bool {
	if p.msg == nil {
		return false
	}
	return p.msg.TxRunContext.IsNonMutating()
}

func (p *TxProcessor) IsCalldataPricingIncreaseEnabled() bool {
	if p.state.ArbOSVersion() < params.ArbosVersion_40 {
		return false
	}
	enabled, err := p.state.Features().IsIncreasedCalldataPriceEnabled()
	if err != nil {
		log.Error("failed to check if increased calldata pricing is enabled", "err", err)
		return false
	}
	return enabled
}

func (p *TxProcessor) IsCalldataPricingIncrease7976And7981Enabled() bool {
	if p.state.ArbOSVersion() < params.ArbosVersion_70 {
		return false
	}
	enabled, err := p.state.Features().IsCalldataPriceIncrease7976And7981Enabled()
	if err != nil {
		log.Error("failed to check if EIP-7976 calldata pricing is enabled", "err", err)
		return false
	}
	return enabled
}

func (p *TxProcessor) RevertedTxHook(gasRemaining *uint64) error {
	if p.msg.Tx == nil {
		return nil
	}

	txHash := p.msg.Tx.Hash()

	// Check for pre-recorded reverted transactions
	if l2GasUsed, ok := core.RevertedTxGasUsed[txHash]; ok {
		log.Debug("reached a reverted transaction", "hash", txHash, "gasUsed", l2GasUsed)
		p.evm.StateDB.SetNonce(p.msg.From, p.evm.StateDB.GetNonce(p.msg.From)+1, tracing.NonceChangeEoACall)

		// Calculate adjusted gas since l2GasUsed contains params.TxGas
		adjustedGas := l2GasUsed - params.TxGas
		*gasRemaining -= adjustedGas

		// The EVM call is skipped (vmerr != nil below), so fake a balanced top-level
		// frame after the nonce/gas mutations to keep the tracer callstack valid.
		p.emitSkippedCallFrame(p.msg.To, adjustedGas, vm.ErrExecutionReverted)
		return vm.ErrExecutionReverted
	}

	// Check if tx is in the onchain filter (gas-free read).
	// This handles delayed messages that were flagged by address filter,
	// then added to onchain filter list. We skip execution but consume gas.
	if p.state.FilteredTransactions().IsFilteredFree(txHash) {
		p.evm.StateDB.SetNonce(p.msg.From, p.evm.StateDB.GetNonce(p.msg.From)+1, tracing.NonceChangeEoACall)

		// Consume all remaining gas as punishment
		usedGas := *gasRemaining
		*gasRemaining = 0

		// The EVM call is skipped (vmerr != nil below), so fake a balanced top-level
		// frame after the nonce/gas mutations to keep the tracer callstack valid.
		filteredErr := &core.ErrFilteredOnChain{TxHash: txHash}
		p.emitSkippedCallFrame(p.msg.To, usedGas, filteredErr)
		return filteredErr
	}

	return nil
}

func (p *TxProcessor) EVM() *vm.EVM {
	return p.evm
}
