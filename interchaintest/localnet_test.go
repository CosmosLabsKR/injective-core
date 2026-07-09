//go:build localnet

package interchaintest

// Standing local devnet: two EVM-enabled injective chains + a cosmos relayer
// with an open transfer channel, kept alive until Ctrl+C so you can poke it
// manually (cast / curl / injectived CLI). Reuses the exact bring-up that the
// ICS20 e2e test uses, so injective genesis / eth keys / relayer config are
// already correct.
//
// On startup it extracts and prints, for BOTH chains, every endpoint you need
// (cosmos chain-id, EVM chain-id, CometBFT RPC, gRPC, LCD, EVM JSON-RPC) and,
// for the funded account on each chain, the bech32 address, the EVM (0x)
// address and the private key (one eth_secp256k1 key encodes both). The same
// values are also written to ./localnet.env so they can be `source`d.
//
// Build-tagged `localnet` so it never runs in normal `go test ./...`.
// Run:  make localnet-ics20
//   or: cd interchaintest && go test -tags localnet -run TestLocalnet -timeout 0 -v .

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	sdkmath "cosmossdk.io/math"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/strangelove-ventures/interchaintest/v8"
	"github.com/strangelove-ventures/interchaintest/v8/chain/cosmos"
	"github.com/strangelove-ventures/interchaintest/v8/ibc"
	"github.com/strangelove-ventures/interchaintest/v8/relayer"
	"github.com/strangelove-ventures/interchaintest/v8/testreporter"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/InjectiveLabs/injective-core/interchaintest/helpers"
)

// localnetAccount holds every encoding of a single funded account.
type localnetAccount struct {
	Bech32   string
	EthAddr  string
	EthPriv  string // hex, no 0x prefix
	Mnemonic string
}

// localnetChain holds the connection info extracted for one running chain.
type localnetChain struct {
	Name     string // "A" / "B"
	ChainID  string // cosmos chain-id
	EVMChain string // EVM chain-id (eth_chainId)
	CometRPC string
	GRPC     string
	LCD      string
	EVMRPC   string
	Account  localnetAccount
}

func TestLocalnet(t *testing.T) {
	ctx := context.Background()

	// Two EVM-enabled injective chains (distinct chain ids).
	cf := interchaintest.NewBuiltinChainFactory(zaptest.NewLogger(t), []*interchaintest.ChainSpec{
		ics20ChainSpec("injtest-1"),
		ics20ChainSpec("injtest-2"),
	})
	chains, err := cf.Chains(t.Name())
	require.NoError(t, err)
	chainA := chains[0].(*cosmos.CosmosChain)
	chainB := chains[1].(*cosmos.CosmosChain)

	client, network, releaseDocker := SetupDocker(t)
	defer releaseDocker()

	r := interchaintest.NewBuiltinRelayerFactory(
		ibc.CosmosRly, zaptest.NewLogger(t),
		relayer.CustomDockerImage(IBCRelayerImage, IBCRelayerVersion, "100:1000"),
	).Build(t, client, network)

	const pathName = "ics20-evm"
	eRep := testreporter.NewNopReporter().RelayerExecReporter(t)
	ic := interchaintest.NewInterchain().
		AddChain(chainA).
		AddChain(chainB).
		AddRelayer(r, "relayer").
		AddLink(interchaintest.InterchainLink{Chain1: chainA, Chain2: chainB, Relayer: r, Path: pathName})

	require.NoError(t, ic.Build(ctx, eRep, interchaintest.InterchainBuildOptions{
		TestName:         t.Name(),
		Client:           client,
		NetworkID:        network,
		SkipPathCreation: false,
	}))
	require.NoError(t, r.StartRelayer(ctx, eRep, pathName))

	channels, err := r.GetChannels(ctx, eRep, chainA.Config().ChainID)
	require.NoError(t, err)
	require.NotEmpty(t, channels)
	srcChannel := channels[0].ChannelID
	dstChannel := channels[0].Counterparty.ChannelID

	// A funded account on each chain. Injective uses eth_secp256k1 keys (coin
	// type 60), so the same private key is both the cosmos account and the EVM
	// account; we just render it in both encodings.
	fund := sdkmath.NewInt(1_000_000_000_000_000_000)
	mnA := helpers.NewMnemonic()
	mnB := helpers.NewMnemonic()
	userA, err := interchaintest.GetAndFundTestUserWithMnemonic(ctx, "local-a", mnA, fund, chainA)
	require.NoError(t, err)
	userB, err := interchaintest.GetAndFundTestUserWithMnemonic(ctx, "local-b", mnB, fund, chainB)
	require.NoError(t, err)

	infoA := gatherChain(ctx, t, "A", chainA, userA.FormattedAddress(), mnA)
	infoB := gatherChain(ctx, t, "B", chainB, userB.FormattedAddress(), mnB)

	banner := renderBanner(infoA, infoB, srcChannel, dstChannel)
	fmt.Println(banner)
	t.Log(banner)

	if path, err := writeEnvFile(infoA, infoB, srcChannel, dstChannel); err == nil {
		fmt.Printf(" (also written to %s)\n", path)
	}

	// Block until interrupted, then tear down explicitly (t.Cleanup may not run on SIGINT).
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	<-sigCh

	fmt.Println("shutting down local devnet...")
	_ = r.StopRelayer(ctx, eRep)
	_ = ic.Close()
}

