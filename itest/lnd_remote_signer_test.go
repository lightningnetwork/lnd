package itest

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/lightningnetwork/lnd/aezeed"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lncfg"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/invoicesrpc"
	"github.com/lightningnetwork/lnd/lnrpc/signrpc"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"github.com/lightningnetwork/lnd/lnrpc/watchonlyrpc"
	"github.com/lightningnetwork/lnd/lntest"
	"github.com/lightningnetwork/lnd/lntest/node"
	"github.com/lightningnetwork/lnd/lntest/port"
	"github.com/lightningnetwork/lnd/lntest/wait"
	"github.com/lightningnetwork/lnd/lnwallet/rpcwallet"
	"github.com/lightningnetwork/lnd/signal"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// remoteSignerTestCases defines a set of test cases to run against the remote
// signer.
var remoteSignerTestCases = []*lntest.TestCase{
	{
		Name:     "random seed",
		TestFunc: testRemoteSignerRandomSeed,
	},
	{
		Name:     "random seed outbound",
		TestFunc: testRemoteSignerRandomSeedOutbound,
	},
	{
		Name:     "account import",
		TestFunc: testRemoteSignerAccountImport,
	},
	{
		Name:     "account import outbound",
		TestFunc: testRemoteSignerAccountImportOutbound,
	},
	{
		Name:     "tapscript import",
		TestFunc: testRemoteSignerTapscriptImport,
	},
	{
		Name:     "tapscript import outbound",
		TestFunc: testRemoteSignerTapscriptImportOutbound,
	},
	{
		Name:     "channel open",
		TestFunc: testRemoteSignerChannelOpen,
	},
	{
		Name:     "channel open outbound",
		TestFunc: testRemoteSignerChannelOpenOutbound,
	},
	{
		Name:     "funding input types",
		TestFunc: testRemoteSignerChannelFundingInputTypes,
	},
	{
		Name:     "funding input types outbound",
		TestFunc: testRemoteSignerChannelFundingInputTypesOutbound,
	},
	{
		Name:     "funding async payments",
		TestFunc: testRemoteSignerAsyncPayments,
	},
	{
		Name:     "funding async payments outbound",
		TestFunc: testRemoteSignerAsyncPaymentsOutbound,
	},
	{
		Name:     "funding async payments taproot",
		TestFunc: testRemoteSignerAsyncPaymentsTaproot,
	},
	{
		Name:     "funding async payments taproot outbound",
		TestFunc: testRemoteSignerAsyncPaymentsTaprootOutbound,
	},
	{
		Name:     "funding async payments taproot final",
		TestFunc: testRemoteSignerAsyncPaymentsTaprootFinal,
	},
	{
		Name:     "funding async payments taproot final outbound",
		TestFunc: testRemoteSignerAsyncPaymentsTaprootFinalOutbound,
	},
	{
		Name:     "shared key",
		TestFunc: testRemoteSignerSharedKey,
	},
	{
		Name:     "shared key outbound",
		TestFunc: testRemoteSignerSharedKeyOutbound,
	},
	{
		Name:     "bump fee",
		TestFunc: testRemoteSignerBumpFee,
	},
	{
		Name:     "bump fee outbound",
		TestFunc: testRemoteSignerBumpFeeOutbound,
	},
	{
		Name:     "psbt",
		TestFunc: testRemoteSignerPSBT,
	},
	{
		Name:     "psbt outbound",
		TestFunc: testRemoteSignerPSBTOutbound,
	},
	{
		Name:     "sign output raw",
		TestFunc: testRemoteSignerSignOutputRaw,
	},
	{
		Name:     "sign output raw outbound",
		TestFunc: testRemoteSignerSignOutputRawOutbound,
	},
	{
		Name:     "verify msg",
		TestFunc: testRemoteSignerSignVerifyMsg,
	},
	{
		Name:     "verify msg outbound",
		TestFunc: testRemoteSignerSignVerifyMsgOutbound,
	},
	{
		Name:     "taproot",
		TestFunc: testRemoteSignerTaproot,
	},
	{
		Name:     "taproot outbound",
		TestFunc: testRemoteSignerTaprootOutbound,
	},
	{
		Name:     "receive key",
		TestFunc: testRemoteSignerReceiveKey,
	},
	{
		Name:     "receive key outbound",
		TestFunc: testRemoteSignerReceiveKeyOutbound,
	},
	{
		Name:     "receive key admin macaroon",
		TestFunc: testRemoteSignerReceiveKeyAdminMacaroon,
	},
}

var (
	rootKey = "tprv8ZgxMBicQKsPe6jS4vDm2n7s42Q6MpvghUQqMmSKG7bTZvGKtjrcU3" +
		"PGzMNG37yzxywrcdvgkwrr8eYXJmbwdvUNVT4Ucv7ris4jvA7BUmg"

	nodePubKey = "033f55d436d4f7d24aeffb1b976647380f22ebf9e74390e8c76dcff" +
		"9fea0093b7a"

	accounts = []*lnrpc.WatchOnlyAccount{{
		Purpose: waddrmgr.KeyScopeBIP0049Plus.Purpose,
		// We always use the mainnet coin type for our BIP49/84/86
		// addresses!
		CoinType: 0,
		Account:  0,
		Xpub: "tpubDDXEYWvGCTytEF6hBog9p4qr2QBUvJhh4P2wM4qHHv9N489khk" +
			"QoGkBXDVoquuiyBf8SKBwrYseYdtq9j2v2nttPpE8qbuW3sE2MCk" +
			"FPhTq",
	}, {
		Purpose: waddrmgr.KeyScopeBIP0084.Purpose,
		// We always use the mainnet coin type for our BIP49/84/86
		// addresses!
		CoinType: 0,
		Account:  0,
		Xpub: "tpubDDWAWrSLRSFrG1KdqXMQQyTKYGSKLKaY7gxpvK7RdV3e3Dkhvu" +
			"W2GgsFvsPN4RGmuoYtUgZ1LHZE8oftz7T4mzc1BxGt5rt8zJcVQi" +
			"KTPPV",
	}, {
		Purpose: waddrmgr.KeyScopeBIP0086.Purpose,
		// We always use the mainnet coin type for our BIP49/84/86
		// addresses!
		CoinType: 0,
		Account:  0,
		Xpub: "tpubDDtdXpdJFU2zFKWHJwe5M2WtYtcV7qSWtKohT9VP9zarNSwKnm" +
			"kwDQawsu1vUf9xwXhUDYXbdUqpcrRTn9bLyW4BAVRimZ4K7r5o1J" +
			"S924u",
	}}
)

