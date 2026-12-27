package main

import (
	"image"
	"math/big"

	"charm-wallet-tui/config"
	"charm-wallet-tui/helpers"
	"charm-wallet-tui/indexer"
	"charm-wallet-tui/rpc"
	"charm-wallet-tui/store"
	"charm-wallet-tui/webcam/capture"

	"github.com/ethereum/go-ethereum/common"
)

// -------------------- TEA MESSAGES --------------------
// All custom message types for The Elm Architecture

// clipboardCopiedMsg indicates clipboard copy completed
type clipboardCopiedMsg struct{}

// txJsonCopiedMsg indicates transaction JSON was copied to clipboard
type txJsonCopiedMsg struct{}

// poolIDCopiedMsg indicates the pool ID was copied to clipboard from the Pool Info popup
type poolIDCopiedMsg struct{}

// erc20TokenIndexedMsg signals that one or more ERC-20 token lookups completed
type erc20TokenIndexedMsg struct{}

// ensLookupResultMsg contains result of reverse ENS lookup (address -> name)
type ensLookupResultMsg struct {
	address   string
	ensName   string
	err       error
	debugInfo string
}

// ensForwardResolveMsg contains result of forward ENS resolution (name -> address)
type ensForwardResolveMsg struct {
	ensName   string // The .eth name that was resolved
	address   string // The resolved Ethereum address
	err       error
	debugInfo string
}

// uniswapQuoteMsg contains result of Uniswap price quote fetch
type uniswapQuoteMsg struct {
	quote *helpers.SwapQuote
	err   error
}

// pairLookupResultMsg carries the result of an on-chain Uniswap V2/V3
// factory lookup for a token pair (see resolvePairOnChain in model_uniswap.go).
type pairLookupResultMsg struct {
	cacheKey       string
	fromIdx, toIdx int  // token indices active when the lookup was dispatched
	reverse        bool // which quote direction triggered this lookup
	resolution     pairResolution
	ok             bool
}

// logInitMsg signals that log viewport should be initialized
type logInitMsg struct{}

// rpcConnectedMsg contains result of RPC connection attempt
// anvilDelegationClearedMsg reports clearing an EIP-7702 delegation from the
// active wallet on a local anvil node (cleared=false: nothing to do).
type anvilDelegationClearedMsg struct {
	addr     common.Address
	delegate common.Address
	cleared  bool
	err      error
}

type rpcConnectedMsg struct {
	client *rpc.Client
	err    error
}

// detailsLoadedMsg contains wallet balance details after loading
type detailsLoadedMsg struct {
	d   rpc.WalletDetails
	err error
}

// activityLoadedMsg carries saved activity after checking it against the node.
type activityLoadedMsg struct {
	wallet    string // active wallet and scope the rows were loaded for
	all       bool
	rows      []store.Activity
	result    store.ReconcileResult
	checkErr  error // the node couldn't confirm every row; rows are still valid
	err       error
}

// packageTransactionMsg contains packaged transaction ready for QR display
type packageTransactionMsg struct {
	txDisplay   string
	txJSON      string
	qrData      string
	format      string
	approvals   []approvalTx // approve txs to sign and confirm first, in nonce order
	actionLabel string       // step label for the main tx ("Swap" when empty)
	err         error
}

// approvalTx is one packaged ERC20 approve step ahead of the main tx.
type approvalTx struct {
	label  string
	qrData string
	json   string
}

// v4PrepMsg is the result of checking what a V4 swap/mint needs before it can
// be packaged: on-chain ERC20→Permit2 approvals, and/or a Permit2 signature.
type v4PrepMsg struct {
	action         v4Action
	erc20Approvals []v4Spend
	permit         *helpers.Permit2Request // nil when Permit2 allowances already cover the spend
	permitJSON     string
	err            error
}

// sendMaxPreviewMsg contains the estimated max-send amount for the send popup
type sendMaxPreviewMsg struct {
	mx  rpc.MaxETHSend
	to  string
	err error
}

// sendFormRefreshMsg is a no-op message used to make huh rebuild the send
// form's cached view after a field value is set programmatically.
type sendFormRefreshMsg struct{}

// sendMaxQuote is a Max-button quote plus the amount string it filled in and
// the recipient it was computed for.
type sendMaxQuote struct {
	rpc.MaxETHSend
	amount string
	to     string
}

// terraNullClaimsCountMsg contains the result of a number_of_claims() call
// poolPartyStateMsg carries the Pool Party vault state for the loaded owner.
type poolPartyStateMsg struct {
	owner string
	state helpers.PoolPartyState
	err   error
}

type terraNullClaimsCountMsg struct {
	count *big.Int
	err   error
}

// terraNullClaimQueryMsg contains the result of a claims(uint256) call
type terraNullClaimQueryMsg struct {
	result *helpers.TerraClaimResult
	err    error
}

// poolEventLineMsg carries a single formatted pool event line for the log panel
type poolEventLineMsg struct {
	line string
}

// poolEventMonitorStoppedMsg signals that the pool event monitor has stopped
type poolEventMonitorStoppedMsg struct{}

// poolMonitorEventMsg carries a structured V4PoolEvent from the live monitor for SQLite indexing
type poolMonitorEventMsg struct {
	event indexer.V4PoolEvent
}

// poolInfoResultMsg carries the result of a FetchPoolInfo call
type poolInfoResultMsg struct {
	poolID string
	info   *helpers.PoolInfo
	err    error
}

