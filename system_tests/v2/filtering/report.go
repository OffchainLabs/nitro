// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package filtering

import (
	"context"
	"math/big"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/arbitrum/filter"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"

	filteringreportapi "github.com/offchainlabs/nitro/cmd/filtering-report/api"
	"github.com/offchainlabs/nitro/cmd/filtering-report/forwarder"
	"github.com/offchainlabs/nitro/cmd/filtering-report/signer/signertest"
	"github.com/offchainlabs/nitro/cmd/genericconf"
	"github.com/offchainlabs/nitro/execution/gethexec/addressfilter"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/sqsclient"
)

type reportService struct {
	rpcURL   string
	endpoint *forwarder.MockExternalEndpoint
}

// filteringReport starts a service for the node's filtered-tx reports. Its
// forwarder signs each report and posts it to the result's endpoint.
var filteringReport = systest.NewPreBuild(func(s *systest.PreBuildEnv) reportService {
	queue := &sqsclient.MockQueueClient{}
	pair := signertest.NewSigningPair(s.T)
	endpoint := forwarder.NewMockExternalEndpoint(s.T, pair.Verifier)
	stack := filteringreportapi.NewTestStack(s.T, queue, &genericconf.HTTPClientConfigDefault, pair.Signer)
	fwd := forwarder.NewTestForwarder(s.T, queue, nil, endpoint.URL(), pair.Signer)
	fwd.Start(s.T.Context())
	s.T.Cleanup(fwd.StopAndWait)
	return reportService{rpcURL: stack.HTTPEndpoint(), endpoint: endpoint}
})

var withFilteringReport = systest.Compose(
	systest.WithPreBuild(filteringReport),
	systest.WithNodeConfig(func(c *systest.NodeConfig, env *systest.Env) {
		c.Exec.TransactionFiltering.FilteringReportRPCClient.URL = filteringReport.Get(env).rpcURL
	}),
)

var withReportedAddressFilter = systest.Compose(systest.WithAddressFilter(), withFilteringReport)

func init() {
	systest.Test(testRunAddressFilterTopLevelDeployment, withReportedAddressFilter)
	systest.TestCase(testRunAddressFilter, "CallToContract", innerCall{(*localgen.AddressFilterTest).CallTarget, false}, withReportedAddressFilter)
	systest.TestCase(testRunAddressFilter, "CallToEOA", innerCall{(*localgen.AddressFilterTest).CallTarget, true}, withReportedAddressFilter)
	systest.TestCase(testRunAddressFilter, "DelegateCallToContract", innerCall{(*localgen.AddressFilterTest).DelegatecallTarget, false}, withReportedAddressFilter)
	systest.TestCase(testRunAddressFilter, "DelegateCallToEOA", innerCall{(*localgen.AddressFilterTest).DelegatecallTarget, true}, withReportedAddressFilter)
	systest.TestCase(testRunAddressFilter, "CallCodeToContract", innerCall{(*localgen.AddressFilterTest).CallcodeTarget, false}, withReportedAddressFilter)
	systest.TestCase(testRunAddressFilter, "CallCodeToEOA", innerCall{(*localgen.AddressFilterTest).CallcodeTarget, true}, withReportedAddressFilter)
	systest.TestCase(testRunAddressFilter, "StaticCallToContract", innerCall{(*localgen.AddressFilterTest).StaticcallTargetTx, false}, withReportedAddressFilter)
	systest.TestCase(testRunAddressFilter, "StaticCallToEOA", innerCall{(*localgen.AddressFilterTest).StaticcallTargetTx, true}, withReportedAddressFilter)
}

// innerCall is a CALL-family opcode a caller contract runs against an EOA or a contract target.
type innerCall struct {
	invoke    func(*localgen.AddressFilterTest, *bind.TransactOpts, common.Address) (*types.Transaction, error)
	eoaTarget bool
}

func testRunAddressFilter(c innerCall) systest.Scenario {
	return func(env *systest.Env) {
		endpoint := filteringReport.Get(env).endpoint

		auth := env.L2.TransactOpts("Owner")
		_, caller := deployAddressFilterTest(env, &auth)
		newTarget := func(name string) common.Address {
			if c.eoaTarget {
				env.L2.Info.GenerateAccount(name)
				return env.L2.Info.GetAddress(name)
			}
			addr, _ := deployAddressFilterTest(env, &auth)
			return addr
		}

		targetAddr := newTarget("FilteredEOA")
		env.L2.SetFilteredAddresses(targetAddr)

		unsent := env.L2.TransactOpts("Owner")
		unsent.NoSend = true
		tx, err := c.invoke(caller, &unsent, targetAddr)
		env.Require(err)
		requireFilteredError(env, env.L2.Client.SendTransaction(env.Ctx, tx), "an inner call to a filtered address")

		report := nextReport(env, endpoint)
		checkCommonReportFields(env, report, tx)
		requireDirectFilteredAddress(env, report, targetAddr, filter.ReasonCallTarget)

		env.L2.Succeeds(c.invoke(caller, &auth, newTarget("CleanEOA")))

		env.Require(endpoint.NoReport(env.Ctx, 500*time.Millisecond))
	}
}

