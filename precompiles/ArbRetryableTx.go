// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package precompiles

import (
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/arbitrum/multigas"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/l2pricing"
	"github.com/offchainlabs/nitro/arbos/retryables"
	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/util/arbmath"
)

type ArbRetryableTx struct {
	Address                 addr
	TicketCreated           func(ctx, mech, bytes32) error
	LifetimeExtended        func(ctx, mech, bytes32, huge) error
	RedeemScheduled         func(ctx, mech, bytes32, bytes32, uint64, uint64, addr, huge, huge) error
	Canceled                func(ctx, mech, bytes32) error
	TicketCreatedGasCost    func(bytes32) (uint64, error)
	LifetimeExtendedGasCost func(bytes32, huge) (uint64, error)
	RedeemScheduledGasCost  func(bytes32, bytes32, uint64, uint64, addr, huge, huge) (uint64, error)
	CanceledGasCost         func(bytes32) (uint64, error)

	// deprecated event
	Redeemed        func(ctx, mech, bytes32) error
	RedeemedGasCost func(bytes32) (uint64, error)

	NoTicketWithIDError func() error
	NotCallableError    func() error
}

var ErrSelfModifyingRetryable = errors.New("retryable cannot modify itself")

// redeemGasPerWord is the gas burned per 32-byte word of retryable data when
// scheduling a redeem. It is consensus-relevant and must not change.
const redeemGasPerWord uint64 = 50

func (con ArbRetryableTx) oldNotFoundError(c ctx) error {
	if c.State.ArbOSVersion() >= params.ArbosVersion_3 {
		return con.NoTicketWithIDError()
	}
	return errors.New("ticketId not found")
}

// Redeem schedules an attempt to redeem the retryable, donating all of the call's gas to the redeem attempt
func (con ArbRetryableTx) Redeem(c ctx, evm mech, ticketId bytes32) (bytes32, error) {
	if c.txProcessor.CurrentRetryable != nil && ticketId == *c.txProcessor.CurrentRetryable {
		return bytes32{}, ErrSelfModifyingRetryable
	}
	retryableState := c.State.RetryableState()
	byteCount, err := retryableState.RetryableSizeBytes(ticketId, evm.Context.Time)
	if err != nil {
		return hash{}, err
	}
	writeBytes := arbmath.WordsForBytes(byteCount)
	if err := c.Burn(multigas.ResourceKindStorageAccessWrite, redeemGasPerWord*writeBytes); err != nil {
		return hash{}, err
	}

	retryable, err := retryableState.OpenRetryable(ticketId, evm.Context.Time)
	if err != nil {
		return hash{}, err
	}
	if retryable == nil {
		return hash{}, con.oldNotFoundError(c)
	}
	nextNonce, err := retryable.IncrementNumTries()
	if err != nil {
		return hash{}, err
	}
	nonce := nextNonce - 1

	maxRefund := new(big.Int).Exp(common.Big2, common.Big256, nil)
	maxRefund.Sub(maxRefund, common.Big1)
	retryTxInner, err := retryable.MakeTx(
		evm.ChainConfig().ChainID,
		nonce,
		evm.Context.BaseFee,
		0, // will fill this in below
		ticketId,
		c.caller,
		maxRefund,
		common.Big0,
	)
	if err != nil {
		return hash{}, err
	}

	// figure out how much gas the event issuance will cost, and reduce the donated gas amount in the event
	//     by that much, so that we'll donate the correct amount of gas
	eventCost, err := con.RedeemScheduledGasCost(hash{}, hash{}, 0, 0, addr{}, common.Big0, common.Big0)
	if err != nil {
		return hash{}, err
	}
	// Result is 32 bytes long which is 1 word
	gasCostToReturnResult := params.CopyGas

	// `redeem` must prepay the gas needed by the trailing call to
	// L2PricingState().ShrinkBacklog(). BacklogUpdateCost() returns
	// that amount based on the storage read/write mix used by ShrinkBacklog().
	backlogUpdateCost := c.State.L2PricingState().BacklogUpdateCost()

	// futureGasCosts contains gas that wasn't charged yet but will be before the end of the transaction.
	futureGasCosts := eventCost + gasCostToReturnResult + backlogUpdateCost
	if c.GasLeft() < futureGasCosts {
		return hash{}, c.Burn(multigas.ResourceKindComputation, futureGasCosts) // this will error
	}

	// gasToDonate is the remaining gas that will be donated to the retryable execution.
	gasToDonate := c.GasLeft() - futureGasCosts
	if gasToDonate < params.TxGas {
		return hash{}, errors.New("not enough gas to run redeem attempt")
	}

	// fix up the gas in the retry
	retryTxInner.Gas = gasToDonate

	retryTx := types.NewTx(retryTxInner)
	retryTxHash := retryTx.Hash()

	err = con.RedeemScheduled(c, evm, ticketId, retryTxHash, nonce, gasToDonate, c.caller, maxRefund, common.Big0)
	if err != nil {
		return hash{}, err
	}

	// To prepare for the enqueued retry event, we burn gas here, adding it back to the pool right before retrying.
	// The gas payer for this tx will get a credit for the wei they paid for this gas when retrying.
	// We burn as much single-dimensional gas as we can, leaving only enough to pay for copying out the return data.
	const donationResource = multigas.ResourceKindSingleDim
	if err := c.Burn(donationResource, gasToDonate); err != nil {
		return hash{}, err
	}

	// Starting from ArbosVersion_MultiGasConstraintsVersion, charge a fixed amount of gas for the ShrinkBacklog
	// call because multi-gas constraints may have multiple backlogs and it would be too expensive to the user.
	// Since these backlogs are manipulated by the system in every transaction, they are already fresh in cache and
	// we don't need to penalize the user.
	chargeFixedAmount := c.State.L2PricingState().ArbosVersion >= params.ArbosVersion_MultiGasConstraintsVersion
	if chargeFixedAmount {
		// Manually charge the fixed amount.
		if err := c.Burn(multigas.ResourceKindComputation, l2pricing.MultiConstraintStaticBacklogUpdateCost); err != nil {
			return hash{}, err
		}

		// Disable metering from now own, turning it back at the end of the function.
		c.SetUnmeteredGasAccounting(true)
		defer c.SetUnmeteredGasAccounting(false)
	}

	// Shrink the backlog because the transaction didn't use these resources.
	// Even though the single-dimensional gas backlog doesn't affect multi-gas prices, we still do this in case multi-gas is disabled.
	// Later, the retryable attempt will use this gas and increase the resource-backlogs it actually uses.
	// This ensures we don't increase the L2 base fee unnecessarily.
	return retryTxHash, c.State.L2PricingState().ShrinkBacklog(gasToDonate, multigas.NewMultiGas(donationResource, gasToDonate))
}