// remoteSignerTestCase defines a test case for the remote signer test suite.
type remoteSignerTestCase struct {
	randomSeed bool

	// verifyBirthday enables deterministic aezeed initialization on the
	// inbound random-seed signer and asserts master key birthday
	// propagation into the watch-only wallet.
	verifyBirthday bool

	sendCoins  bool
	commitType lnrpc.CommitmentType
	isOutbound bool
	fn         func(tt *lntest.HarnessTest, wo, carol *node.HarnessNode)

	// receiveKeyMacaroon makes the inbound watch-only node reach its
	// signer with a macaroon that carries signer:receivekey instead of
	// the admin macaroon of the signer.
	receiveKeyMacaroon bool

	// watchOnlyArgs are extra arguments of the watch-only node.
	watchOnlyArgs []string

	// signerFn, if set, runs instead of fn and also gets the signer.
	signerFn func(tt *lntest.HarnessTest, signer, wo *node.HarnessNode)
}

// prepareInboundRemoteSignerTest prepares a test case using an inbound remote
// signer for the test suite by creating three nodes.
func prepareInboundRemoteSignerTest(ht *lntest.HarnessTest,
	tc remoteSignerTestCase) (*node.HarnessNode, *node.HarnessNode,
	*node.HarnessNode) {

	// Signer is our signing node and has the wallet with the full master
	// private key. We test that we can create the watch-only wallet from
	// the exported accounts but also from a static key to make sure the
	// derivation of the account public keys is correct in both cases.
	password := []byte("itestpassword")
	var (
		signerNodePubKey  = nodePubKey
		watchOnlyAccounts = deriveCustomScopeAccounts(ht.T)
		watchOnlyBirthday uint64
		signer            *node.HarnessNode
	)
	switch {
	case !tc.randomSeed:
		signer = ht.RestoreNodeWithSeed(
			"Signer", nil, password, nil, rootKey, 0, nil,
		)

	case tc.verifyBirthday:
		// Initialize the signer with a real aezeed wallet so its
		// address manager stores a deterministic birthday we can verify
		// through ListAccounts and propagate into the watch-only node.
		var mnemonic []string
		signer, mnemonic, _ = ht.NewNodeWithSeed(
			"Signer", nil, password, false,
		)
		signerNodePubKey = signer.PubKeyStr

		var seedMnemonic aezeed.Mnemonic
		require.Equal(ht, len(seedMnemonic), len(mnemonic))
		copy(seedMnemonic[:], mnemonic)

		cipherSeed, err := seedMnemonic.ToCipherSeed(password)
		require.NoError(ht, err)

		// btcwallet subtracts a 48-hour safety margin when storing the
		// wallet birthday in waddrmgr.
		expectedBirthday := uint64(
			cipherSeed.BirthdayTime().Add(-48 * time.Hour).Unix(),
		)

		rpcAccts := signer.RPC.ListAccounts(
			&walletrpc.ListAccountsRequest{},
		)
		require.Equal(
			ht, expectedBirthday,
			rpcAccts.MasterKeyBirthdayTimestamp,
		)
		watchOnlyBirthday = rpcAccts.MasterKeyBirthdayTimestamp

		watchOnlyAccounts, err = walletrpc.AccountsToWatchOnly(
			rpcAccts.Accounts,
		)
		require.NoError(ht, err)

	default:
		signer = ht.NewNode("Signer", nil)
		signerNodePubKey = signer.PubKeyStr

		rpcAccts := signer.RPC.ListAccounts(
			&walletrpc.ListAccountsRequest{},
		)

		var err error
		watchOnlyAccounts, err = walletrpc.AccountsToWatchOnly(
			rpcAccts.Accounts,
		)
		require.NoError(ht, err)
	}

	var commitArgs []string
	if tc.commitType == lnrpc.CommitmentType_SIMPLE_TAPROOT ||
		tc.commitType == lnrpc.CommitmentType_SIMPLE_TAPROOT_FINAL {

		commitArgs = lntest.NodeArgsForCommitType(
			tc.commitType,
		)
	}

	// The admin macaroon of the signer does not carry signer:receivekey,
	// so a watch-only node that needs the receive key family reaches its
	// signer with a macaroon baked for it.
	signerMacPath := signer.Cfg.AdminMacPath
	if tc.receiveKeyMacaroon {
		signerMacPath = bakeReceiveKeyMacaroon(ht, signer)
	}

	// WatchOnly is the node that has a watch-only wallet and uses the
	// Signer node for any operation that requires access to private keys.
	watchOnly := ht.NewNodeWatchOnly(
		"WatchOnly", append([]string{
			"--remotesigner.enable",
			fmt.Sprintf(
				"--remotesigner.rpchost=localhost:%d",
				signer.Cfg.RPCPort,
			),
			fmt.Sprintf(
				"--remotesigner.tlscertpath=%s",
				signer.Cfg.TLSCertPath,
			),
			fmt.Sprintf(
				"--remotesigner.macaroonpath=%s",
				signerMacPath,
			),

			// A single failed ping of the signer must not stop
			// the watch-only node with the remote signer exit
			// code (14). The ping can fail transiently, for
			// example when harness teardown removes the
			// signer's temporary directory while this node is
			// still running, or when a loaded CI runner stalls
			// the signer's RPC server beyond the one second
			// ping timeout. With three attempts (and the
			// default 30s backoff) only a signer that stays
			// unreachable for over a minute stops the node,
			// which in a test always indicates a real problem.
			"--healthcheck.remotesigner.attempts=3",
		}, append(commitArgs, tc.watchOnlyArgs...)...),
		password, &lnrpc.WatchOnly{
			MasterKeyBirthdayTimestamp: watchOnlyBirthday,
			MasterKeyFingerprint:       nil,
			Accounts:                   watchOnlyAccounts,
		},
	)

	resp := watchOnly.RPC.GetInfo()
	require.Equal(ht, signerNodePubKey, resp.IdentityPubkey)

	// Confirm the watch-only wallet persisted the exported birthday when
	// birthday verification is enabled, accounting for btcwallet's 48-hour
	// safety margin applied during wallet creation.
	if tc.verifyBirthday {
		watchOnlyAccts := watchOnly.RPC.ListAccounts(
			&walletrpc.ListAccountsRequest{},
		)
		expectedWatchOnlyBirthday := watchOnlyBirthday -
			uint64((48 * time.Hour).Seconds())
		require.Equal(
			ht, expectedWatchOnlyBirthday,
			watchOnlyAccts.MasterKeyBirthdayTimestamp,
		)
	}

	if tc.sendCoins {
		ht.FundCoins(btcutil.SatoshiPerBitcoin, watchOnly)
		ht.AssertWalletAccountBalance(
			watchOnly, "default",
			btcutil.SatoshiPerBitcoin, 0,
		)
	}

	carol := ht.NewNode("carol", commitArgs)
	ht.EnsureConnected(watchOnly, carol)

	return signer, watchOnly, carol
}

