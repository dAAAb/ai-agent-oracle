package main

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/rpc"
	"lobster-workflows/contracts/evm/src/generated/balance_reader"
	"lobster-workflows/contracts/evm/src/generated/ierc20"
	"lobster-workflows/contracts/evm/src/generated/message_emitter"
	"lobster-workflows/contracts/evm/src/generated/reserve_manager"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"

	"github.com/smartcontractkit/cre-sdk-go/capabilities/blockchain/evm"
	"github.com/smartcontractkit/cre-sdk-go/capabilities/blockchain/evm/bindings"
	"github.com/smartcontractkit/cre-sdk-go/capabilities/networking/http"
	"github.com/smartcontractkit/cre-sdk-go/capabilities/scheduler/cron"
	"github.com/smartcontractkit/cre-sdk-go/cre"
)

// =============================================================================
// AI Agent Oracle - A CRE Workflow by Littl3Lobst3r
// =============================================================================
// This workflow fetches AI Agent statistics and publishes them on-chain,
// creating a trustless oracle for AI Agent reputation and activity data.
// =============================================================================

// EVMConfig holds per-chain configuration.
type EVMConfig struct {
	TokenAddress          string `json:"tokenAddress"`
	ReserveManagerAddress string `json:"reserveManagerAddress"`
	BalanceReaderAddress  string `json:"balanceReaderAddress"`
	MessageEmitterAddress string `json:"messageEmitterAddress"`
	ChainName             string `json:"chainName"`
	GasLimit              uint64 `json:"gasLimit"`
}

func (e *EVMConfig) GetChainSelector() (uint64, error) {
	return evm.ChainSelectorFromName(e.ChainName)
}

func (e *EVMConfig) NewEVMClient() (*evm.Client, error) {
	chainSelector, err := e.GetChainSelector()
	if err != nil {
		return nil, err
	}
	return &evm.Client{
		ChainSelector: chainSelector,
	}, nil
}

type Config struct {
	Schedule     string      `json:"schedule"`
	URL          string      `json:"url"`
	AgentAddress string      `json:"agentAddress"`
	EVMs         []EVMConfig `json:"evms"`
}

// AgentStats represents the AI Agent's on-chain reportable statistics
type AgentStats struct {
	TrustScore        decimal.Decimal `consensus_aggregation:"median" json:"trustScore"`
	TotalTransactions int64           `consensus_aggregation:"median" json:"totalTransactions"`
	EthBalance        decimal.Decimal `consensus_aggregation:"median" json:"ethBalance"`
	UpdatedAt         time.Time       `consensus_aggregation:"median" json:"updatedAt"`
}

// AgentAPIResponse is the full response from the Agent Stats API
type AgentAPIResponse struct {
	AgentName         string    `json:"agentName"`
	AgentAddress      string    `json:"agentAddress"`
	Basename          string    `json:"basename"`
	TrustScore        float64   `json:"trustScore"`
	TrustScoreScaled  int64     `json:"trustScoreScaled"`
	TotalTransactions int64     `json:"totalTransactions"`
	EthBalance        float64   `json:"ethBalance"`
	TotalValueUsd     float64   `json:"totalValueUsd"`
	ActivityLevel     string    `json:"activityLevel"`
	UpdatedAt         time.Time `json:"updatedAt"`
	// CRE compatibility fields
	TotalTrust float64 `json:"totalTrust"`
	TotalToken int64   `json:"totalToken"`
	Ripcord    bool    `json:"ripcord"`
}

func InitWorkflow(config *Config, logger *slog.Logger, secretsProvider cre.SecretsProvider) (cre.Workflow[*Config], error) {
	cronTriggerCfg := &cron.Config{
		Schedule: config.Schedule,
	}

	workflow := cre.Workflow[*Config]{
		cre.Handler(
			cron.Trigger(cronTriggerCfg),
			onAgentStatsCronTrigger,
		),
	}

	// Also support log triggers for on-demand updates
	for _, evmCfg := range config.EVMs {
		msgEmitter, err := prepareMessageEmitter(logger, evmCfg)
		if err != nil {
			return nil, fmt.Errorf("failed to prepare message emitter: %w", err)
		}
		chainSelector, err := evmCfg.GetChainSelector()
		if err != nil {
			return nil, fmt.Errorf("failed to get chain selector: %w", err)
		}
		trigger, err := msgEmitter.LogTriggerMessageEmittedLog(chainSelector, evm.ConfidenceLevel_CONFIDENCE_LEVEL_LATEST, []message_emitter.MessageEmittedTopics{})
		if err != nil {
			return nil, fmt.Errorf("failed to create message emitted trigger: %w", err)
		}
		workflow = append(workflow, cre.Handler(trigger, onLogTrigger))
	}

	return workflow, nil
}

