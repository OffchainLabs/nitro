// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/big"
	"os"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/bold/testing/setup"
	"github.com/offchainlabs/nitro/cmd/chaininfo"
	"github.com/offchainlabs/nitro/cmd/genericconf"
	"github.com/offchainlabs/nitro/cmd/util"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/solgen/go/rollupgen"
	"github.com/offchainlabs/nitro/util/headerreader"
	"github.com/offchainlabs/nitro/validator/server_common"
)

func main() {
	glogger := log.NewGlogHandler(
		log.NewTerminalHandler(io.Writer(os.Stderr), false))
	glogger.Verbosity(log.LvlDebug)
	log.SetDefault(log.NewLogger(glogger))
	log.Info("deploying rollup")

	ctx := context.Background()

	l1conn := flag.String("l1conn", "", "l1 connection")
	l1keystore := flag.String("l1keystore", "", "l1 private key store")
	deployAccount := flag.String("l1DeployAccount", "", "l1 seq account to use (default is first account in keystore)")
	sequencerAddressString := flag.String("sequencerAddress", "", "the sequencer's address, authorized as the only batch poster")
	stakeTokenAddressString := flag.String("stakeToken", "", "address of the ERC20 token validators stake. Defaults to a newly deployed WETH")
	loserEscrowAddressString := flag.String("loserEscrowAddress", "", "the address which half of challenge loser's funds accumulate at. Defaults to the owner")
	wasmmoduleroot := flag.String("wasmmoduleroot", "", "WASM module root hash")
	wasmrootpath := flag.String("wasmrootpath", "", "path to machine folders")
	l1passphrase := flag.String("l1passphrase", "passphrase", "l1 private key file passphrase")
	l1privatekey := flag.String("l1privatekey", "", "l1 private key")
	outfile := flag.String("l1deployment", "deploy.json", "deployment output json file")
	l1ChainIdUint := flag.Uint64("l1chainid", 1337, "L1 chain ID")
	l2ChainConfig := flag.String("l2chainconfig", "l2_chain_config.json", "L2 chain config json file")
	l2ChainName := flag.String("l2chainname", "", "L2 chain name (will be included in chain info output json file)")
	l2ChainInfo := flag.String("l2chaininfo", "l2_chain_info.json", "L2 chain info output json file")
	txTimeout := flag.Duration("txtimeout", 10*time.Minute, "Timeout for the whole rollup deployment")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "Usage of %s, which deploys a BOLD rollup for dev and test chains:\n", os.Args[0])
		flag.PrintDefaults()
	}
	flag.Parse()
	l1ChainId := new(big.Int).SetUint64(*l1ChainIdUint)

	if *l2ChainName == "" {
		panic("must specify l2 chain name")
	}

	wallet := genericconf.WalletConfig{
		Pathname:   *l1keystore,
		Account:    *deployAccount,
		Password:   *l1passphrase,
		PrivateKey: *l1privatekey,
	}
	l1TransactionOpts, _, err := util.OpenWallet("l1", &wallet, l1ChainId)
	if err != nil {
		flag.Usage()
		log.Error("error reading keystore")
		panic(err)
	}

	l1client, err := ethclient.Dial(*l1conn)
	if err != nil {
		flag.Usage()
		log.Error("error creating l1client")
		panic(err)
	}

	if !common.IsHexAddress(*sequencerAddressString) && len(*sequencerAddressString) > 0 {
		panic("specified sequencer address is invalid")
	}
	sequencerAddress := common.HexToAddress(*sequencerAddressString)

	// DeployFullRollupStack configures the rollup through the UpgradeExecutor, whose only executor is the owner.
	ownerAddress := l1TransactionOpts.From

	loserEscrowAddress := ownerAddress
	if *loserEscrowAddressString != "" {
		if !common.IsHexAddress(*loserEscrowAddressString) {
			panic("specified loser escrow address is invalid")
		}
		loserEscrowAddress = common.HexToAddress(*loserEscrowAddressString)
	}

	var moduleRoot common.Hash
	if *wasmmoduleroot == "" {
		locator, err := server_common.NewMachineLocator(*wasmrootpath)
		if err != nil {
			panic(err)
		}
		moduleRoot = locator.LatestWasmModuleRoot()
	} else {
		moduleRoot = common.HexToHash(*wasmmoduleroot)
	}
	if moduleRoot == (common.Hash{}) {
		panic("wasmModuleRoot not found")
	}

	headerReaderConfig := headerreader.DefaultConfig
	headerReaderConfig.TxTimeout = *txTimeout

	chainConfigJson, err := os.ReadFile(*l2ChainConfig)
	if err != nil {
		panic(fmt.Errorf("failed to read l2 chain config file: %w", err))
	}
	var chainConfig params.ChainConfig
	err = json.Unmarshal(chainConfigJson, &chainConfig)
	if err != nil {
		panic(fmt.Errorf("failed to deserialize chain config: %w", err))
	}

	arbSys, _ := precompilesgen.NewArbSys(types.ArbSysAddress, l1client)
	l1Reader, err := headerreader.New(ctx, l1client, func() *headerreader.Config { return &headerReaderConfig }, arbSys)
	if err != nil {
		panic(fmt.Errorf("failed to create header reader: %w", err))
	}
	l1Reader.Start(ctx)
	defer l1Reader.StopAndWait()

	deployCtx, cancel := context.WithTimeout(ctx, *txTimeout)
	defer cancel()
	var stakeToken common.Address
	if *stakeTokenAddressString == "" {
		var tx *types.Transaction
		stakeToken, tx, _, err = localgen.DeployTestWETH9(l1TransactionOpts, l1client, "Weth", "WETH")
		if err != nil {
			panic(fmt.Errorf("failed to submit stake token deploy: %w", err))
		}
		if _, err := l1Reader.WaitForTxApproval(deployCtx, tx); err != nil {
			panic(fmt.Errorf("failed to deploy stake token: %w", err))
		}
	} else {
		if !common.IsHexAddress(*stakeTokenAddressString) {
			panic("specified stake token address is invalid")
		}
		stakeToken = common.HexToAddress(*stakeTokenAddressString)
	}

	parentChainIsArbitrum := l1Reader.IsParentChainArbitrum()
	boldAddresses, err := setup.DeployFullRollupStack(
		deployCtx,
		l1client,
		l1TransactionOpts,
		sequencerAddress,
		generateRollupConfig(moduleRoot, ownerAddress, &chainConfig, chainConfigJson, loserEscrowAddress, stakeToken),
		setup.RollupStackConfig{UseBlobs: !parentChainIsArbitrum},
	)
	if err != nil {
		flag.Usage()
		log.Error("error deploying on l1")
		panic(err)
	}
	deployedAddresses := &chaininfo.RollupAddresses{
		Bridge:                 boldAddresses.Bridge,
		Inbox:                  boldAddresses.Inbox,
		SequencerInbox:         boldAddresses.SequencerInbox,
		Rollup:                 boldAddresses.Rollup,
		UpgradeExecutor:        boldAddresses.UpgradeExecutor,
		ValidatorUtils:         boldAddresses.ValidatorUtils,
		ValidatorWalletCreator: boldAddresses.ValidatorWalletCreator,
		StakeToken:             stakeToken,
		DeployedAt:             boldAddresses.DeployedAt,
	}
	deployData, err := json.Marshal(deployedAddresses)
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(*outfile, deployData, 0600); err != nil {
		panic(err)
	}
	chainsInfo := []chaininfo.ChainInfo{
		{
			ChainName:             *l2ChainName,
			ParentChainId:         l1ChainId.Uint64(),
			ParentChainIsArbitrum: &parentChainIsArbitrum,
			ChainConfig:           &chainConfig,
			RollupAddresses:       deployedAddresses,
		},
	}
	chainsInfoJson, err := json.Marshal(chainsInfo)
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(*l2ChainInfo, chainsInfoJson, 0600); err != nil {
		panic(err)
	}
}