// prepareInboundRemoteSignerTest prepares a test case using an outbound remote
// signer for the test suite by creating three nodes.
func prepareOutboundRemoteSignerTest(ht *lntest.HarnessTest,
	tc remoteSignerTestCase) (*node.HarnessNode, *node.HarnessNode,
	*node.HarnessNode) {

	// Signer is our signing node and has the wallet with the full
	// master private key. We test that we can create the watch-only
	// wallet from the exported accounts but also from a static key
	// to make sure the derivation of the account public keys is
	// correct in both cases.
	password := []byte("itestpassword")
	var (
		signerNodePubKey  = nodePubKey
		watchOnlyAccounts = deriveCustomScopeAccounts(ht.T)
		signer            *node.HarnessNode
		err               error
	)

	var commitArgs []string
	if tc.commitType == lnrpc.CommitmentType_SIMPLE_TAPROOT ||
		tc.commitType == lnrpc.CommitmentType_SIMPLE_TAPROOT_FINAL {

		commitArgs = lntest.NodeArgsForCommitType(
			tc.commitType,
		)
	}

	// WatchOnly is the node that has a watch-only wallet and uses
	// the Signer node for any operation that requires access to
	// private keys. We use the outbound signer type here, meaning
	// that the watch-only node expects the signer to make an
	// outbound connection to it.
	rsHost := fmt.Sprintf("localhost:%d", port.NextAvailablePort())
	rsRpcListen := fmt.Sprintf(
		"--remotesigner.rpclisten=%s", rsHost,
	)

	watchOnly := ht.CreateNewNode(
		"WatchOnly", append([]string{
			"--remotesigner.enable",
			"--remotesigner.allowinboundconnection",
			"--remotesigner.timeout=30s",
			"--remotesigner.requesttimeout=30s",
			rsRpcListen,

			// As in prepareInboundRemoteSignerTest, tolerate
			// transient pings of the signer instead of
			// stopping the node after a single failure.
			"--healthcheck.remotesigner.attempts=3",
		}, append(commitArgs, tc.watchOnlyArgs...)...),
		password, true,
	)

	// As the signer node will make an outbound connection to the
	// watch-only node, we must specify the watch-only node's RPC
	// connection details in the signer's configuration.
	signerArgs := []string{
		"--watchonlynode.enable",
		"--watchonlynode.timeout=30s",
		"--watchonlynode.requesttimeout=10s",
		fmt.Sprintf(
			"--watchonlynode.rpchost=%s",
			rsHost,
		),
		fmt.Sprintf(
			"--watchonlynode.tlscertpath=%s",
			watchOnly.Cfg.TLSCertPath,
		),
		fmt.Sprintf(
			"--watchonlynode.macaroonpath=%s",
			watchOnly.Cfg.AdminMacPath,
		),
	}

	if !tc.randomSeed {
		signer = ht.RestoreNodeWithSeed(
			"Signer", signerArgs, password, nil, rootKey, 0,
			nil,
		)
	} else {
		signer = ht.NewNode("Signer", signerArgs)
		signerNodePubKey = signer.PubKeyStr

		rpcAccts := signer.RPC.ListAccounts(
			&walletrpc.ListAccountsRequest{},
		)

		watchOnlyAccounts, err = walletrpc.AccountsToWatchOnly(
			rpcAccts.Accounts,
		)
		require.NoError(ht, err)
	}

	// As the watch-only node will not fully start until the signer
	// node connects to it, we need to start the watch-only node
	// after having started the signer node.
	ht.StartWatchOnly(watchOnly, "WatchOnly", password,
		&lnrpc.WatchOnly{
			MasterKeyBirthdayTimestamp: 0,
			MasterKeyFingerprint:       nil,
			Accounts:                   watchOnlyAccounts,
		},
	)

	resp := watchOnly.RPC.GetInfo()
	require.Equal(ht, signerNodePubKey, resp.IdentityPubkey)

	if tc.sendCoins {
		ht.FundCoins(btcutil.SatoshiPerBitcoin, watchOnly)
		ht.AssertWalletAccountBalance(
			watchOnly, "default",
			btcutil.SatoshiPerBitcoin, 0,
		)
	}

	carol := ht.NewNode("carol", commitArgs)
	ht.EnsureConnected(watchOnly, carol)

	return signer, watchOnly, carol
}