// poolDetailsMsg carries the result of a FetchPoolDetails call for an expanded pool card
type poolDetailsMsg struct {
	poolID string
	data   *helpers.PoolDetails
	err    error
}

// poolDetailState is the cached live-state read for one pool, shared by every view
// that can expand a pool card.
type poolDetailState struct {
	loading bool
	data    *helpers.PoolDetails
	err     string
}

// poolKeyResultMsg carries the result of a FetchPoolKey call
type poolKeyResultMsg struct {
	poolID string
	key    *helpers.PoolKeyInfo
	err    error
}

// indexedEventMsg carries a single ERC-20 Transfer event from the address indexer
type indexedEventMsg struct {
	event indexer.IndexedEvent
}

// indexerStoppedMsg signals that the address indexer has stopped
type indexerStoppedMsg struct{}

// v4PoolEventMsg carries a single Uniswap V4 PoolManager event from the indexer
type v4PoolEventMsg struct {
	event indexer.V4PoolEvent
}

// v4PoolIndexerStoppedMsg signals that the V4 pool events channel has closed
type v4PoolIndexerStoppedMsg struct{}

// indexerProgressMsg carries a backward-scan progress block number
type indexerProgressMsg struct {
	block uint64
}

// recentEventsMsg carries historical events loaded from the local SQLite store
type recentEventsMsg struct {
	events []indexer.IndexedEvent
	count  int64 // total rows in DB at time of query
	err    error
}

// v4BlockScanLineMsg carries a single formatted line from V4BlockScanner.
type v4BlockScanLineMsg struct {
	line string
}

// v4BlockScanDoneMsg signals that the V4BlockScanner has finished.
type v4BlockScanDoneMsg struct{}

// liquidityPositionsMsg carries the result of a V4 liquidity position lookup
type liquidityPositionsMsg struct {
	positions   []helpers.LiquidityPosition
	nftCount    uint64    // total NFTs reported by balanceOf before filtering
	diagnostics []string  // per-step diagnostic lines for the logger
	cacheKey    string    // v4PositionCache key the lookup ran for ("" = uncached)
	cache       config.V4PositionCache
	err         error
}

// poolPageMsg carries one page of indexed V4 pools for a lazily-paged pool view.
// It is applied only if seq still matches the view's pager (stale results are dropped).
type poolPageMsg struct {
	view   poolViewKind
	seq    int
	offset int
	rows   []store.PoolRow
	total  int
	err    error
}

// poolEventSavedMsg reports that a pool monitor event was written to the event store.
type poolEventSavedMsg struct {
	event indexer.V4PoolEvent
	err   error
}

// webcamReadyMsg signals that the camera opened and streaming began
type webcamReadyMsg struct {
	cam *capture.Camera
	ch  <-chan image.Image
}

// webcamFrameMsg carries a decoded camera frame and any QR text found in it
type webcamFrameMsg struct {
	img    image.Image
	qrText string
}

// webcamErrMsg signals a camera or stream error
type webcamErrMsg struct{ err error }

// txQRAnimTickMsg advances the animated QR display to the next frame.
type txQRAnimTickMsg struct{}

// signedTxBroadcastMsg carries the result of relaying a pasted signed
// transaction to the RPC endpoint via eth_sendRawTransaction.
type signedTxBroadcastMsg struct {
	saveErr error // broadcast succeeded but its activity row was not saved
	txHash string
	err    error
}

// signedTxPollResultMsg carries the result of checking whether a broadcast
// transaction has been mined yet. found=false with err=nil means "not yet
// mined" — the expected state while polling.
type signedTxPollResultMsg struct {
	info  *rpc.TxOnChainInfo
	found bool
	err   error
}

// signedTxCountdownTickMsg fires once a second to drive the "next check in
// Ns" countdown while polling for on-chain confirmation.
type signedTxCountdownTickMsg struct{}

// tokenMetadataMsg carries the result of an ERC-20 name()/symbol()/decimals()/
// totalSupply() lookup triggered by the Watched Tokens add/edit form.
type tokenMetadataMsg struct {
	address     common.Address
	symbol      string
	name        string
	decimals    uint8
	totalSupply *big.Int
	err         error
}

// oscillatorBackscanLineMsg carries a single progress/error line from the
// McClellan Oscillator's basket backscan (store.IndexOscillatorBackfill).
type oscillatorBackscanLineMsg struct {
	line string
}

// oscillatorBackscanDoneMsg signals that the backscan channel closed.
type oscillatorBackscanDoneMsg struct{}

// oscillatorSeriesMsg carries a freshly recomputed McClellan Oscillator
// series (one value per day after the earliest day with data).
type oscillatorSeriesMsg struct {
	days      []string
	values    []float64
	ethChange []float64 // WETH's day-over-day close delta, day-aligned to days; nil if WETH isn't in the basket
	err       error
}

// createPoolCheckMsg carries the V4 pool-existence check for the Create Pool
// screen, plus a suggested starting price when the pool doesn't exist yet.
type createPoolCheckMsg struct {
	key       helpers.V4PoolKey
	state     helpers.V4PoolState
	refPrice  float64
	refSource string
	err       error
}

// createPoolBalancesMsg carries the owner's balances of the Create Pool pair.
type createPoolBalancesMsg struct {
	owner          string
	token0, token1 common.Address
	bal0, bal1     *big.Int
	err            error
}