func generateRollupConfig(wasmModuleRoot common.Hash, rollupOwner common.Address, chainConfig *params.ChainConfig, serializedChainConfig []byte, loserStakeEscrow common.Address, stakeToken common.Address) rollupgen.Config {
	return rollupgen.Config{
		MiniStakeValues:     []*big.Int{big.NewInt(5), big.NewInt(4), big.NewInt(3), big.NewInt(2), big.NewInt(1)},
		ConfirmPeriodBlocks: 20,
		StakeToken:          stakeToken,
		BaseStake:           big.NewInt(1),
		WasmModuleRoot:      wasmModuleRoot,
		Owner:               rollupOwner,
		LoserStakeEscrow:    loserStakeEscrow,
		// DeployFullRollupStack overrides this with RollupStackConfig.MinimumAssertionPeriod.
		MinimumAssertionPeriod: big.NewInt(0),
		ValidatorAfkBlocks:     201600,
		ChainId:                chainConfig.ChainID,
		ChainConfig:            string(serializedChainConfig),
		SequencerInboxMaxTimeVariation: rollupgen.ISequencerInboxMaxTimeVariation{
			DelayBlocks:   big.NewInt(60 * 60 * 24 / 15),
			FutureBlocks:  big.NewInt(12),
			DelaySeconds:  big.NewInt(60 * 60 * 24),
			FutureSeconds: big.NewInt(60 * 60),
		},
		LayerZeroBlockEdgeHeight:     big.NewInt(1 << 5),
		LayerZeroBigStepEdgeHeight:   big.NewInt(1 << 10),
		LayerZeroSmallStepEdgeHeight: big.NewInt(1 << 10),
		GenesisAssertionState: rollupgen.AssertionState{
			GlobalState:    rollupgen.GlobalState{},
			MachineStatus:  1, // Finished
			EndHistoryRoot: [32]byte{},
		},
		GenesisInboxCount:          common.Big0,
		NumBigStepLevel:            3,
		ChallengeGracePeriodBlocks: 3,
		// Threshold 0 leaves the delay buffer off.
		BufferConfig: rollupgen.BufferConfig{
			Threshold:            0,
			Max:                  14400,
			ReplenishRateInBasis: 500,
		},
		// At 0 the rollup reports the parent chain's current base fee. A dev L1 decays that to 1 wei,
		// which zeroes every L1 data cost ArbOS charges.
		DataCostEstimate: new(big.Int).Set(arbostypes.DefaultInitialL1BaseFee),
	}
}
