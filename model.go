package main

import (
	"context"
	"image"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"

	"image/color"

	"charm-wallet-tui/anim"
	"charm-wallet-tui/config"
	"charm-wallet-tui/helpers"
	"charm-wallet-tui/indexer"
	"charm-wallet-tui/rpc"
	"charm-wallet-tui/store"
	"charm-wallet-tui/styles"
	"charm-wallet-tui/views/scrollbar"
	"charm-wallet-tui/views/uniswap"
	"charm-wallet-tui/webcam/capture"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/log"
	"github.com/ethereum/go-ethereum/common"
)

// -------------------- MODEL --------------------

// focusedPanelKind identifies which scrollable panel (if any) currently has keyboard/wheel focus.
type focusedPanelKind uint8

const (
	focusedPanelV4Events focusedPanelKind = iota
	focusedPanelLog
)

// dialogKind identifies which overlay dialog (if any) is currently visible.
// Only one dialog can be shown at a time.
type dialogKind uint8

const (
	dialogNone          dialogKind = iota
	dialogDeleteWallet             // wallet delete confirmation
	dialogDeleteRPC                // RPC endpoint delete confirmation
	dialogTxResult                 // transaction result / QR panel
	dialogPoolInfo                 // Uniswap pool info popup
	dialogAccountList              // account selector popup
	dialogTerraClaim               // Terra Nullius claim form
	dialogPoolPartyAmount          // Pool Party deposit/withdraw amount form
	dialogScanTx                   // webcam scan for signed transaction
	dialogPasteSignedTx            // paste + broadcast a signed transaction
	dialogEditWallet               // edit address + nickname for an existing wallet
	dialogAddWallet                // add a new wallet (same popup as edit)
	dialogSendTx                   // send transaction form
	dialogDeleteToken              // watched token delete confirmation
	dialogPermit2Sign              // paste a cast-signed Permit2 signature for a V4 swap/mint
)

// txStep is one transaction in a multi-step tx result: an ERC20 approval or
// the main action, signed and confirmed in order (consecutive nonces).
type txStep struct {
	label    string
	json     string
	qrData   string
	frames   []string
	isAction bool
}

// pasteTxPhaseKind identifies which step of the paste-signed-transaction
// flow is currently shown inside dialogPasteSignedTx.
type pasteTxPhaseKind uint8

const (
	pasteTxPhaseForm    pasteTxPhaseKind = iota // pasting + previewing the signed tx
	pasteTxPhaseSending                         // broadcasting via eth_sendRawTransaction
	pasteTxPhasePolling                         // waiting for the tx to be mined
	pasteTxPhaseResult                          // on-chain data found, awaiting dismissal
)

