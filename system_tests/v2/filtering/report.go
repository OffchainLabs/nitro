// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package filtering

import (
	"context"
	"fmt"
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
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/sqsclient"
	"github.com/offchainlabs/nitro/util/testhelpers"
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
	systest.Test(testRunAddressFilterDirectTransfer, withReportedAddressFilter)
	systest.Test(testRunAddressFilterArbSysWithdrawEth, withReportedAddressFilter)
	systest.Test(testRunAddressFilterMultipleTxsInBlock, withReportedAddressFilter)
	systest.Test(testRunAddressFilterEventRuleReport, withReportedAddressFilter, withTransferEventRules)
	systest.Test(testRunAddressFilterCreate, withReportedAddressFilter)
	systest.Test(testRunAddressFilterCreate2, withReportedAddressFilter)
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

		tx, err := c.invoke(caller, unsent(auth), targetAddr)
		env.Require(err)
		requireReportedFilter(env, endpoint, tx, targetAddr, filter.ReasonCallTarget)

		env.L2.Succeeds(c.invoke(caller, &auth, newTarget("CleanEOA")))

		requireNoReport(env, endpoint)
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
	requireReportedFilter(env, endpoint, tx, createAddr, filter.ReasonCreate)
}

func testRunAddressFilterDirectTransfer(env *systest.Env) {
	endpoint := filteringReport.Get(env).endpoint

	for _, name := range []string{"FilteredUser", "NormalUser", "AnotherUser"} {
		env.L2.Info.GenerateAccount(name)
		env.L2.TransferBalance("Owner", name, big.NewInt(1e18))
	}
	filtered := env.L2.Info.GetAddress("FilteredUser")
	env.L2.SetFilteredAddresses(filtered)
	transfer := func(from, to string) *types.Transaction {
		return env.L2.Info.PrepareTx(from, to, env.L2.Info.TransferGas, big.NewInt(1e12), nil)
	}

	requireReportedFilter(env, endpoint, transfer("NormalUser", "FilteredUser"), filtered, filter.ReasonTo)
	requireReportedFilter(env, endpoint, transfer("FilteredUser", "NormalUser"), filtered, filter.ReasonFrom)

	env.L2.Send(transfer("NormalUser", "AnotherUser"))
	requireNoReport(env, endpoint)
}

func testRunAddressFilterArbSysWithdrawEth(env *systest.Env) {
	endpoint := filteringReport.Get(env).endpoint

	env.L2.Info.GenerateAccount("Withdrawer")
	env.L2.TransferBalance("Owner", "Withdrawer", big.NewInt(1e18))
	filteredDest := testhelpers.RandomAddress()
	env.L2.SetFilteredAddresses(filteredDest)

	arbSys := systest.Bind(env.L2, precompilesgen.NewArbSys, types.ArbSysAddress)
	auth := env.L2.TransactOpts("Withdrawer")
	auth.Value = big.NewInt(1e15)
	tx, err := arbSys.WithdrawEth(unsent(auth), filteredDest)
	env.Require(err)
	requireReportedFilter(env, endpoint, tx, filteredDest, filter.ReasonToL1)

	env.L2.Succeeds(arbSys.WithdrawEth(&auth, testhelpers.RandomAddress()))
	requireNoReport(env, endpoint)
}