func executeRemoteSignerTestCase(ht *lntest.HarnessTest,
	tc remoteSignerTestCase) {

	var signer, watchOnly, carol *node.HarnessNode

	if tc.isOutbound {
		signer, watchOnly, carol = prepareOutboundRemoteSignerTest(
			ht, tc,
		)
	} else {
		signer, watchOnly, carol = prepareInboundRemoteSignerTest(
			ht, tc,
		)
	}

	// Stop the watch-only node before harness cleanup can stop its signer
	// and remove the credentials used by the remote signer health check.
	defer ht.Shutdown(watchOnly)

	if tc.signerFn != nil {
		tc.signerFn(ht, signer, watchOnly)

		return
	}

	tc.fn(ht, watchOnly, carol)
}

func randomSeedTestCase(isOutbound bool) remoteSignerTestCase {
	return remoteSignerTestCase{
		randomSeed: true,
		isOutbound: isOutbound,
		fn: func(tt *lntest.HarnessTest, wo, carol *node.HarnessNode) {
			// Nothing more to test here.
		},
	}
}

// testRemoteSignerRandomSeed tests that a watch-only wallet can use a remote
// signing wallet to perform any signing or ECDH operations.
func testRemoteSignerRandomSeed(ht *lntest.HarnessTest) {
	tc := randomSeedTestCase(false)
	tc.verifyBirthday = true
	executeRemoteSignerTestCase(ht, tc)
}

// testRemoteSignerRandomSeed tests that a watch-only wallet can use an outbound
// remote signing wallet to perform any signing or ECDH operations.
func testRemoteSignerRandomSeedOutbound(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, randomSeedTestCase(true))
}

func accountImportTestCase(isOutbound bool) remoteSignerTestCase {
	return remoteSignerTestCase{
		isOutbound: isOutbound,
		fn: func(tt *lntest.HarnessTest, wo, carol *node.HarnessNode) {
			runWalletImportAccountScenario(
				tt, walletrpc.AddressType_WITNESS_PUBKEY_HASH,
				carol, wo,
			)
		},
	}
}

func testRemoteSignerAccountImport(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, accountImportTestCase(false))
}

func testRemoteSignerAccountImportOutbound(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, accountImportTestCase(true))
}

func tapscriptImportTestCase(ht *lntest.HarnessTest,
	isOutbound bool) remoteSignerTestCase {

	return remoteSignerTestCase{
		sendCoins:  true,
		isOutbound: isOutbound,
		fn: func(tt *lntest.HarnessTest, wo, carol *node.HarnessNode) {
			testTaprootImportTapscriptFullTree(ht, wo)
			testTaprootImportTapscriptPartialReveal(ht, wo)
			testTaprootImportTapscriptRootHashOnly(ht, wo)
			testTaprootImportTapscriptFullKey(ht, wo)

			testTaprootImportTapscriptFullKeyFundPsbt(ht, wo)
		},
	}
}

func testRemoteSignerTapscriptImport(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, tapscriptImportTestCase(ht, false))
}

func testRemoteSignerTapscriptImportOutbound(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, tapscriptImportTestCase(ht, true))
}

func channelOpenTestCase(isOutbound bool) remoteSignerTestCase {
	return remoteSignerTestCase{
		sendCoins:  true,
		isOutbound: isOutbound,
		fn: func(tt *lntest.HarnessTest, wo, carol *node.HarnessNode) {
			runBasicChannelCreationAndUpdates(tt, wo, carol)
		},
	}
}

func testRemoteSignerChannelOpen(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, channelOpenTestCase(false))
}

func testRemoteSignerChannelOpenOutbound(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, channelOpenTestCase(true))
}

func channelFundingInputTypesTestCase(isOutbound bool) remoteSignerTestCase {
	return remoteSignerTestCase{
		sendCoins:  false,
		isOutbound: isOutbound,
		fn: func(tt *lntest.HarnessTest, wo, carol *node.HarnessNode) {
			runChannelFundingInputTypes(tt, carol, wo)
		},
	}
}

func testRemoteSignerChannelFundingInputTypes(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, channelFundingInputTypesTestCase(false))
}

func testRemoteSignerChannelFundingInputTypesOutbound(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, channelFundingInputTypesTestCase(true))
}

func asyncPaymentsTestCase(isOutbound bool) remoteSignerTestCase {
	return remoteSignerTestCase{
		sendCoins:  true,
		isOutbound: isOutbound,
		fn: func(tt *lntest.HarnessTest, wo, carol *node.HarnessNode) {
			runAsyncPayments(tt, wo, carol, nil)
		},
	}
}

func testRemoteSignerAsyncPayments(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, asyncPaymentsTestCase(false))
}

func testRemoteSignerAsyncPaymentsOutbound(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, asyncPaymentsTestCase(true))
}

func asyncPaymentsTaprootTestCase(isOutbound bool) remoteSignerTestCase {
	return remoteSignerTestCase{
		sendCoins:  true,
		isOutbound: isOutbound,
		fn: func(tt *lntest.HarnessTest, wo, carol *node.HarnessNode) {
			commitType := lnrpc.CommitmentType_SIMPLE_TAPROOT

			runAsyncPayments(
				tt, wo, carol, &commitType,
			)
		},
		commitType: lnrpc.CommitmentType_SIMPLE_TAPROOT,
	}
}

func testRemoteSignerAsyncPaymentsTaproot(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, asyncPaymentsTaprootTestCase(false))
}

func testRemoteSignerAsyncPaymentsTaprootOutbound(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, asyncPaymentsTaprootTestCase(true))
}

func asyncPaymentsTaprootFinalTestCase(isOutbound bool) remoteSignerTestCase {
	return remoteSignerTestCase{
		sendCoins:  true,
		isOutbound: isOutbound,
		fn: func(tt *lntest.HarnessTest, wo, carol *node.HarnessNode) {
			commitType := lnrpc.CommitmentType_SIMPLE_TAPROOT_FINAL

			runAsyncPayments(
				tt, wo, carol, &commitType,
			)
		},
		commitType: lnrpc.CommitmentType_SIMPLE_TAPROOT_FINAL,
	}
}

func testRemoteSignerAsyncPaymentsTaprootFinal(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(
		ht, asyncPaymentsTaprootFinalTestCase(false),
	)
}

func testRemoteSignerAsyncPaymentsTaprootFinalOutbound(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, asyncPaymentsTaprootFinalTestCase(true))
}