// gatherChain pulls every endpoint + the EVM chain-id for one chain and derives
// the funded account's eth address/private key from its mnemonic.
func gatherChain(ctx context.Context, t *testing.T, name string, chain *cosmos.CosmosChain, bech32, mnemonic string) localnetChain {
	t.Helper()

	evmRPC, _ := chain.GetNode().GetHostAddress(ctx, "8545/tcp")
	lcd, _ := chain.GetNode().GetHostAddress(ctx, "1317/tcp")

	ethKey, err := helpers.GenerateEthereumPrivateKey(mnemonic)
	require.NoError(t, err)

	evmChainID := "?"
	if evmRPC != "" {
		if ec, derr := ethclient.DialContext(ctx, evmRPC); derr == nil {
			if id, cerr := ec.ChainID(ctx); cerr == nil {
				evmChainID = id.String()
			}
			ec.Close()
		}
	}

	return localnetChain{
		Name:     name,
		ChainID:  chain.Config().ChainID,
		EVMChain: evmChainID,
		CometRPC: chain.GetHostRPCAddress(),
		GRPC:     chain.GetHostGRPCAddress(),
		LCD:      lcd,
		EVMRPC:   evmRPC,
		Account: localnetAccount{
			Bech32:   bech32,
			EthAddr:  crypto.PubkeyToAddress(ethKey.PublicKey).Hex(),
			EthPriv:  hex.EncodeToString(crypto.FromECDSA(ethKey)),
			Mnemonic: mnemonic,
		},
	}
}

func renderBanner(a, b localnetChain, srcChannel, dstChannel string) string {
	chainBlock := func(c localnetChain) string {
		// "emitter contract" / "emitter bech32" are placeholders: this harness does
		// not deploy a contract. Deploy your own caller of the 0x…0068 precompile,
		// then substitute its address into the <EMITTER_%s> tokens used in the
		// cheatsheet below.
		return fmt.Sprintf(` Chain %s:
   cosmos chain-id : %s
   EVM chain-id    : %s
   CometBFT RPC    : %s
   gRPC            : %s
   LCD (REST)      : %s
   EVM JSON-RPC    : %s
   account bech32  : %s
   account eth     : %s
   account privkey : 0x%s
   account mnemonic: %s
   emitter contract: <EMITTER_%s>          (deploy a precompile caller, paste its 0x address)
   emitter bech32  : <EMITTER_%s_BECH32>`,
			c.Name, c.ChainID, c.EVMChain, c.CometRPC, c.GRPC, c.LCD, c.EVMRPC,
			c.Account.Bech32, c.Account.EthAddr, c.Account.EthPriv, c.Account.Mnemonic,
			c.Name, c.Name)
	}

	banner := fmt.Sprintf(`
==================================================================
 LOCAL ICS20 DEVNET IS UP  (Ctrl+C to tear down)
==================================================================
%s

%s

 Transfer channel:  A=%s  <->  B=%s   (port "transfer")
 ICS20 precompile:  0x0000000000000000000000000000000000000068

 Example (cast) — send 1 inj from A to B over the transfer channel:
   cast send 0x0000000000000000000000000000000000000068 \
     "transfer(string,string,string,uint256,string,(uint64,uint64),uint64,string)" \
     "transfer" "%s" "inj" 1000000 "%s" "(0,0)" $(($(date +%%s%%N)+600000000000)) "" \
     --rpc-url %s --private-key 0x%s
==================================================================`,
		chainBlock(a), chainBlock(b),
		srcChannel, dstChannel,
		srcChannel, b.Account.Bech32, a.EVMRPC, a.Account.EthPriv,
	)

	return banner + "\n" + renderCheatsheet(a, b, srcChannel, dstChannel)
}