// testRunAddressFilterMultipleTxsInBlock sequences filtered txs between clean ones in
// one block, and requires each report to name only its own tx's filtered address.
func testRunAddressFilterMultipleTxsInBlock(env *systest.Env) {
	endpoint := filteringReport.Get(env).endpoint

	filteredA, filteredB := testhelpers.RandomAddress(), testhelpers.RandomAddress()
	env.L2.SetFilteredAddresses(filteredA, filteredB)
	// A filtered tx never takes its sender's nonce, so each tx has its own sender.
	transfer := func(i int, to common.Address) *types.Transaction {
		sender := fmt.Sprintf("Sender%d", i)
		env.L2.Info.GenerateAccount(sender)
		env.L2.TransferBalance("Owner", sender, big.NewInt(1e18))
		return env.L2.Info.PrepareTxTo(sender, &to, env.L2.Info.TransferGas, big.NewInt(1e12), nil)
	}
	recipients := []common.Address{testhelpers.RandomAddress(), filteredA, testhelpers.RandomAddress(), filteredB, testhelpers.RandomAddress()}
	txs := make([]*types.Transaction, len(recipients))
	for i, to := range recipients {
		txs[i] = transfer(i, to)
	}
	badA, badB := txs[1], txs[3]

	block, errs := env.L2.SequenceInOneBlock(txs...)
	env.NotNil(block, "no block was sequenced")
	for i, tx := range txs {
		if recipients[i] == filteredA || recipients[i] == filteredB {
			requireFilteredError(env, errs[i], fmt.Sprintf("tx %d", i))
			continue
		}
		env.Require(errs[i], "clean tx %d", i)
		env.Equal(block.NumberU64(), env.L2.Succeeds(tx, nil).BlockNumber.Uint64(), "clean tx %d block", i)
	}

	reports := map[common.Hash]*addressfilter.FilteredTxReport{}
	for range 2 {
		report := nextReport(env, endpoint)
		reports[report.TxHash] = report
	}
	requireNoReport(env, endpoint)
	for _, c := range []struct {
		tx              *types.Transaction
		filtered, other common.Address
	}{{badA, filteredA, filteredB}, {badB, filteredB, filteredA}} {
		report := reports[c.tx.Hash()]
		env.NotNil(report, "no report for tx %s", c.tx.Hash())
		checkSequencerReport(env, report, c.tx.Hash())
		requireDirectFilteredAddress(env, report, c.filtered, filter.ReasonTo)
		env.False(slices.ContainsFunc(report.FilteredAddresses, func(fa filter.FilteredAddressRecord) bool { return fa.Address == c.other }),
			"report for tx %s names the other tx's filtered address %s", c.tx.Hash(), c.other)
	}
}

func testRunAddressFilterEventRuleReport(env *systest.Env) {
	endpoint := filteringReport.Get(env).endpoint

	auth := env.L2.TransactOpts("Owner")
	emitter, contract := deployAddressFilterTest(env, &auth)
	filtered := testhelpers.RandomAddress()
	env.L2.SetFilteredAddresses(filtered)

	tx, err := contract.EmitTransfer(unsent(auth), auth.From, filtered)
	env.Require(err)
	requireFilteredSend(env, tx, "a Transfer event to a filtered address")

	report := nextReport(env, endpoint)
	checkSequencerReport(env, report, tx.Hash())
	requireTransferRuleMatch(env, report, emitter, auth.From, filtered)
}

func testRunAddressFilterCreate(env *systest.Env) {
	endpoint := filteringReport.Get(env).endpoint

	auth := env.L2.TransactOpts("Owner")
	callerAddr, caller := deployAddressFilterTest(env, &auth)
	nonce, err := env.L2.Client.NonceAt(env.Ctx, callerAddr, nil)
	env.Require(err)
	createAddr := crypto.CreateAddress(callerAddr, nonce)
	env.L2.SetFilteredAddresses(createAddr)

	tx, err := caller.CreateContract(unsent(auth))
	env.Require(err)
	requireReportedFilter(env, endpoint, tx, createAddr, filter.ReasonCreate)

	// The filtered CREATE left the caller's nonce alone, so the next one targets the same address.
	env.L2.SetFilteredAddresses()
	env.L2.Succeeds(caller.CreateContract(&auth))
	requireNoReport(env, endpoint)
}

func testRunAddressFilterCreate2(env *systest.Env) {
	endpoint := filteringReport.Get(env).endpoint

	auth := env.L2.TransactOpts("Owner")
	_, caller := deployAddressFilterTest(env, &auth)
	salt := [32]byte{1, 2, 3}
	create2Addr, err := caller.ComputeCreate2Address(env.L2.CallOpts(), salt)
	env.Require(err)
	env.L2.SetFilteredAddresses(create2Addr)

	tx, err := caller.Create2Contract(unsent(auth), salt)
	env.Require(err)
	requireReportedFilter(env, endpoint, tx, create2Addr, filter.ReasonCreate)

	env.L2.Succeeds(caller.Create2Contract(&auth, [32]byte{4, 5, 6}))
	requireNoReport(env, endpoint)
}

// unsent returns a copy of auth that signs a tx without sending it, so the
// scenario keeps the tx the node filters to check against its report.
func unsent(auth bind.TransactOpts) *bind.TransactOpts {
	auth.NoSend = true
	return &auth
}

// requireReportedFilter sends tx, requires the node to filter it, and checks its
// report names addr for reason.
func requireReportedFilter(env *systest.Env, endpoint *forwarder.MockExternalEndpoint, tx *types.Transaction, addr common.Address, reason filter.FilterReasonType) {
	requireFilteredSend(env, tx, fmt.Sprintf("a tx filtered for %s", reason))
	report := nextReport(env, endpoint)
	checkSequencerReport(env, report, tx.Hash())
	requireDirectFilteredAddress(env, report, addr, reason)
}