func sharedKeyTestCase(isOutbound bool) remoteSignerTestCase {
	return remoteSignerTestCase{
		isOutbound: isOutbound,
		fn: func(tt *lntest.HarnessTest, wo, carol *node.HarnessNode) {
			runDeriveSharedKey(tt, wo)
		},
	}
}

func testRemoteSignerSharedKey(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, sharedKeyTestCase(false))
}

func testRemoteSignerSharedKeyOutbound(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, sharedKeyTestCase(true))
}

func bumpFeeTestCase(isOutbound bool) remoteSignerTestCase {
	return remoteSignerTestCase{
		sendCoins:  true,
		isOutbound: isOutbound,
		fn: func(tt *lntest.HarnessTest, wo, carol *node.HarnessNode) {
			runBumpFee(tt, wo)
		},
	}
}

func testRemoteSignerBumpFee(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, bumpFeeTestCase(false))
}

func testRemoteSignerBumpFeeOutbound(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, bumpFeeTestCase(true))
}

func psbtTestCase(ht *lntest.HarnessTest,
	isOutbound bool) remoteSignerTestCase {

	return remoteSignerTestCase{
		randomSeed: true,
		isOutbound: isOutbound,
		fn: func(tt *lntest.HarnessTest, wo, carol *node.HarnessNode) {
			// Fund the wallet reserve required by the two anchor
			// channels.
			tt.FundCoins(50_000, carol)
			runPsbtChanFundingWithNodes(
				tt, carol, wo, false,
				lnrpc.CommitmentType_ANCHORS,
			)
			runSignPsbtSegWitV0P2WKH(tt, wo)
			runSignPsbtSegWitV1KeySpendBip86(tt, wo)
			runSignPsbtSegWitV1KeySpendRootHash(tt, wo)
			runSignPsbtSegWitV1ScriptSpend(tt, wo)

			// The above tests all make sure we can sign for keys
			// that aren't in the wallet. But we also want to make
			// sure we can fund and then sign PSBTs from our wallet.
			runFundAndSignPsbt(ht, wo)

			// We also have a more specific funding test that does
			// a pay-join payment with Carol.
			ht.FundCoins(btcutil.SatoshiPerBitcoin, carol)
			runFundPsbt(ht, wo, carol)
		},
	}
}

func testRemoteSignerPSBT(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, psbtTestCase(ht, false))
}

func testRemoteSignerPSBTOutbound(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, psbtTestCase(ht, true))
}

func signOutputRawTestCase(isOutbound bool) remoteSignerTestCase {
	return remoteSignerTestCase{
		sendCoins:  true,
		isOutbound: isOutbound,
		fn: func(tt *lntest.HarnessTest, wo, carol *node.HarnessNode) {
			runSignOutputRaw(tt, wo)
		},
	}
}

func testRemoteSignerSignOutputRaw(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, signOutputRawTestCase(false))
}

func testRemoteSignerSignOutputRawOutbound(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, signOutputRawTestCase(true))
}

func signVerifyMsgTestCase(isOutbound bool) remoteSignerTestCase {
	return remoteSignerTestCase{
		sendCoins:  true,
		isOutbound: isOutbound,
		fn: func(tt *lntest.HarnessTest, wo, carol *node.HarnessNode) {
			runSignVerifyMessage(tt, wo)
		},
	}
}

func testRemoteSignerSignVerifyMsg(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, signVerifyMsgTestCase(false))
}

func testRemoteSignerSignVerifyMsgOutbound(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, signVerifyMsgTestCase(true))
}

func taprootTestCase(isOutbound bool) remoteSignerTestCase {
	return remoteSignerTestCase{
		sendCoins:  true,
		randomSeed: true,
		isOutbound: isOutbound,
		fn: func(tt *lntest.HarnessTest, wo, carol *node.HarnessNode) {
			testTaprootSendCoinsKeySpendBip86(tt, wo)
			testTaprootComputeInputScriptKeySpendBip86(tt, wo)
			testTaprootSignOutputRawScriptSpend(tt, wo)
			testTaprootSignOutputRawKeySpendBip86(tt, wo)
			testTaprootSignOutputRawKeySpendRootHash(tt, wo)

			muSig2Versions := []signrpc.MuSig2Version{
				signrpc.MuSig2Version_MUSIG2_VERSION_V040,
				signrpc.MuSig2Version_MUSIG2_VERSION_V100RC2,
			}
			for _, version := range muSig2Versions {
				testTaprootMuSig2KeySpendRootHash(
					tt, wo, version,
				)
				testTaprootMuSig2ScriptSpend(tt, wo, version)
				testTaprootMuSig2KeySpendBip86(tt, wo, version)
				testTaprootMuSig2CombinedLeafKeySpend(
					tt, wo, version,
				)
			}
		},
	}
}

func testRemoteSignerTaproot(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, taprootTestCase(false))
}

func testRemoteSignerTaprootOutbound(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, taprootTestCase(true))
}