// renderCheatsheet returns a copy-paste command cheatsheet. Every command targets
// its own chain's endpoints: injectived commands use that chain's CometBFT RPC and
// cosmos chain-id, cast commands use that chain's EVM JSON-RPC and account key.
// <EMITTER_A>/<EMITTER_B> (eth) and <EMITTER_*_BECH32>, plus <VOUCHER_HASH> and
// <FINAL_RECEIVER>, are placeholders to fill in after you deploy/transfer.
//
// Built with strings.ReplaceAll (not fmt) so the literal $(date +%s%N) in the cast
// timeout argument is preserved verbatim.
func renderCheatsheet(a, b localnetChain, srcChannel, dstChannel string) string {
	tmpl := `
 ──────────────────────────────────────────────────────────────
 MANUAL CHEATSHEET  (emitter / voucher values are placeholders)
 ──────────────────────────────────────────────────────────────

 # balances — Chain A (--node = chain A CometBFT RPC)
   injectived q bank balances {{A_BECH32}} --node {{A_COMET}}
   injectived q bank balances <EMITTER_A_BECH32> --node {{A_COMET}}

 # balances — Chain B (--node = chain B CometBFT RPC)
   injectived q bank balances {{B_BECH32}} --node {{B_COMET}}
   injectived q bank balances <EMITTER_B_BECH32> --node {{B_COMET}}

 # bank send on Chain A (native inj → emitter)
   injectived tx bank send \
     {{A_BECH32}} <EMITTER_A_BECH32> 1000000inj \
     --keyring-backend test --chain-id {{A_CHAIN_ID}} --node {{A_COMET}} \
     --gas auto --gas-adjustment 1.5 --gas-prices 160000000inj --yes

 # bank send on Chain B (ibc voucher → emitter)
   injectived tx bank send \
     {{B_BECH32}} <EMITTER_B_BECH32> 1000000ibc/<VOUCHER_HASH> \
     --keyring-backend test --chain-id {{B_CHAIN_ID}} --node {{B_COMET}} \
     --gas auto --gas-adjustment 1.5 --gas-prices 160000000inj --yes

 # Chain A → B : emitter.requestIBCTransfer via cast (--rpc-url = chain A EVM RPC)
   cast send <EMITTER_A> \
     "requestIBCTransfer(string,string,string,uint256,string,string,uint64,uint64,uint64)" \
     "transfer" "{{A_CHANNEL}}" "inj" 1000000 \
     "{{B_BECH32}}" \
     "" "0" "0" $(($(date +%s%N)+600000000000)) \
     --rpc-url {{A_EVM}} --private-key {{A_PRIV}} --legacy --gas-price 160000000

 # Chain A → B with PFM (packet-forward-middleware memo)
   cast send <EMITTER_A> \
     "requestIBCTransfer(string,string,string,uint256,string,string,uint64,uint64,uint64)" \
     "transfer" "{{A_CHANNEL}}" "inj" 1000000 \
     "pfm" \
     "{\"forward\":{\"receiver\":\"<FINAL_RECEIVER>\",\"port\":\"transfer\",\"channel\":\"channel-0\",\"timeout\":\"10m\",\"retries\":3}}" \
     "0" "0" $(($(date +%s%N)+600000000000)) \
     --rpc-url {{A_EVM}} --private-key {{A_PRIV}} --legacy --gas-price 160000000

 # Chain B → A : send the ibc voucher back (--rpc-url = chain B EVM RPC)
   cast send <EMITTER_B> \
     "requestIBCTransfer(string,string,string,uint256,string,string,uint64,uint64,uint64)" \
     "transfer" "{{B_CHANNEL}}" "ibc/<VOUCHER_HASH>" 1000000 \
     "{{A_BECH32}}" \
     "" "0" "0" $(($(date +%s%N)+600000000000)) \
     --rpc-url {{B_EVM}} --private-key {{B_PRIV}} --legacy --gas-price 160000000
==================================================================`

	repl := strings.NewReplacer(
		"{{A_CHAIN_ID}}", a.ChainID,
		"{{B_CHAIN_ID}}", b.ChainID,
		"{{A_COMET}}", a.CometRPC,
		"{{B_COMET}}", b.CometRPC,
		"{{A_EVM}}", a.EVMRPC,
		"{{B_EVM}}", b.EVMRPC,
		"{{A_BECH32}}", a.Account.Bech32,
		"{{B_BECH32}}", b.Account.Bech32,
		"{{A_PRIV}}", "0x"+a.Account.EthPriv,
		"{{B_PRIV}}", "0x"+b.Account.EthPriv,
		"{{A_CHANNEL}}", srcChannel,
		"{{B_CHANNEL}}", dstChannel,
	)
	return repl.Replace(tmpl)
}