// GetLifetime gets the default lifetime period a retryable has at creation
func (con ArbRetryableTx) GetLifetime(c ctx, evm mech) (huge, error) {
	return big.NewInt(retryables.RetryableLifetimeSeconds), nil
}

// GetTimeout gets the timestamp for when ticket will expire
func (con ArbRetryableTx) GetTimeout(c ctx, evm mech, ticketId bytes32) (huge, error) {
	retryableState := c.State.RetryableState()
	retryable, err := retryableState.OpenRetryable(ticketId, evm.Context.Time)
	if err != nil {
		return nil, err
	}
	if retryable == nil {
		return nil, con.NoTicketWithIDError()
	}
	timeout, err := retryable.CalculateTimeout()
	if err != nil {
		return nil, err
	}
	return new(big.Int).SetUint64(timeout), nil
}

// Keepalive adds one lifetime period to the ticket's expiry
func (con ArbRetryableTx) Keepalive(c ctx, evm mech, ticketId bytes32) (huge, error) {
	// charge for the expiry update
	retryableState := c.State.RetryableState()
	nbytes, err := retryableState.RetryableSizeBytes(ticketId, evm.Context.Time)
	if err != nil {
		return nil, err
	}
	if nbytes == 0 {
		return nil, con.oldNotFoundError(c)
	}
	updateCost := arbmath.WordsForBytes(nbytes) * params.SstoreSetGas / 100
	if err := c.Burn(multigas.ResourceKindStorageAccessWrite, updateCost); err != nil {
		return big.NewInt(0), err
	}

	currentTime := evm.Context.Time
	window := currentTime + retryables.RetryableLifetimeSeconds
	newTimeout, err := retryableState.Keepalive(ticketId, currentTime, window, retryables.RetryableLifetimeSeconds)
	if err != nil {
		return big.NewInt(0), err
	}

	bigNewTimeout := new(big.Int).SetUint64(newTimeout)
	err = con.LifetimeExtended(c, evm, ticketId, bigNewTimeout)
	return bigNewTimeout, err
}

// GetBeneficiary gets the beneficiary of the ticket
func (con ArbRetryableTx) GetBeneficiary(c ctx, evm mech, ticketId bytes32) (addr, error) {
	retryableState := c.State.RetryableState()
	retryable, err := retryableState.OpenRetryable(ticketId, evm.Context.Time)
	if err != nil {
		return addr{}, err
	}
	if retryable == nil {
		return addr{}, con.oldNotFoundError(c)
	}
	return retryable.Beneficiary()
}

// Cancel the ticket and refund its callvalue to its beneficiary
func (con ArbRetryableTx) Cancel(c ctx, evm mech, ticketId bytes32) error {
	if c.txProcessor.CurrentRetryable != nil && ticketId == *c.txProcessor.CurrentRetryable {
		return ErrSelfModifyingRetryable
	}
	retryableState := c.State.RetryableState()
	retryable, err := retryableState.OpenRetryable(ticketId, evm.Context.Time)
	if err != nil {
		return err
	}
	if retryable == nil {
		return con.oldNotFoundError(c)
	}
	beneficiary, err := retryable.Beneficiary()
	if err != nil {
		return err
	}
	if c.caller != beneficiary {
		return errors.New("only the beneficiary may cancel a retryable")
	}

	// no refunds are given for deleting retryables because they use rented space
	_, err = retryableState.DeleteRetryable(ticketId, evm, util.TracingDuringEVM)
	if err != nil {
		return err
	}
	return con.Canceled(c, evm, ticketId)
}

// Gets the redeemer of the current retryable redeem attempt.
// Returns the zero address if the current transaction is not a retryable redeem attempt.
// If this is an auto-redeem, returns the fee refund address of the retryable.
func (con ArbRetryableTx) GetCurrentRedeemer(c ctx, evm mech) (common.Address, error) {
	if c.txProcessor.CurrentRefundTo != nil {
		return *c.txProcessor.CurrentRefundTo, nil
	}
	return common.Address{}, nil
}

// Do not call. This method represents a retryable submission to aid explorers. Calling it will always revert.
func (con ArbRetryableTx) SubmitRetryable(
	c ctx, evm mech, requestId bytes32, l1BaseFee, deposit, callvalue, gasFeeCap huge,
	gasLimit uint64, maxSubmissionFee huge,
	feeRefundAddress, beneficiary, retryTo addr,
	retryData []byte,
) error {
	return con.NotCallableError()
}
