// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package l2pricing

import (
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/storage"
	"github.com/offchainlabs/nitro/util/arbmath"
)

const InitialSpeedLimitPerSecondV0 = 1000000
const InitialPerBlockGasLimitV0 uint64 = 20 * 1000000
const InitialSpeedLimitPerSecondV6 = 7000000
const InitialPerBlockGasLimitV6 uint64 = 32 * 1000000
const InitialMinimumBaseFeeWei = params.GWei / 10
const InitialBaseFeeWei = InitialMinimumBaseFeeWei
const InitialPricingInertia = 102
const InitialBacklogTolerance = 10
const InitialPerTxGasLimitV50 uint64 = 32 * 1000000

// Static price equivalent to the single gas backlog update cost
const MultiConstraintStaticBacklogUpdateCost = storage.StorageReadCost + storage.StorageWriteCost

type GasModel int

const (
	GasModelUnknown GasModel = iota
	GasModelLegacy
	GasModelSingleGasConstraints
)

// GasModelToUse returns the active gas-pricing model based on ArbOS version
// and whether the corresponding constraints are currently configured.
func (ps *L2PricingState) GasModelToUse() (GasModel, error) {
	if ps.ArbosVersion >= params.ArbosVersion_MultiGasConstraintsVersion && ps.ArbosVersion < params.ArbosVersion_70 {
		if err := ps.ReadMultiGasConstraintsLength(); err != nil {
			return GasModelUnknown, err
		}
	}
	if ps.ArbosVersion >= params.ArbosVersion_SingleGasConstraintsVersion {
		constraintsLength, err := ps.GasConstraintsLength()
		if err != nil {
			return GasModelUnknown, err
		}
		if constraintsLength > 0 {
			return GasModelSingleGasConstraints, nil
		}
	}
	return GasModelLegacy, nil
}

type BacklogOperation uint8

const (
	Shrink BacklogOperation = iota
	Grow
)

// ShrinkBacklog reduces the backlog for the active pricing model.
func (ps *L2PricingState) ShrinkBacklog(usedGas uint64) error {
	return ps.updateBacklog(Shrink, usedGas)
}

// GrowBacklog increases the backlog for the active pricing model.
func (ps *L2PricingState) GrowBacklog(usedGas uint64) error {
	return ps.updateBacklog(Grow, usedGas)
}

func (ps *L2PricingState) updateBacklog(op BacklogOperation, usedGas uint64) error {
	gasModel, err := ps.GasModelToUse()
	if err != nil {
		return err
	}
	switch gasModel {
	case GasModelLegacy:
		return ps.updateLegacyBacklog(op, usedGas)
	case GasModelSingleGasConstraints:
		return ps.updateSingleGasConstraintsBacklogs(op, usedGas)
	default:
		return fmt.Errorf("can not determine gas model")
	}
}

func (ps *L2PricingState) updateLegacyBacklog(op BacklogOperation, usedGas uint64) error {
	backlog, err := ps.GasBacklog()
	if err != nil {
		return err
	}
	backlog = applyGasDelta(op, backlog, usedGas)
	return ps.SetGasBacklog(backlog)
}

func (ps *L2PricingState) updateSingleGasConstraintsBacklogs(op BacklogOperation, usedGas uint64) error {
	constraintsLength, err := ps.gasConstraints.Length()
	if err != nil {
		return err
	}
	for i := range constraintsLength {
		constraint := ps.OpenGasConstraintAt(i)
		backlog, err := constraint.Backlog()
		if err != nil {
			return err
		}
		err = constraint.SetBacklog(applyGasDelta(op, backlog, usedGas))
		if err != nil {
			return err
		}
	}
	return nil
}

// applyGasDelta adjusts the backlog according to the operation, with saturation on overflow/underflow.
func applyGasDelta(op BacklogOperation, backlog uint64, delta uint64) uint64 {
	switch op {
	case Grow:
		return arbmath.SaturatingUAdd(backlog, delta)
	case Shrink:
		return arbmath.SaturatingUSub(backlog, delta)
	default:
		panic("invalid backlog operation")
	}
}