// writeEnvFile dumps the same info as KEY=VALUE lines so a shell can `source` it.
func writeEnvFile(a, b localnetChain, srcChannel, dstChannel string) (string, error) {
	var sb strings.Builder
	chainEnv := func(prefix string, c localnetChain) {
		fmt.Fprintf(&sb, "%s_CHAIN_ID=%s\n", prefix, c.ChainID)
		fmt.Fprintf(&sb, "%s_EVM_CHAIN_ID=%s\n", prefix, c.EVMChain)
		fmt.Fprintf(&sb, "%s_COMETBFT_RPC=%s\n", prefix, c.CometRPC)
		fmt.Fprintf(&sb, "%s_GRPC=%s\n", prefix, c.GRPC)
		fmt.Fprintf(&sb, "%s_LCD=%s\n", prefix, c.LCD)
		fmt.Fprintf(&sb, "%s_EVM_RPC=%s\n", prefix, c.EVMRPC)
		fmt.Fprintf(&sb, "%s_ACCOUNT_BECH32=%s\n", prefix, c.Account.Bech32)
		fmt.Fprintf(&sb, "%s_ACCOUNT_ETH=%s\n", prefix, c.Account.EthAddr)
		fmt.Fprintf(&sb, "%s_ACCOUNT_PRIVKEY=0x%s\n", prefix, c.Account.EthPriv)
		fmt.Fprintf(&sb, "%s_ACCOUNT_MNEMONIC=%q\n", prefix, c.Account.Mnemonic)
	}
	sb.WriteString("# Local ICS20 devnet endpoints + accounts. `source localnet.env`\n")
	chainEnv("CHAIN_A", a)
	chainEnv("CHAIN_B", b)
	fmt.Fprintf(&sb, "TRANSFER_CHANNEL_A=%s\n", srcChannel)
	fmt.Fprintf(&sb, "TRANSFER_CHANNEL_B=%s\n", dstChannel)
	fmt.Fprintf(&sb, "ICS20_PRECOMPILE=0x0000000000000000000000000000000000000068\n")

	path, err := filepath.Abs("localnet.env")
	if err != nil {
		path = "localnet.env"
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0o644); err != nil {
		return "", err
	}
	return path, nil
}