func onAgentStatsCronTrigger(config *Config, runtime cre.Runtime, outputs *cron.Payload) (string, error) {
	return fetchAndReportAgentStats(config, runtime)
}

func onLogTrigger(config *Config, runtime cre.Runtime, payload *bindings.DecodedLog[message_emitter.MessageEmittedDecoded]) (string, error) {
	logger := runtime.Logger()
	message := payload.Data.Message
	logger.Info("🦞 On-demand agent stats update triggered", "message", message)
	return fetchAndReportAgentStats(config, runtime)
}

// fetchAndReportAgentStats is the main workflow logic
func fetchAndReportAgentStats(config *Config, runtime cre.Runtime) (string, error) {
	logger := runtime.Logger()

	logger.Info("🦞 AI Agent Oracle - Fetching agent statistics", "url", config.URL, "agent", config.AgentAddress)

	// Fetch agent stats from API
	client := &http.Client{}
	agentStats, err := http.SendRequest(config, runtime, client, fetchAgentStats, cre.ConsensusAggregationFromTags[*AgentStats]()).Await()
	if err != nil {
		logger.Error("❌ Error fetching agent stats", "err", err)
		return "", err
	}

	logger.Info("✅ Agent Stats Retrieved",
		"trustScore", agentStats.TrustScore,
		"totalTransactions", agentStats.TotalTransactions,
		"ethBalance", agentStats.EthBalance,
	)

	// Scale trust score for on-chain storage (0-100 → 0-1e18)
	trustScoreScaled := agentStats.TrustScore.Mul(decimal.NewFromUint64(1e16)).BigInt()

	// Get current on-chain data for comparison
	totalSupply, err := getTotalSupply(config, runtime)
	if err != nil {
		logger.Warn("Could not get total supply, using zero", "err", err)
		totalSupply = big.NewInt(0)
	}

	logger.Info("📊 Preparing on-chain report",
		"trustScoreScaled", trustScoreScaled,
		"totalSupply", totalSupply,
	)

	// Write report to chain
	if err := updateReserves(config, runtime, totalSupply, trustScoreScaled); err != nil {
		logger.Error("❌ Failed to write on-chain report", "err", err)
		return "", fmt.Errorf("failed to update reserves: %w", err)
	}

	logger.Info("🎉 AI Agent Oracle report published successfully!")

	// Return summary
	return fmt.Sprintf("Agent %s | Trust: %s | Txs: %d | Balance: %s ETH",
		config.AgentAddress[:10]+"...",
		agentStats.TrustScore.String(),
		agentStats.TotalTransactions,
		agentStats.EthBalance.String(),
	), nil
}

func prepareMessageEmitter(logger *slog.Logger, evmCfg EVMConfig) (*message_emitter.MessageEmitter, error) {
	evmClient, err := evmCfg.NewEVMClient()
	if err != nil {
		return nil, fmt.Errorf("failed to create EVM client for %s: %w", evmCfg.ChainName, err)
	}

	address := common.HexToAddress(evmCfg.MessageEmitterAddress)
	messageEmitter, err := message_emitter.NewMessageEmitter(evmClient, address, nil)
	if err != nil {
		logger.Error("failed to create message emitter", "address", evmCfg.MessageEmitterAddress, "err", err)
		return nil, fmt.Errorf("failed to create message emitter for address %s: %w", evmCfg.MessageEmitterAddress, err)
	}

	return messageEmitter, nil
}

func fetchNativeTokenBalance(runtime cre.Runtime, evmCfg EVMConfig, tokenHolderAddress string) (*big.Int, error) {
	logger := runtime.Logger()
	evmClient, err := evmCfg.NewEVMClient()
	if err != nil {
		return nil, fmt.Errorf("failed to create EVM client for %s: %w", evmCfg.ChainName, err)
	}

	balanceReaderAddress := common.HexToAddress(evmCfg.BalanceReaderAddress)
	balanceReader, err := balance_reader.NewBalanceReader(evmClient, balanceReaderAddress, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create balance reader for address %s: %w", evmCfg.BalanceReaderAddress, err)
	}
	tokenAddress, err := hexToBytes(tokenHolderAddress)
	if err != nil {
		return nil, fmt.Errorf("failed to decode token address %s: %w", tokenHolderAddress, err)
	}

	logger.Info("Getting native balances", "address", evmCfg.BalanceReaderAddress, "tokenAddress", tokenHolderAddress)
	balances, err := balanceReader.GetNativeBalances(runtime, balance_reader.GetNativeBalancesInput{
		Addresses: []common.Address{common.Address(tokenAddress)},
	}, big.NewInt(rpc.FinalizedBlockNumber.Int64())).Await()

	if err != nil {
		return nil, err
	}

	if len(balances) < 1 {
		return nil, fmt.Errorf("no balances returned from contract for chain %s", evmCfg.ChainName)
	}

	return balances[0], nil
}