// testOutboundRSMacaroonEnforcement tests that a valid macaroon including the
// `remotesigner` entity is required to connect to the dedicated remote signer
// RPC server of a watch-only node that expects an outbound remote signer.
func testOutboundRSMacaroonEnforcement(ht *lntest.HarnessTest) {
	// Ensure that the watch-only node uses a configuration that requires an
	// outbound remote signer during startup.
	remoteSignerHost := fmt.Sprintf(
		"localhost:%d", port.NextAvailablePort(),
	)

	// The watch-only node starts waiting for the signer to connect after it
	// has written its macaroons. Before the signer connects, this test
	// still has to open a stream with the invoice macaroon and start the
	// signer node, which can take a while on slow CI runners and remote
	// database backends. Give the signer the default timeout to connect.
	watchOnlyArgs := []string{
		"--rpcmiddleware.enable",
		"--remotesigner.enable",
		"--remotesigner.allowinboundconnection",
		fmt.Sprintf("--remotesigner.rpclisten=%s",
			remoteSignerHost),
		fmt.Sprintf("--remotesigner.timeout=%v", wait.DefaultTimeout),
		"--remotesigner.requesttimeout=15s",

		// As in prepareInboundRemoteSignerTest, tolerate transient
		// pings of the signer instead of stopping the node after a
		// single failure.
		"--healthcheck.remotesigner.attempts=3",
	}

	// Create the watch-only node. Note that we require authentication for
	// the watch-only node, as we want to test that the macaroon enforcement
	// works as expected.
	watchOnly := ht.CreateNewNode("WatchOnly", watchOnlyArgs, nil, false)

	startChan := make(chan error, 1)

	// Start the watch-only node in a goroutine as it requires a remote
	// signer to connect before it can fully start.
	go func() {
		startChan <- watchOnly.Start(ht.Context())
	}()

	// The watch-only node writes its non-admin macaroons during startup,
	// before it fully transitions to the ready state. Wait for the invoice
	// macaroon to exist before we try to use it below, otherwise this test
	// can race that file creation on slower CI runners. Opening the
	// database can take a while on remote backends, so use the default
	// timeout.
	_, err := watchOnly.ReadMacaroon(
		watchOnly.Cfg.InvoiceMacPath, wait.DefaultTimeout,
	)
	require.NoError(ht, err)

	// Set up a connection to the watch-only node. However, instead of using
	// the watch-only node's admin macaroon, we'll use the invoice macaroon.
	// The connection should not be allowed using this macaroon because it
	// lacks the `remotesigner` entity required when the signer node
	// connects to the watch-only node.
	connectionCfg := lncfg.ConnectionCfg{
		RPCHost:        remoteSignerHost,
		MacaroonPath:   watchOnly.Cfg.InvoiceMacPath,
		TLSCertPath:    watchOnly.Cfg.TLSCertPath,
		Timeout:        10 * time.Second,
		RequestTimeout: 10 * time.Second,
	}

	streamFeeder := rpcwallet.NewStreamFeeder(connectionCfg)
	var stream *rpcwallet.Stream
	err = wait.NoError(func() error {
		var err error
		stream, err = streamFeeder.GetStream(ht.Context())
		return err
	}, 15*time.Second)
	require.NoError(ht, err)

	defer func() {
		require.NoError(ht, stream.Close())
	}()

	// Since we're using an unauthorized macaroon, we should expect to be
	// denied access to the watch-only node.
	_, err = stream.Recv()
	require.ErrorContains(ht, err, "permission denied")

	// Finally, connect a real signer to the watch-only node so that
	// it can start up properly.
	signerArgs := []string{
		"--watchonlynode.enable",
		"--watchonlynode.timeout=30s",
		"--watchonlynode.requesttimeout=10s",
		fmt.Sprintf(
			"--watchonlynode.rpchost=%s",
			remoteSignerHost,
		),
		fmt.Sprintf(
			"--watchonlynode.tlscertpath=%s",
			watchOnly.Cfg.TLSCertPath,
		),
		fmt.Sprintf(
			"--watchonlynode.macaroonpath=%s",
			watchOnly.Cfg.AdminMacPath, // An authorized macaroon.
		),
	}

	signer := ht.NewNode("Signer", signerArgs)

	// Finally, wait and ensure that the watch-only node is able to start
	// up properly.
	err = <-startChan
	require.NoError(ht, err, "Shouldn't error on watch-only node startup")

	// The watch-only node stays connected to the signer and its health
	// check pings the signer through credentials that live in the signer's
	// temporary directory. Stop the watch-only node before harness cleanup
	// can remove the signer, so the shutdown cannot be read as the remote
	// signer health check failing (exit code 14).
	defer ht.Shutdown(watchOnly)

	// Bake the narrow stream credential only after the main RPC is active.
	// Restarting the same signer proves authorized reconnect and actual
	// signing, complementing the rejected invoice macaroon above.
	baked, err := watchOnly.RPC.LN.BakeMacaroon(
		ht.Context(), &lnrpc.BakeMacaroonRequest{
			Permissions: []*lnrpc.MacaroonPermission{
				{
					Entity: "remotesigner",
					Action: "generate",
				},
			},
		},
	)
	require.NoError(ht, err)

	credential, err := hex.DecodeString(baked.GetMacaroon())
	require.NoError(ht, err)

	macPath := filepath.Join(ht.TempDir(), "restricted-signer.macaroon")
	require.NoError(ht, os.WriteFile(macPath, credential, 0600))

	// Reuse the read-only middleware harness, but keep every assertion in
	// the owning test. The observer drains and acknowledges messages during
	// reconnect; its final result is returned through a buffered channel.
	observer := registerMiddleware(
		ht.T, watchOnly, &lnrpc.MiddlewareRegistration{
			MiddlewareName: "remote-signer-observer",
			ReadOnlyMode:   true,
		}, true,
	)
	defer observer.cancel()

	type observation struct {
		methods []string
		err     error
	}

	observed := make(chan observation, 1)
	controlSeen := make(chan struct{}, 1)

	go func() {
		var methods []string
		for {
			message, err := observer.stream.Recv()
			if err != nil {
				observed <- observation{
					methods: methods,
					err:     err,
				}

				return
			}

			method := message.GetRequest().GetMethodFullUri()
			if method == "" {
				method = message.GetResponse().
					GetMethodFullUri()
			}
			if method == "" {
				method = message.GetStreamAuth().
					GetMethodFullUri()
			}
			if method != "" {
				methods = append(methods, method)
			}

			err = observer.stream.Send(&lnrpc.RPCMiddlewareResponse{
				RefMsgId: message.GetMsgId(),
				MiddlewareMessage: &lnrpc.
					RPCMiddlewareResponse_Feedback{
					Feedback: &lnrpc.InterceptFeedback{},
				},
			})
			if err != nil {
				observed <- observation{
					methods: methods,
					err:     err,
				}

				return
			}

			if method == "/lnrpc.Lightning/GetInfo" {
				select {
				case controlSeen <- struct{}{}:

				default:
				}
			}
		}
	}()

	restrictedArgs := append([]string(nil), signerArgs...)
	restrictedArgs[len(restrictedArgs)-1] = fmt.Sprintf(
		"--watchonlynode.macaroonpath=%s", macPath,
	)
	ht.RestartNodeWithExtraArgs(signer, restrictedArgs)

	message := []byte("authorized outbound signer after reconnect")
	signed := watchOnly.RPC.SignMessage(message)
	recovered := watchOnly.RPC.VerifyMessage(message, signed.GetSignature())
	require.Equal(ht, signer.PubKeyStr, recovered.GetPubkey())

	watchOnly.RPC.GetInfo()
	select {
	case <-controlSeen:

	case <-time.After(defaultTimeout):
		require.Fail(ht, "main RPC was not observed by middleware")
	}

	observer.cancel()
	result := <-observed
	require.Equal(ht, codes.Canceled, status.Code(result.err))
	require.Contains(ht, result.methods, "/lnrpc.Lightning/GetInfo")
	streamMethod := watchonlyrpc.FullMethodSignCoordinatorStreams
	require.NotContains(ht, result.methods, streamMethod)

	// Cancel the middleware before the outage. A real signing request now
	// outlives the adapter's 15s request deadline; that deadline can
	// request shutdown, while the default valid health check remains the
	// backstop.
	ht.Shutdown(signer)
	ctx, cancel := context.WithTimeout(ht.Context(), 20*time.Second)
	defer cancel()
	_, err = watchOnly.RPC.LN.SignMessage(ctx, &lnrpc.SignMessageRequest{
		Msg: []byte("signer is offline"),
	})
	require.Error(ht, err)

	// The request deadline or default health check can trigger shutdown;
	// both causes have a failure exit status.
	var exitErr *exec.ExitError
	require.ErrorAs(ht, watchOnly.WaitForProcessExit(), &exitErr)
	require.Contains(ht, []signal.ExitCode{
		signal.ExitCodeCriticalError,
		signal.ExitCodeRemoteSigner,
	}, signal.ExitCode(exitErr.ExitCode()))
}

