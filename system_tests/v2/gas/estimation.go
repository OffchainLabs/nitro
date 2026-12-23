// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gas

import (
	"math/big"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/gasestimator"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/node_interfacegen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

func init() {
	systest.Test(testRunDeploy)
	systest.Test(testRunEstimate)
	systest.Test(testRunBlockDifficulty, systest.MatrixArbOS(params.ArbosVersion_10, params.MaxArbosVersionSupported))
	systest.Test(testRunBlobBasefeeReverts)
	systest.Test(testRunDisableL1Charging)
	systest.Test(testRunComponentEstimate)
	rpcGasLimitTest("GasEstimationWithRPCGasLimit", params.TxGas, false)
	rpcGasLimitTest("GasEstimationWithRPCGasLimitTooLow", params.TxGas-1, true)
}

func rpcGasLimitTest(name string, gasCap uint64, wantErr bool) {
	systest.Test(testEstimationWithRPCGasLimit(gasCap, wantErr), systest.Named(name),
		systest.WithL1(), systest.WithoutExternalFollower(),
		systest.WithFollower(systest.Config(func(cfg *systest.NodeConfig, _ *systest.Env) { cfg.Exec.RPC.RPCGasCap = gasCap })))
}

func testRunDeploy(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	auth.GasMargin = 0 // don't adjust, we want to see if the estimate alone is sufficient

	_, deployTx, simple, err := localgen.DeploySimple(&auth, env.L2.Client)
	env.L2.Succeeds(deployTx, err)

	env.L2.Succeeds(simple.Increment(&auth))

	counter, err := simple.Counter(env.L2.CallOpts())
	env.Require(err, "failed to get counter")
	env.Equal(uint64(1), counter, "unexpected counter value")
}

func testRunBlobBasefeeReverts(env *systest.Env) {
	_, err := env.L2.Client.CallContract(env.Ctx, ethereum.CallMsg{
		Data: []byte{byte(vm.BLOBBASEFEE)},
	}, nil)
	env.NotNil(err, "expected BLOBBASEFEE to revert")
}

func testRunComponentEstimate(env *systest.Env) {
	l1BaseFee := new(big.Int).Set(arbostypes.DefaultInitialL1BaseFee)
	l2BaseFee := env.L2.HeaderByNumber(nil).BaseFee
	raisedL2BaseFee := arbmath.BigMulByUint(l2BaseFee, 2)

	userBalance := big.NewInt(1e16)
	maxPriorityFeePerGas := big.NewInt(0)
	maxFeePerGas := arbmath.BigMulByUFrac(raisedL2BaseFee, 3, 2)

	env.L2.Info.GenerateAccount("User")
	env.L2.TransferBalance("Owner", "User", userBalance)

	from := env.L2.Info.GetAddress("User")
	to := testhelpers.RandomAddress()
	gas := uint64(100000000)
	calldata := []byte{0x00, 0x12}
	value := big.NewInt(4096)

	nodeAbi, err := node_interfacegen.NodeInterfaceMetaData.GetAbi()
	env.Require(err)

	nodeMethod := nodeAbi.Methods["gasEstimateComponents"]
	estimateCalldata := append([]byte{}, nodeMethod.ID...)
	packed, err := nodeMethod.Inputs.Pack(to, false, calldata)
	env.Require(err)
	estimateCalldata = append(estimateCalldata, packed...)

	msg := ethereum.CallMsg{
		From:      from,
		To:        &types.NodeInterfaceAddress,
		Gas:       gas,
		GasFeeCap: maxFeePerGas,
		GasTipCap: maxPriorityFeePerGas,
		Value:     value,
		Data:      estimateCalldata,
	}

	// Make the header and post-state base fees differ when estimating the components.
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	ownerAuth := env.L2.TransactOpts("Owner")
	env.L2.Succeeds(arbOwner.SetL2BaseFee(&ownerAuth, raisedL2BaseFee))
	env.L2.Succeeds(arbOwner.SetL2BaseFee(&ownerAuth, l2BaseFee))

	returnData, err := env.L2.Client.CallContract(env.Ctx, msg, nil)
	env.Require(err)

	outputs, err := nodeMethod.Outputs.Unpack(returnData)
	env.Require(err)
	env.Len(outputs, 4, "unexpected gasEstimateComponents output count")

	gasEstimate, _ := outputs[0].(uint64)
	gasEstimateForL1, _ := outputs[1].(uint64)
	baseFee, _ := outputs[2].(*big.Int)
	l1BaseFeeEstimate, _ := outputs[3].(*big.Int)
	env.True(gasEstimateForL1 <= gasEstimate,
		"inconsistent gas estimate components: gasEstimateForL1 %d exceeds gasEstimate %d", gasEstimateForL1, gasEstimate)

	// The L1 component doubles when the transaction executes at the restored base fee.
	tx := env.L2.Info.SignTxAs("User", &types.DynamicFeeTx{
		ChainID:   env.L2.ChainID(),
		Nonce:     0,
		GasTipCap: maxPriorityFeePerGas,
		GasFeeCap: maxFeePerGas,
		Gas:       gasEstimate + gasEstimateForL1,
		To:        &to,
		Value:     value,
		Data:      calldata,
	})

	l2Estimate := gasEstimate - gasEstimateForL1
	env.Logf("Est. %d - %d = %d", gasEstimate, gasEstimateForL1, l2Estimate)

	env.EqualBig(l1BaseFee, l1BaseFeeEstimate, "unexpected L1 basefee estimate")
	env.EqualBig(l2BaseFee, baseFee, "unexpected L2 basefee")

	receipt := env.L2.Send(tx)

	l2Used := receipt.GasUsed - receipt.GasUsedForL1
	env.Logf("True %d - %d = %d", receipt.GasUsed, receipt.GasUsedForL1, l2Used)

	env.True(float64(l2Estimate-l2Used) <= float64(gasEstimateForL1+l2Used)*gasestimator.EstimateGasErrorRatio,
		"estimate %d too far from used %d", l2Estimate, l2Used)
}

// Estimation fails when the follower's RPCGasCap is below intrinsic gas.
func testEstimationWithRPCGasLimit(gasCap uint64, wantErr bool) systest.Scenario {
	return func(env *systest.Env) {
		env.WaitForFollowersSync()
		addr := common.HexToAddress("0x12345678")
		estimateGas, err := env.Follower().Client.EstimateGas(env.Ctx, ethereum.CallMsg{To: &addr})
		if wantErr {
			env.NotNil(err, "EstimateGas passed with insufficient gas cap %d", gasCap)
			return
		}
		env.Require(err)
		env.True(estimateGas > params.TxGas, "incorrect gas estimate %d", estimateGas)

		_, err = env.Follower().Client.CallContract(env.Ctx, ethereum.CallMsg{To: &addr}, nil)
		env.Require(err)
	}
}

func testRunEstimate(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	auth.GasMargin = 0 // don't adjust, we want to see if the estimate alone is sufficient

	gasPrice := big.NewInt(params.GWei / 10)

	// set the gas price
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err, "could not deploy ArbOwner contract")
	env.L2.Succeeds(arbOwner.SetMinimumL2BaseFee(&auth, gasPrice))

	// connect to arbGasInfo precompile
	arbGasInfo, err := precompilesgen.NewArbGasInfo(types.ArbGasInfoAddress, env.L2.Client)
	env.Require(err, "could not deploy contract")

	// wait for price to come to equilibrium
	equilibrated := false
	numTriesLeft := 20
	for !equilibrated && numTriesLeft > 0 {
		// make an empty block to let the gas price update
		env.L2.Info.GasPrice = new(big.Int).Mul(env.L2.Info.GasPrice, big.NewInt(2))
		env.L2.TransferBalance("Owner", "Owner", common.Big0)

		// check if the price has equilibrated
		_, _, _, _, _, setPrice, err := arbGasInfo.GetPricesInWei(env.L2.CallOpts())
		env.Require(err, "could not get L2 gas price")
		if gasPrice.Cmp(setPrice) == 0 {
			equilibrated = true
		}
		numTriesLeft--
	}
	env.True(equilibrated, "L2 gas price did not converge on %v", gasPrice)

	initialBalance := env.L2.BalanceAt(auth.From)

	// deploy a test contract
	_, tx, simple, err := localgen.DeploySimple(&auth, env.L2.Client)
	receipt := env.L2.Succeeds(tx, err)

	header := env.L2.HeaderByNumber(receipt.BlockNumber)
	env.EqualBig(gasPrice, header.BaseFee, "header has wrong basefee")

	balance := env.L2.BalanceAt(auth.From)
	expectedCost := receipt.GasUsed * gasPrice.Uint64()
	observedCost := initialBalance.Uint64() - balance.Uint64()
	env.Equal(expectedCost, observedCost, "unexpected deployment cost")

	env.L2.Succeeds(simple.Increment(&auth))

	counter, err := simple.Counter(env.L2.CallOpts())
	env.Require(err, "failed to get counter")
	env.Equal(uint64(1), counter, "unexpected counter value")
}