// requireTransferRuleMatch requires report to show the Transfer event rule filtering
// address to, on the log emitter wrote for AddressFilterTest.emitTransfer(from, to).
func requireTransferRuleMatch(env *systest.Env, report *addressfilter.FilteredTxReport, emitter, from, to common.Address) {
	match := filteredAddressRecord(env, report, to, filter.ReasonEventRule).FilterReason.EventRuleMatch
	env.NotNil(match, "event rule record has no match")
	env.Equal(transferEvent, match.MatchedEvent, "matched event")
	env.Equal(2, match.MatchedTopicIndex, "matched topic index")
	env.NotNil(match.RawLog, "matched log")
	env.Equal(emitter, match.RawLog.Address, "matched log address")
	topics := []common.Hash{crypto.Keccak256Hash([]byte(transferEvent)), common.BytesToHash(from.Bytes()), common.BytesToHash(to.Bytes())}
	env.Equal(topics, match.RawLog.Topics, "matched log topics")
	env.Equal(common.BigToHash(big.NewInt(1)).Bytes(), []byte(match.RawLog.Data), "matched log data")
}

// requireNoReport requires endpoint to receive no report within half a second.
func requireNoReport(env *systest.Env, endpoint *forwarder.MockExternalEndpoint) {
	env.Require(endpoint.NoReport(env.Ctx, 500*time.Millisecond))
}

func nextReport(env *systest.Env, endpoint *forwarder.MockExternalEndpoint) *addressfilter.FilteredTxReport {
	ctx, cancel := context.WithTimeout(env.Ctx, 30*time.Second)
	defer cancel()
	report, err := endpoint.NextReportContext(ctx)
	env.Require(err)
	return report
}

func requireDirectFilteredAddress(env *systest.Env, report *addressfilter.FilteredTxReport, addr common.Address, reason filter.FilterReasonType) {
	record := filteredAddressRecord(env, report, addr, reason)
	env.True(record.FilterReason.EventRuleMatch == nil, "expected nil EventRuleMatch for direct address filter with reason %s", reason)
}

func filteredAddressRecord(env *systest.Env, report *addressfilter.FilteredTxReport, addr common.Address, reason filter.FilterReasonType) filter.FilteredAddressRecord {
	i := slices.IndexFunc(report.FilteredAddresses, func(fa filter.FilteredAddressRecord) bool {
		return fa.Address == addr && fa.FilterReason.Reason == reason
	})
	env.True(i >= 0, "report should contain filtered address %s with reason %s, got %+v", addr.Hex(), reason, report.FilteredAddresses)
	return report.FilteredAddresses[i]
}

// checkSequencerReport checks the report of a tx sent to the sequencer, not through
// the delayed inbox.
func checkSequencerReport(env *systest.Env, report *addressfilter.FilteredTxReport, txHash common.Hash) {
	checkCommonReportFields(env, report, txHash)
	env.False(report.IsDelayed, "report should not be marked as delayed")
}

// checkDelayedReport checks the report of a delayed tx. Each caller posts one tx per
// delayed message, so that tx follows only the start-block tx in its block.
func checkDelayedReport(env *systest.Env, report *addressfilter.FilteredTxReport, txHash common.Hash) {
	checkCommonReportFields(env, report, txHash)
	env.True(report.IsDelayed, "report should be marked as delayed")
	env.NotNil(report.DelayedReportData, "delayed report data should be set")
	env.True(report.DelayedReportData.InboxRequestId != (common.Hash{}), "InboxRequestId should be set")
	env.Equal(uint64(1), report.PositionInBlock, "position in block")
}

// checkCommonReportFields checks the fields every filtered-tx report has against
// the filtered tx and the L2 chain.
func checkCommonReportFields(env *systest.Env, report *addressfilter.FilteredTxReport, txHash common.Hash) {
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
	env.Equal(txHash, report.TxHash, "reported tx hash should match actual tx hash")
	env.Equal(txHash, decoded.Hash(), "decoded tx hash should match actual tx hash")

	parentBlock, err := env.L2.Client.BlockByNumber(env.Ctx, new(big.Int).SetUint64(report.BlockNumber-1))
	env.Require(err)
	env.Equal(parentBlock.Hash(), report.ParentBlockHash, "parent block hash should match hash of block N-1")
}