func testRunAddressFilterTopLevelDeployment(env *systest.Env) {
	endpoint := filteringReport.Get(env).endpoint

	senderAddr := env.L2.Info.GetAddress("Owner")
	senderNonce, err := env.L2.Client.NonceAt(env.Ctx, senderAddr, nil)
	env.Require(err)
	// createAddr is the address the EVM will derive for the new contract when
	// state_transition processes the deployment tx (evm.Create -> evm.create).
	// We pre-compute it with the same formula so the filter can block it.
	createAddr := crypto.CreateAddress(senderAddr, senderNonce)

	env.L2.SetFilteredAddresses(createAddr)

	// Minimal init code: deploys a 0x35-byte runtime that always reverts. Same bytecode used by
	// AddressFilterTest.createContract — we only need a valid constructor that runs to completion.
	deployCode := common.FromHex("6080604052348015600f57600080fd5b50603580601d6000396000f3fe6080604052600080fdfea164736f6c6343000811000a")

	tx := env.L2.Info.PrepareTxTo("Owner", nil, 10_000_000, common.Big0, deployCode)
	err = env.L2.Client.SendTransaction(env.Ctx, tx)
	requireFilteredError(env, err, "a top-level deployment to a filtered address")

	report := nextReport(env, endpoint)
	checkCommonReportFields(env, report, tx)
	requireDirectFilteredAddress(env, report, createAddr, filter.ReasonCreate)
}

func nextReport(env *systest.Env, endpoint *forwarder.MockExternalEndpoint) *addressfilter.FilteredTxReport {
	ctx, cancel := context.WithTimeout(env.Ctx, 30*time.Second)
	defer cancel()
	report, err := endpoint.NextReportContext(ctx)
	env.Require(err)
	return report
}

func requireDirectFilteredAddress(env *systest.Env, report *addressfilter.FilteredTxReport, addr common.Address, reason filter.FilterReasonType) {
	env.True(!report.IsDelayed, "report should not be marked as delayed")
	i := slices.IndexFunc(report.FilteredAddresses, func(fa filter.FilteredAddressRecord) bool {
		return fa.Address == addr && fa.FilterReason.Reason == reason
	})
	env.True(i >= 0, "report should contain filtered address %s with reason %s, got %+v", addr.Hex(), reason, report.FilteredAddresses)
	env.True(report.FilteredAddresses[i].FilterReason.EventRuleMatch == nil, "expected nil EventRuleMatch for direct address filter with reason %s", reason)
}

// checkCommonReportFields checks the fields every filtered-tx report has against
// tx and the L2 chain.
func checkCommonReportFields(env *systest.Env, report *addressfilter.FilteredTxReport, tx *types.Transaction) {
	env.NotEmpty(report.TxHash, "report must have tx hash")
	env.NotEmpty(report.ID, "report ID must be set")
	parsedID, err := uuid.Parse(report.ID)
	env.Require(err, "report ID must be a valid UUID")
	env.Equal(uuid.Version(7), parsedID.Version(), "report ID must be a UUID v7")
	env.NotEmpty(report.TxRLP, "txRLP must be set")
	env.NotEmpty(report.FilteredAddresses, "report must contain at least one filtered address")
	chainID, err := env.L2.Client.ChainID(env.Ctx)
	env.Require(err)
	env.Equal(chainID.Uint64(), report.ChainID, "chainID")
	env.True(report.BlockNumber != 0, "block number shouldn't be genesis")
	env.True(!report.FilteredAt.IsZero(), "filteredAt must be populated")
	env.True(time.Since(report.FilteredAt).Abs() <= 5*time.Minute, "filteredAt must be recent, got %s", report.FilteredAt)

	// MarshalBinary writes the raw EIP-2718 envelope (type byte + payload) but
	// types.Transaction.UnmarshalBinary doesn't enable Arbitrum-aware parsing.
	// Re-wrap the bytes as an RLP byte-string so DecodeRLP (which does enable it)
	// can decode Arbitrum tx types like ArbitrumSubmitRetryableTx.
	encoded, err := rlp.EncodeToBytes(report.TxRLP)
	env.Require(err, "wrapping TxRLP for RLP decode")
	var decoded types.Transaction
	env.Require(rlp.DecodeBytes(encoded, &decoded), "TxRLP should decode to a transaction")
	env.Equal(decoded.Hash(), report.TxHash, "decoded txRLP hash should match txHash field")
	env.Equal(tx.Hash(), report.TxHash, "reported tx hash should match actual tx hash")
	env.Equal(tx.Hash(), decoded.Hash(), "decoded tx hash should match actual tx hash")

	parentBlock, err := env.L2.Client.BlockByNumber(env.Ctx, new(big.Int).SetUint64(report.BlockNumber-1))
	env.Require(err)
	env.Equal(parentBlock.Hash(), report.ParentBlockHash, "parent block hash should match hash of block N-1")
}