// deriveCustomScopeAccounts derives the first 255 default accounts of the
// custom lnd internal key scope.
func deriveCustomScopeAccounts(t *testing.T) []*lnrpc.WatchOnlyAccount {
	allAccounts := make([]*lnrpc.WatchOnlyAccount, 0, 255+len(accounts))
	allAccounts = append(allAccounts, accounts...)

	extendedRootKey, err := hdkeychain.NewKeyFromString(rootKey)
	require.NoError(t, err)

	path := []uint32{
		keychain.BIP0043Purpose + hdkeychain.HardenedKeyStart,
		harnessNetParams.HDCoinType + hdkeychain.HardenedKeyStart,
	}
	coinTypeKey, err := derivePath(extendedRootKey, path)
	require.NoError(t, err)
	for idx := uint32(0); idx <= 255; idx++ {
		accountPath := []uint32{idx + hdkeychain.HardenedKeyStart}
		accountKey, err := derivePath(coinTypeKey, accountPath)
		require.NoError(t, err)

		accountXPub, err := accountKey.Neuter()
		require.NoError(t, err)

		allAccounts = append(allAccounts, &lnrpc.WatchOnlyAccount{
			Purpose:  keychain.BIP0043Purpose,
			CoinType: harnessNetParams.HDCoinType,
			Account:  idx,
			Xpub:     accountXPub.String(),
		})
	}

	return allAccounts
}

// derivePath derives the given path from an extended key.
func derivePath(key *hdkeychain.ExtendedKey, path []uint32) (
	*hdkeychain.ExtendedKey, error) {

	var (
		currentKey = key
		err        error
	)
	for _, pathPart := range path {
		currentKey, err = currentKey.Derive(pathPart)
		if err != nil {
			return nil, err
		}
	}

	return currentKey, nil
}

// receiveKeyPermission is the macaroon permission that gives access to the
// receive secret key family.
var receiveKeyPermission = &lnrpc.MacaroonPermission{
	Entity: "signer",
	Action: "receivekey",
}

// bakeReceiveKeyMacaroon bakes a macaroon on hn with every permission of its
// RPC methods plus signer:receivekey, writes it to a file and returns the
// path of the file.
func bakeReceiveKeyMacaroon(ht *lntest.HarnessTest,
	hn *node.HarnessNode) string {

	perms, err := hn.RPC.LN.ListPermissions(
		ht.Context(), &lnrpc.ListPermissionsRequest{},
	)
	require.NoError(ht, err)

	seen := make(map[string]struct{})
	permissions := []*lnrpc.MacaroonPermission{receiveKeyPermission}
	for _, list := range perms.MethodPermissions {
		for _, perm := range list.Permissions {
			key := perm.Entity + ":" + perm.Action
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}

			permissions = append(permissions, perm)
		}
	}

	baked, err := hn.RPC.LN.BakeMacaroon(
		ht.Context(), &lnrpc.BakeMacaroonRequest{
			Permissions:              permissions,
			AllowExternalPermissions: true,
		},
	)
	require.NoError(ht, err)

	credential, err := hex.DecodeString(baked.GetMacaroon())
	require.NoError(ht, err)

	macPath := filepath.Join(ht.TempDir(), "receive-key.macaroon")
	require.NoError(ht, os.WriteFile(macPath, credential, 0600))

	return macPath
}

// receiveKeySignerClient returns a signer client of hn that uses a macaroon
// baked with signer:receivekey.
func receiveKeySignerClient(ht *lntest.HarnessTest,
	hn *node.HarnessNode) signrpc.SignerClient {

	baked, err := hn.RPC.LN.BakeMacaroon(
		ht.Context(), &lnrpc.BakeMacaroonRequest{
			Permissions: []*lnrpc.MacaroonPermission{
				{Entity: "signer", Action: "generate"},
				receiveKeyPermission,
			},
		},
	)
	require.NoError(ht, err)

	mac, err := readMacaroonFromHex(baked.GetMacaroon())
	require.NoError(ht, err)

	conn, err := hn.ConnectRPCWithMacaroon(mac)
	require.NoError(ht, err)
	ht.Cleanup(func() {
		_ = conn.Close()
	})

	return signrpc.NewSignerClient(conn)
}