// BacklogUpdateCost returns the gas cost for updating the backlog in the active pricing model.
func (ps *L2PricingState) BacklogUpdateCost() uint64 {
	// Charge a static price for any pricer starting from ArbOS 60.
	if ps.ArbosVersion >= params.ArbosVersion_60 {
		return MultiConstraintStaticBacklogUpdateCost
	}

	result := uint64(0)
	// Single-dimensional constraint pricer costs
	// This overhead applies even when no constraints are configured.
	if ps.ArbosVersion >= params.ArbosVersion_SingleGasConstraintsVersion {
		// Read gas constraints length for "GasModelToUse()"
		result += storage.StorageReadCost
	}

	if ps.ArbosVersion >= params.ArbosVersion_MultiConstraintFix {
		// updateSingleGasConstraintsBacklogs costs (ArbosVersion_MultiConstraintFix and later)
		constraintsLength, _ := ps.gasConstraints.Length()
		if constraintsLength > 0 {
			result += storage.StorageReadCost // read length to traverse
			// Update backlog (read+write) for each constraint
			result += uint64(constraintsLength) * (storage.StorageReadCost + storage.StorageWriteCost)
			return result
		}
		// No return here, fallthrough to legacy costs
	}

	// Legacy pricer costs
	result += storage.StorageReadCost + storage.StorageWriteCost

	return result
}

// UpdatePricingModel updates the pricing model with info from the last block
func (ps *L2PricingState) UpdatePricingModel(timePassed uint64) {
	gasModel, _ := ps.GasModelToUse()
	switch gasModel {
	case GasModelLegacy:
		ps.updatePricingModelLegacy(timePassed)
	case GasModelSingleGasConstraints:
		ps.updatePricingModelSingleConstraints(timePassed)
	}
}

func (ps *L2PricingState) updatePricingModelLegacy(timePassed uint64) {
	speedLimit, _ := ps.SpeedLimitPerSecond()
	_ = ps.updateLegacyBacklog(Shrink, arbmath.SaturatingUMul(timePassed, speedLimit))
	inertia, _ := ps.PricingInertia()
	tolerance, _ := ps.BacklogTolerance()
	backlog, _ := ps.GasBacklog()
	minBaseFee, _ := ps.MinBaseFeeWei()
	baseFee := minBaseFee
	if backlog > tolerance*speedLimit {
		excess := arbmath.SaturatingCast[int64](backlog - tolerance*speedLimit)
		exponentBips := arbmath.NaturalToBips(excess) / arbmath.SaturatingCast[arbmath.Bips](arbmath.SaturatingUMul(inertia, speedLimit))
		baseFee = arbmath.BigMulByBips(minBaseFee, arbmath.ApproxExpBasisPoints(exponentBips, 4))
	}
	_ = ps.SetBaseFeeWei(baseFee)
}

func (ps *L2PricingState) updatePricingModelSingleConstraints(timePassed uint64) {
	// Compute exponent used in the basefee formula
	totalExponent := arbmath.Bips(0)
	constraintsLength, _ := ps.gasConstraints.Length()
	for i := range constraintsLength {
		constraint := ps.OpenGasConstraintAt(i)
		target, _ := constraint.Target()

		// Pay off backlog
		backlog, _ := constraint.Backlog()
		gas := arbmath.SaturatingUMul(timePassed, target)
		backlog = applyGasDelta(Shrink, backlog, gas)
		_ = constraint.SetBacklog(backlog)

		// Calculate exponent with the formula backlog/divisor
		if backlog > 0 {
			inertia, _ := constraint.AdjustmentWindow()
			divisor := arbmath.SaturatingCastToBips(arbmath.SaturatingUMul(inertia, target))
			exponent := arbmath.NaturalToBips(arbmath.SaturatingCast[int64](backlog)) / divisor
			totalExponent = arbmath.SaturatingBipsAdd(totalExponent, exponent)
		}
	}

	// Compute base fee
	baseFee, _ := ps.calcBaseFeeFromExponent(totalExponent)
	_ = ps.SetBaseFeeWei(baseFee)
}

func (ps *L2PricingState) calcBaseFeeFromExponent(exponent arbmath.Bips) (*big.Int, error) {
	minBaseFee, err := ps.MinBaseFeeWei()
	if err != nil {
		return nil, err
	}
	if exponent > 0 {
		return arbmath.BigMulByBips(minBaseFee, arbmath.ApproxExpBasisPoints(exponent, 4)), nil
	} else {
		return minBaseFee, nil
	}
}