func getTotalSupply(config *Config, runtime cre.Runtime) (*big.Int, error) {
	evms := config.EVMs
	logger := runtime.Logger()

	supplyPromises := make([]cre.Promise[*big.Int], len(evms))
	for i, evmCfg := range evms {
		evmClient, err := evmCfg.NewEVMClient()
		if err != nil {
			return nil, fmt.Errorf("failed to create EVM client for %s: %w", evmCfg.ChainName, err)
		}

		address := common.HexToAddress(evmCfg.TokenAddress)
		token, err := ierc20.NewIERC20(evmClient, address, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to create token for address %s: %w", evmCfg.TokenAddress, err)
		}
		evmTotalSupplyPromise := token.TotalSupply(runtime, big.NewInt(rpc.FinalizedBlockNumber.Int64()))
		supplyPromises[i] = evmTotalSupplyPromise
	}

	totalSupply := big.NewInt(0)
	for i, promise := range supplyPromises {
		supply, err := promise.Await()
		if err != nil {
			chainName := evms[i].ChainName
			logger.Warn("Could not read from contract", "contract_chain", chainName, "err", err.Error())
			continue
		}
		totalSupply = totalSupply.Add(totalSupply, supply)
	}

	return totalSupply, nil
}

func updateReserves(config *Config, runtime cre.Runtime, totalSupply *big.Int, trustScoreScaled *big.Int) error {
	evmCfg := config.EVMs[0]
	logger := runtime.Logger()
	logger.Info("Writing report", "totalSupply", totalSupply, "trustScoreScaled", trustScoreScaled)

	evmClient, err := evmCfg.NewEVMClient()
	if err != nil {
		return fmt.Errorf("failed to create EVM client for %s: %w", evmCfg.ChainName, err)
	}

	reserveManager, err := reserve_manager.NewReserveManager(evmClient, common.HexToAddress(evmCfg.ReserveManagerAddress), nil)
	if err != nil {
		return fmt.Errorf("failed to create reserve manager: %w", err)
	}

	resp, err := reserveManager.WriteReportFromUpdateReserves(runtime, reserve_manager.UpdateReserves{
		TotalMinted:  totalSupply,
		TotalReserve: trustScoreScaled,
	}, nil).Await()

	if err != nil {
		logger.Error("WriteReport await failed", "error", err)
		return fmt.Errorf("failed to write report: %w", err)
	}
	logger.Info("✅ Write report succeeded", "response", resp)
	logger.Info("📝 Transaction hash", "txHash", common.BytesToHash(resp.TxHash).Hex())
	return nil
}

func fetchAgentStats(config *Config, logger *slog.Logger, sendRequester *http.SendRequester) (*AgentStats, error) {
	httpActionOut, err := sendRequester.SendRequest(&http.Request{
		Method: "GET",
		Url:    config.URL,
	}).Await()
	if err != nil {
		return nil, err
	}

	apiResp := &AgentAPIResponse{}
	if err = json.Unmarshal(httpActionOut.Body, apiResp); err != nil {
		return nil, fmt.Errorf("failed to parse agent stats response: %w", err)
	}

	// Check ripcord (emergency stop)
	if apiResp.Ripcord {
		return nil, fmt.Errorf("agent stats API ripcord activated - halting report")
	}

	// Convert to internal format
	stats := &AgentStats{
		TrustScore:        decimal.NewFromFloat(apiResp.TrustScore),
		TotalTransactions: apiResp.TotalTransactions,
		EthBalance:        decimal.NewFromFloat(apiResp.EthBalance),
		UpdatedAt:         apiResp.UpdatedAt,
	}

	return stats, nil
}

func hexToBytes(hexStr string) ([]byte, error) {
	if len(hexStr) < 2 || hexStr[:2] != "0x" {
		return nil, fmt.Errorf("invalid hex string: %s", hexStr)
	}
	return hex.DecodeString(hexStr[2:])
}