// receiveRootRequest returns the DeriveSharedKey request of the first receive
// root key.
func receiveRootRequest() *signrpc.SharedKeyRequest {
	point := keychain.ReceiveSecretPoint.SerializeCompressed()

	return &signrpc.SharedKeyRequest{
		EphemeralPubkey: point,
		KeyLoc: &signrpc.KeyLocator{
			KeyFamily: int32(keychain.KeyFamilyReceiveSecret),
			KeyIndex:  int32(keychain.ReceiveRootFirstEpoch),
		},
	}
}

// requirePermissionDenied asserts that err is a PermissionDenied status that
// names the signer:receivekey permission.
func requirePermissionDenied(ht *lntest.HarnessTest, err error) {
	require.Error(ht, err)
	require.Equal(ht, codes.PermissionDenied, status.Code(err), err)
	require.ErrorContains(ht, err, "signer:receivekey")
}

// runReceiveKeyAccess checks that the receive key family is reached only with
// the signer:receivekey permission, on the signer and on the watch-only node.
// If remoteAllowed is true, the watch-only node reaches the family through its
// signer, and it gets the same shared key as the signer itself. Otherwise the
// signer refuses the family to the watch-only node.
func runReceiveKeyAccess(ht *lntest.HarnessTest, signer,
	wo *node.HarnessNode, remoteAllowed bool) {

	ctx := ht.Context()
	req := receiveRootRequest()

	// The admin macaroon of the signer does not reach the family.
	_, err := signer.RPC.Signer.DeriveSharedKey(ctx, req)
	requirePermissionDenied(ht, err)

	// A macaroon with signer:receivekey does.
	want, err := receiveKeySignerClient(ht, signer).DeriveSharedKey(
		ctx, req,
	)
	require.NoError(ht, err)
	require.Len(ht, want.SharedKey, 32)

	// The watch-only node refuses the family to its own apps without the
	// permission, before it asks its signer.
	_, err = wo.RPC.Signer.DeriveSharedKey(ctx, req)
	requirePermissionDenied(ht, err)

	// With the permission the watch-only node asks its signer.
	got, err := receiveKeySignerClient(ht, wo).DeriveSharedKey(ctx, req)
	if !remoteAllowed {
		require.ErrorContains(ht, err, "signer:receivekey")

		return
	}
	require.NoError(ht, err)
	require.Equal(ht, want.SharedKey, got.SharedKey)

	// Other families stay reachable with the admin macaroon.
	req.KeyLoc.KeyFamily = int32(keychain.KeyFamilyMultiSig)
	adminKey, err := wo.RPC.Signer.DeriveSharedKey(ctx, req)
	require.NoError(ht, err)
	require.NotEqual(ht, want.SharedKey, adminKey.SharedKey)
}

// receiveKeyTestCase returns a test case that checks the access to the receive
// key family. Where the database backend runs BOLT 12, the watch-only node
// also turns BOLT 12 offers on, so its startup derives the receive root keys
// through the signer. A watch-only node that the signer refuses the family
// still starts, with BOLT 12 receive turned off.
func receiveKeyTestCase(ht *lntest.HarnessTest, isOutbound,
	receiveKeyMacaroon bool) remoteSignerTestCase {

	// The outbound signer serves the family to the watch-only node it
	// connects to without a macaroon.
	remoteAllowed := isOutbound || receiveKeyMacaroon

	bolt12 := ht.NativeSQLEnabled()
	var watchOnlyArgs []string
	if bolt12 {
		watchOnlyArgs = []string{"--protocol.bolt12-offers"}
	}

	return remoteSignerTestCase{
		isOutbound:         isOutbound,
		receiveKeyMacaroon: receiveKeyMacaroon,
		watchOnlyArgs:      watchOnlyArgs,
		signerFn: func(tt *lntest.HarnessTest, signer,
			wo *node.HarnessNode) {

			runReceiveKeyAccess(tt, signer, wo, remoteAllowed)
			if bolt12 {
				runReceiveKeyOffer(tt, wo, remoteAllowed)
			}
		},
	}
}

// runReceiveKeyOffer checks that the watch-only node creates an offer when its
// signer serves it the receive key family, and that it refuses to create one
// with the reason when BOLT 12 receive is turned off.
func runReceiveKeyOffer(ht *lntest.HarnessTest, wo *node.HarnessNode,
	remoteAllowed bool) {

	resp, err := wo.RPC.Invoice.CreateOffer(
		ht.Context(), &invoicesrpc.CreateOfferRequest{
			Description:  "receive key",
			AmountMsat:   10_000,
			PublicNodeId: true,
		},
	)
	if remoteAllowed {
		require.NoError(ht, err)
		require.NotEmpty(ht, resp.Offer)

		return
	}

	require.Equal(ht, codes.FailedPrecondition, status.Code(err), err)
	require.ErrorContains(ht, err, "BOLT 12 receive is turned off")
	require.ErrorContains(ht, err, "signer:receivekey")
}

// testRemoteSignerReceiveKey tests that an inbound watch-only node whose
// signer macaroon carries signer:receivekey reaches the receive key family of
// its signer, while the apps of both nodes need the permission.
func testRemoteSignerReceiveKey(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, receiveKeyTestCase(ht, false, true))
}

// testRemoteSignerReceiveKeyOutbound tests that an outbound signer serves the
// receive key family to its watch-only node, while the apps of both nodes
// need the permission.
func testRemoteSignerReceiveKeyOutbound(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, receiveKeyTestCase(ht, true, false))
}

// testRemoteSignerReceiveKeyAdminMacaroon tests that the signer refuses the
// receive key family to an inbound watch-only node that uses the admin
// macaroon of the signer, and that such a node still starts with BOLT 12
// offers on, with BOLT 12 receive turned off.
func testRemoteSignerReceiveKeyAdminMacaroon(ht *lntest.HarnessTest) {
	executeRemoteSignerTestCase(ht, receiveKeyTestCase(ht, false, false))
}