// model represents the application state following The Elm Architecture
type model struct {
	w, h     int
	contentW int // helpers.Max(0, w-2) — pre-computed each WindowSizeMsg

	activePage config.Page

	// main list
	accounts       []config.WalletEntry
	selectedWallet int

	// add-wallet input
	input           textinput.Model // address input
	nicknameInput   textinput.Model // nickname input
	focusedInput    int             // 0 = address, 1 = nickname
	addError        string          // error message when adding wallet (e.g., duplicate)
	addErrTime      time.Time       // time when error was shown
	ensLookupActive bool            // true if ENS lookup is in progress
	ensLookupAddr   string          // address being looked up

	// details state
	spin          *anim.Anim
	loading       bool
	details       rpc.WalletDetails
	detailsCache  map[string]rpc.WalletDetails // cache wallet details by address
	rpcURL        string
	ethClient     *rpc.Client
	rpcConnected  bool // true if RPC is successfully connected
	rpcConnecting bool // true if connection attempt is in progress

	// token watchlist (persisted to config)
	tokenWatch []rpc.WatchedToken

	// Watched Tokens page state
	selectedTokenIdx             int
	tokenFormMode                string // "list", "add", "edit"
	tokenForm                    *huh.Form
	tokenFormFields              []huh.Field
	tokenFormButtonFocused       bool
	tokenFormError               string
	tokenFormErrTime             time.Time
	tokenLookupActive            bool
	editingTokenIdx              int
	deleteTokenDialogIdx         int
	deleteTokenDialogName        string
	deleteTokenDialogYesSelected bool
	tokenListViewport            viewport.Model
	tokenListScroll              scrollbar.State

	// clipboard feedback
	copiedMsg     string
	copiedMsgTime time.Time
	addressLineY  int // Y position of the address line in details view

	// transaction result panel copy feedback
	txCopiedMsg     string
	txCopiedMsgTime time.Time

	// settings state
	settingsMode   string // "list", "add", "edit"
	rpcURLs        []config.RPCUrl
	selectedRPCIdx int
	form           *huh.Form
	formFields     []huh.Field // for click-to-focus stepping, see focusHuhField
	formButtonFocused bool // true once Tab has moved focus past the last RPC form field onto Save
	configPath     string

	// dApp browser state
	dapps           []config.DApp
	selectedDappIdx int

	// home form
	homeForm *huh.Form

	// currently highlighted address in wallet list
	highlightedAddress string
	// active address (the one marked with ★)
	activeAddress string

	// clickable areas for mouse support
	clickableAreas []config.ClickableArea

	// generic clickable/focusable region registry, rebuilt every View() call
	uiRegions       []uiRegion
	hoveredRegionID string
	focusedRegionID string

	// tracks which mouse mode is currently requested from the terminal, so
	// Update() only sends a mode-switch command on an actual transition
	mouseAllMotionActive bool

	// logger panel
	logEnabled  bool
	// approvalUnlimited sizes ERC20 approvals at MaxUint256 instead of the
	// exact amount (toggled with "a" on the Uniswap page, persisted in config).
	approvalUnlimited bool
	// lastSwapFrom/lastSwapTo persist the last selected swap pair by address.
	lastSwapFrom, lastSwapTo string
	// v4PositionCache persists found V4 position token IDs per "<chainId>:<owner>".
	v4PositionCache map[string]config.V4PositionCache
	logger      *log.Logger
	logBuffer   *strings.Builder
	logViewport viewport.Model
	logReady    bool
	logSpinner  *anim.Anim

	// split view flag for wallets page
	detailsInWallets bool // when true, show details panel alongside wallet list

	// active overlay dialog (only one at a time)
	activeDialog dialogKind

	// edit wallet dialog state
	editingIdx int // index in m.accounts of the wallet being edited

	// delete confirmation dialog state
	deleteDialogAddr        string
	deleteDialogIdx         int
	deleteDialogYesSelected bool // true = Yes button, false = No button
	deleteRPCDialogName     string
	deleteRPCDialogIdx      int
	deleteRPCDialogYesSelected bool

	// send button state
	sendButtonFocused  bool
	sendForm           *huh.Form
	sendFormFields     []huh.Field // for click-to-focus stepping, see focusHuhField

	// send tx popup state
	sendFormError         string
	sendFormErrTime       time.Time
	sendFormButtonFocused bool // true once Tab has moved focus past the last field onto Submit
	sendFormMaxFocused    bool // true while Tab focus is on the Max button (between the amount field and Submit)
	sendMaxPreview        string
	sendMax               *sendMaxQuote // last Max quote; used while the amount field still holds its value

	// transaction result panel state
	txResultPackaging  bool
	txResultHex        string
	txResultRLP        string // active step's unsigned RLP hex, shown beside the JSON (📋 copies it)
	txResultCast       string // active step's `cast mktx` command, shown beside the RLP (📋 copies it)
	txTableLine        int    // first line (top border) of the JSON/RLP/cast table within txQRViewport content; -1 when absent
	txTableHeight      int    // table height in lines, borders included
	txTableColX        [4]int // display columns of the table's left, two inner and right borders
	txResultEIP681     string
	txResultFormat     string
	txResultError      string
	txQRViewport       viewport.Model
	txQRFrames         []string // pre-rendered QR ASCII art for the active step
	txQRFrameIdx       int      // index of the currently visible frame
	txSteps            []txStep // approvals then the main tx; nil for a single-step tx
	txStepIdx          int      // active step in txSteps
	txSwapSummary      string   // human-readable summary of the main tx

	// Permit2 signature dialog (dialogPermit2Sign)
	permitPrep *v4PrepMsg // the V4 action awaiting its signature
	permitForm *huh.Form
	permitErr  string
	permitFile string // temp file holding the typed data for cast --from-file

	// Uniswap swap state
	uniswapFromTokenIdx    int    // index in available tokens
	uniswapToTokenIdx      int    // index in available tokens
	uniswapFromAmount      string // user input amount
	uniswapToAmount        string // estimated output amount
	uniswapFocusedField    int    // 0=from, 1=to, 2=swap button
	uniswapShowingSelector bool   // true when showing token selector popup
	uniswapSelectorFor     int    // 0=from, 1=to
	uniswapSelectorIdx     int    // selected index in token selector
	uniswapEstimating      bool   // true when estimating swap output
	uniswapQuote           *helpers.SwapQuote // current swap quote
	uniswapQuoteError      string             // error from quote fetch
	uniswapPriceImpactWarn string             // warning message for high price impact
	uniswapHookWarn        string             // warning shown when the resolved V4 pool has a non-zero hook address
	uniswapEditingFrom     bool               // true if user has been editing From field
	uniswapEditingTo       bool               // true if user has been editing To field
	// Track last quote parameters to avoid unnecessary fetches
	lastQuoteFromAmount   string              // last amount used for forward quote
	lastQuoteToAmount     string              // last amount used for reverse quote
	lastQuoteFromTokenIdx int                 // last from token index used for quote
	lastQuoteToTokenIdx   int                 // last to token index used for quote
	uniswapLastVersion    helpers.PoolVersion // which Uniswap version the last resolved pair used
	uniswapLastFee        uint32              // valid when uniswapLastVersion == PoolVersionV3
	uniswapLastV4Key      helpers.V4PoolKey   // valid when uniswapLastVersion == PoolVersionV4
	uniswapLastV4PoolID   common.Hash         // valid when uniswapLastVersion == PoolVersionV4
	uniswapPoolPref       poolPref            // Uniswap version the Swap screen routes through (v key, V4 at start); session-only

	// On-chain pair/pool resolution (replaces the old hardcoded pair table)
	pairCache            map[string]pairCacheEntry
	uniswapResolvingPair bool // true while an on-chain factory lookup is in flight

	// Liquidity positions view (within Uniswap page)
	uniswapShowingLiquidity bool
	liquidityPositions      []helpers.LiquidityPosition
	liquidityLoading        bool
	liquidityFocusedIdx     int
	liquidityErr            string

	// Terra Nullius dapp state
	terraNullFocusedField   int                    // 1=Claims, 2=Claim
	terraNullClaimsCount    string                 // display value from number_of_claims()
	terraNullClaimsLoading  bool
	terraNullClaimInput     string                 // typed index for claims() query
	terraNullClaimResult    *helpers.TerraClaimResult
	terraNullClaimQuerying  bool
	terraNullLastQueriedIdx string // index used for the current/last result
	terraNullClaimResultErr string
	// Terra Nullius claim popup state
	terraNullMsgInput      textinput.Model
	terraNullFormFocused   int    // 0=message input, 1=submit button
	terraNullMsgError      string

	// Pool Party dapp state
	poolPartyState        helpers.PoolPartyState
	poolPartyOwner        string // address the loaded state belongs to
	poolPartyVault        common.Address // last vault found; kept across page visits
	poolPartyLoading      bool
	poolPartyErr          string
	poolPartyFocused      int    // 0=Deposit, 1=Withdraw
	poolPartyWithdraw     bool   // popup mode: false=deposit, true=withdraw
	poolPartyAmountInput  textinput.Model
	poolPartyFormFocused  int    // 0=amount input, 1=Max (withdraw only), 2=submit
	poolPartyAmountErr    string

	// McClellan Oscillator page state
	oscillatorBackfillActive bool
	oscillatorLines          <-chan string
	oscillatorCancel         context.CancelFunc
	oscillatorDays           []string
	oscillatorSeries         []float64
	oscillatorEthChange      []float64
	oscillatorSeriesErr      string

	// Pool Event Monitor state
	poolEventMonitorActive bool
	poolEventMonitor       *helpers.PoolEventMonitor

	// V4 Block Scanner state (one-shot historical scan)
	v4BlockScanActive  bool
	v4BlockScanner     *helpers.V4BlockScanner

	// Address indexer state (toggleable via "i")
	txIndexerActive bool
	txIndexer       *indexer.Indexer

	// Persistent event store (SQLite)
	eventStore    *store.Store
	eventStoreErr string // set if store failed to open
	txIndexerNet        rpc.Network // network the address indexer was started on
	poolEventMonitorNet rpc.Network // network the pool event monitor was started on

	// Activity page
	activityRows     []store.Activity
	activityLoading  bool
	activityErr      string
	activityCheckFailed bool // the node didn't answer for every row
	activityAll      bool // all wallets instead of the active one
	activityOffset   int  // first visible row
	activityReturnTo config.Page

	// V4 Events panel (shown when pool event monitor is active)
	v4Pager          poolPager // lazily-paged pool rows for the V4 events panel
	v4EventsViewport viewport.Model
	focusedPanel     focusedPanelKind // which panel (V4 events or log) has scroll focus
	v4Scroll         scrollbar.State  // scrollbar state for the V4 events panel
	v4EventsContent    string            // last content set on v4EventsViewport (for click hit-testing)
	v4EventsSpans      []uniswap.CardSpan // card positions within v4EventsContent

	// Pool List view (Uniswap sub-view, toggled with "o")
	uniswapShowingPoolList bool
	poolListSearch         textinput.Model
	poolListViewport       viewport.Model
	poolListScroll         scrollbar.State
	poolListContent        string
	poolListSpans          []uniswap.CardSpan
	poolListPager          poolPager // lazily-paged, search-filtered pool rows

	// Create Pool / Add Position view (Uniswap sub-view, toggled with "c")
	uniswapShowingCreatePool bool
	createPool               createPoolState

	// Live pool-state reads for expanded cards, shared by the Pool List and V4 events views.
	poolDetails map[string]*poolDetailState

	// Pool Info popup state
	poolInfoLoading    bool
	poolInfoID         string
	poolInfoData       *helpers.PoolInfo
	poolInfoErr        string
	poolInfoKeyLoading bool
	poolInfoKeyErr     string
	poolInfoCopied   bool // true briefly after a successful copy

	logScroll   scrollbar.State // scrollbar state for the log panel
	txQRScroll  scrollbar.State // scrollbar state for the txQR result dialog

	// Double-click detection for header address
	lastClickTime time.Time
	lastClickX    int
	lastClickY    int

	// Account list popup state
	accountListSelectedIdx int
	headerAddrX            int // X position of active address in header
	headerAddrY            int // Y position of active address in header
	headerAddrWidth        int // Width of active address display in header

	// Webcam scan state (used by dialogScanTx)
	webcamActive    bool
	webcamCam       *capture.Camera
	webcamFrameCh   <-chan image.Image
	webcamRendered  string
	webcamScanLog   []string
	webcamErrStr    string
	webcamLogVP     viewport.Model
	webcamLogScroll scrollbar.State
	urReassembler   *rpc.URReassembler // in-progress multi-part UR scan, if any
	scanTxPasteFocused bool // keyboard focus on the "Paste a signed transaction" button

	// Paste-signed-transaction dialog state (used by dialogPasteSignedTx)
	pasteTxForm          *huh.Form
	pasteTxFormField      huh.Field // the form's single field, for direct Focus()/Blur() — see pasteTxButtonFocused
	pasteTxButtonFocused bool       // true once Tab has moved focus past the field onto Submit
	pasteTxPhase     pasteTxPhaseKind
	pasteTxHash      string
	pasteTxSendErr   string
	pasteTxCountdown int
	pasteTxPollErr   string
	pasteTxOnChainInfo *rpc.TxOnChainInfo
	pasteTxChainID   *big.Int // captured at submit time, picks the Etherscan subdomain
	pasteTxStepIdx   int      // index into txSteps the pasted tx matches (nonce + to), or -1
	txStepNote       string   // "Step 1 confirmed — …" banner shown when returning to the next step

	// Tx hash hit-test (clickable in the polling phase — opens Etherscan)
	pasteTxHashLineY  int
	pasteTxHashLineX1 int
	pasteTxHashLineX2 int
}