func testRunBlockDifficulty(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	_, deployTx, simple, err := localgen.DeploySimple(&auth, env.L2.Client)
	env.L2.Succeeds(deployTx, err)

	env.L2.Succeeds(simple.StoreDifficulty(&auth))
	difficulty, err := simple.GetBlockDifficulty(env.L2.CallOpts())
	env.Require(err)
	env.EqualBig(common.Big1, difficulty, "unexpected block difficulty")
}

func testRunDisableL1Charging(env *systest.Env) {
	addr := common.HexToAddress("0x12345678")

	gasWithL1Charging, err := env.L2.Client.EstimateGas(env.Ctx, ethereum.CallMsg{To: &addr})
	env.Require(err)

	gasWithoutL1Charging, err := env.L2.Client.EstimateGas(env.Ctx, ethereum.CallMsg{To: &addr, SkipL1Charging: true})
	env.Require(err)

	env.True(gasWithL1Charging > gasWithoutL1Charging, "SkipL1Charging didn't disable L1 charging")
	env.Equal(params.TxGas, gasWithoutL1Charging, "incorrect gas estimate with disabled L1 charging")

	_, err = env.L2.Client.CallContract(env.Ctx, ethereum.CallMsg{To: &addr, Gas: gasWithL1Charging}, nil)
	env.Require(err)

	_, err = env.L2.Client.CallContract(env.Ctx, ethereum.CallMsg{To: &addr, Gas: gasWithoutL1Charging}, nil)
	env.NotNil(err, "CallContract passed with insufficient gas")

	_, err = env.L2.Client.CallContract(env.Ctx, ethereum.CallMsg{To: &addr, Gas: gasWithoutL1Charging, SkipL1Charging: true}, nil)
	env.Require(err)
}