// -------------------- INIT --------------------

// newModel creates and initializes a new model with configuration from disk
func newModel() model {
	// config path
	homeDir, _ := os.UserHomeDir()
	configPath := filepath.Join(homeDir, ".charm-wallet-config.json")

	// event store
	dbPath := filepath.Join(homeDir, ".charm-wallet-events.db")
	eventStore, storeErr := store.Open(dbPath)
	var eventStoreErrMsg string
	if storeErr != nil {
		eventStoreErrMsg = storeErr.Error()
	}

	// load config
	cfg := config.Load(configPath)

	// Load wallet entries from config
	accounts := cfg.Wallets
	if accounts == nil {
		accounts = []config.WalletEntry{}
	}

	// Find active wallet or default to first
	selectedIdx := 0
	activeAddr := ""
	for i, w := range accounts {
		if w.Active {
			selectedIdx = i
			activeAddr = w.Address
			break
		}
	}

	// input for address
	in := textinput.New()
	in.Placeholder = "Paste Public Address 0x…"
	in.Prompt = "Address: "
	in.PromptStyle = lipgloss.NewStyle().Foreground(styles.CAccent)
	in.TextStyle = lipgloss.NewStyle().Foreground(styles.CText)
	in.Cursor.Style = lipgloss.NewStyle().Foreground(styles.CAccent2)
	in.CharLimit = 42
	in.Width = 48

	poolSearch := textinput.New()
	poolSearch.Placeholder = "ticker, e.g. USDC or WETH/USDC"
	poolSearch.Prompt = "Search: "
	poolSearch.PromptStyle = lipgloss.NewStyle().Foreground(styles.CAccent)
	poolSearch.TextStyle = lipgloss.NewStyle().Foreground(styles.CText)
	poolSearch.Cursor.Style = lipgloss.NewStyle().Foreground(styles.CAccent2)
	poolSearch.CharLimit = 40

	// input for nickname
	nicknameIn := textinput.New()
	nicknameIn.Placeholder = "Optional nickname"
	nicknameIn.Prompt = "Nickname: "
	nicknameIn.PromptStyle = lipgloss.NewStyle().Foreground(styles.CAccent)
	nicknameIn.TextStyle = lipgloss.NewStyle().Foreground(styles.CText)
	nicknameIn.Cursor.Style = lipgloss.NewStyle().Foreground(styles.CAccent2)
	nicknameIn.CharLimit = 50
	nicknameIn.Width = 48

	// spinner
	sp := anim.New(anim.Settings{
		Size:       8,
		GradColorA: color.RGBA{R: 0x87, G: 0x4B, B: 0xFD, A: 0xFF}, // CBorder #874BFD
		GradColorB: color.RGBA{R: 0x7E, G: 0xE7, B: 0x87, A: 0xFF}, // CAccent #7EE787
	})

	// rpc URL from environment
	rpcFromEnv := strings.TrimSpace(os.Getenv("ETH_RPC_URL"))

	// If no RPC in config but ENV is set, use ENV
	if len(cfg.RPCURLs) == 0 && rpcFromEnv != "" {
		cfg.RPCURLs = []config.RPCUrl{{Name: "Default", URL: rpcFromEnv, Active: true}}
	}

	// Find active RPC
	activeRPC := rpcFromEnv
	for _, r := range cfg.RPCURLs {
		if r.Active {
			activeRPC = r.URL
			break
		}
	}

	// Token watchlist: loaded from persisted config. On first run (no entries
	// saved yet) it's seeded from the starter set (WETH/USDC/USDT/DAI, tagged
	// per-chain for both mainnet and Sepolia — see buildTokenWatchlist) and
	// saved immediately. From then on it's entirely user-editable via the
	// Watched Tokens page and is not rebuilt on RPC reconnect (see
	// handleRPCConnected); m.tokenWatchForActiveChain() filters it down to
	// whichever network is currently connected.
	var watch []rpc.WatchedToken
	if len(cfg.WatchedTokens) == 0 {
		watch = buildTokenWatchlist()
		cfg.WatchedTokens = tokenWatchToConfigList(watch)
		config.Save(configPath, cfg)
	} else {
		watch = configListToTokenWatch(cfg.WatchedTokens)
	}

	// Terra Nullius message input (for claim popup)
	poolPartyInput := textinput.New()
	poolPartyInput.Placeholder = "0.0"
	poolPartyInput.Prompt = ""
	poolPartyInput.TextStyle = lipgloss.NewStyle().Foreground(styles.CText)
	poolPartyInput.Cursor.Style = lipgloss.NewStyle().Foreground(styles.CAccent2)
	poolPartyInput.CharLimit = 40
	poolPartyInput.Width = 36

	terraNullInput := textinput.New()
	terraNullInput.Placeholder = "Enter your message…"
	terraNullInput.Prompt = ""
	terraNullInput.TextStyle = lipgloss.NewStyle().Foreground(styles.CText)
	terraNullInput.Cursor.Style = lipgloss.NewStyle().Foreground(styles.CAccent2)
	terraNullInput.CharLimit = 256
	terraNullInput.Width = 44

	// Initialize log viewport
	vp := viewport.New(0, 20) // Will be resized in Update on first WindowSizeMsg
	vp.Style = lipgloss.NewStyle().
		Foreground(styles.CText).
		Background(styles.CPanel)

	// Initialize V4 events viewport
	v4vp := viewport.New(0, 20) // Will be resized on first WindowSizeMsg
	v4vp.Style = lipgloss.NewStyle().
		Foreground(styles.CText).
		Background(styles.CPanel)
	poolListVP := viewport.New(0, 20)
	poolListVP.Style = v4vp.Style

	// Initialize Watched Tokens list viewport
	tokenListVP := viewport.New(0, 20) // Will be resized on first WindowSizeMsg
	tokenListVP.Style = lipgloss.NewStyle().
		Foreground(styles.CText).
		Background(styles.CPanel)

	// Initialize QR transaction result viewport
	txqrvp := viewport.New(0, 20) // Will be resized on first WindowSizeMsg
	txqrvp.Style = lipgloss.NewStyle().
		Foreground(styles.CText).
		Background(styles.CPanel)

	// Initialize log spinner
	logSpin := anim.New(anim.Settings{
		Size:       4,
		GradColorA: color.RGBA{R: 0x79, G: 0xC0, B: 0xFF, A: 0xFF}, // CAccent2 #79C0FF
		GradColorB: color.RGBA{R: 0x7E, G: 0xE7, B: 0x87, A: 0xFF}, // CAccent #7EE787
	})

	m := model{
		mouseAllMotionActive: true, // matches the cmdEnableMouseAllMotion() issued by Init()
		activePage:           config.PageWallets,
		accounts:           accounts,
		selectedWallet:     selectedIdx,
		highlightedAddress: activeAddr,
		activeAddress:      activeAddr,

		input:              in,
		nicknameInput:      nicknameIn,
		focusedInput:       0,
		spin:               sp,
		rpcURL:             activeRPC,
		tokenWatch:         watch,
		tokenFormMode:      "list",
		settingsMode:       "list",
		rpcURLs:            cfg.RPCURLs,
		selectedRPCIdx:     0,
		configPath:         configPath,
		logEnabled:         cfg.Logger,
		approvalUnlimited:  cfg.ApprovalMode == "unlimited",
		lastSwapFrom:       cfg.LastSwapFrom,
		lastSwapTo:         cfg.LastSwapTo,
		v4PositionCache:    cfg.V4Positions,
		logViewport:        vp,
		v4EventsViewport:   v4vp,
		poolListSearch:     poolSearch,
		poolListViewport:   poolListVP,
		poolDetails:        make(map[string]*poolDetailState),
		tokenListViewport:  tokenListVP,
		txQRViewport:       txqrvp,
		logBuffer:          &strings.Builder{},
		logSpinner:         logSpin,
		detailsCache:       make(map[string]rpc.WalletDetails),
		pairCache:          make(map[string]pairCacheEntry),
		uniswapPoolPref:    poolPrefV4,
		dapps:           config.DefaultDapps(),
		selectedDappIdx: 0,
		detailsInWallets:   true, // Enable split panel view by default
		terraNullFocusedField: 1,
		terraNullClaimInput:   "0",
		terraNullMsgInput:     terraNullInput,
		poolPartyAmountInput:  poolPartyInput,
		eventStore:            eventStore,
		eventStoreErr:         eventStoreErrMsg,
	}

	return m
}

// Init implements tea.Model interface and returns initial commands
func (m model) Init() tea.Cmd {
	cmds := []tea.Cmd{m.spin.Start(), cmdEnableMouseAllMotion()}
	if m.logEnabled {
		cmds = append(cmds, initLogViewport(), m.logSpinner.Start())
	}
	// connect if rpc is set
	if m.rpcURL != "" {
		m.rpcConnecting = true
		cmds = append(cmds, connectRPC(m.rpcURL))
	}
	return tea.Batch(cmds...)
}
