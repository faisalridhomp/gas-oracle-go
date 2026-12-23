// Command gas-oracle-go recommends slow / standard / fast gas prices
// for an EVM chain from two RPC calls:
//
//   - eth_gasPrice     — the node's legacy gas price suggestion
//   - eth_feeHistory   — base fee per gas and priority-fee ("reward")
//     percentiles over recent blocks (EIP-1559)
//
// For each speed it averages the reward at a percentile (10 / 50 / 90)
// over the sampled blocks and adds the next block's base fee, giving a
// maxFeePerGas and maxPriorityFeePerGas pair in gwei. On chains or
// endpoints without fee history it falls back to multiples of
// eth_gasPrice and says so.
//
// Standard library only.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"strings"
	"time"
)

// percentiles sampled from eth_feeHistory, one per speed tier.
var percentiles = []float64{10, 50, 90}

type rpcClient struct {
	url  string
	http *http.Client
}

func newRPCClient(url string, timeout time.Duration) *rpcClient {
	return &rpcClient{url: url, http: &http.Client{Timeout: timeout}}
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id"`
	Method  string `json:"method"`
	Params  []any  `json:"params"`
}

type rpcResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (c *rpcClient) call(ctx context.Context, method string, params []any) (json.RawMessage, error) {
	if params == nil {
		params = []any{}
	}
	body, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: 1, Method: method, Params: params})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	var rpcResp rpcResponse
	if err := json.Unmarshal(data, &rpcResp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	if rpcResp.Error != nil {
		return nil, fmt.Errorf("rpc error %d: %s", rpcResp.Error.Code, rpcResp.Error.Message)
	}
	return rpcResp.Result, nil
}

// parseHexBig parses a JSON-RPC hex quantity into a big.Int (wei values
// overflow uint64 on some chains, so no float/uint shortcuts here).
func parseHexBig(s string) (*big.Int, error) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "0x") && !strings.HasPrefix(s, "0X") {
		return nil, fmt.Errorf("not a hex quantity: %q", s)
	}
	n, ok := new(big.Int).SetString(s[2:], 16)
	if !ok {
		return nil, fmt.Errorf("not a hex quantity: %q", s)
	}
	return n, nil
}

// weiToGwei converts wei to gwei as a float for display. Display only:
// recommendations are computed in wei with big.Int first.
func weiToGwei(wei *big.Int) float64 {
	f := new(big.Float).SetInt(wei)
	gwei, _ := new(big.Float).Quo(f, big.NewFloat(1e9)).Float64()
	return gwei
}

// feeHistory mirrors the eth_feeHistory result. BaseFeePerGas has
// blockCount+1 entries; the last one is the next block's base fee.
// Reward[i][j] is the priority fee at percentiles[j] in block i.
type feeHistory struct {
	OldestBlock   string     `json:"oldestBlock"`
	BaseFeePerGas []string   `json:"baseFeePerGas"`
	GasUsedRatio  []float64  `json:"gasUsedRatio"`
	Reward        [][]string `json:"reward"`
}

// tier is one speed recommendation, in wei.
type tier struct {
	Name        string
	Percentile  float64 // 0 in legacy fallback mode
	PriorityFee *big.Int
	MaxFee      *big.Int // base fee + priority fee (EIP-1559) or legacy price
}

// oracle is the full recommendation set.
type oracle struct {
	GasPrice    *big.Int // eth_gasPrice, wei
	BaseFeeNext *big.Int // nil in legacy fallback mode
	Blocks      int      // fee-history blocks sampled, 0 in fallback
	Tiers       []tier   // slow, standard, fast
	Fallback    string   // non-empty: why fee history was not used
}

// averageReward averages reward[][col] across blocks, in wei.
// Blocks whose reward row is missing/short are skipped.
func averageReward(reward [][]string, col int) (*big.Int, int, error) {
	sum := new(big.Int)
	n := 0
	for _, row := range reward {
		if col >= len(row) {
			continue
		}
		v, err := parseHexBig(row[col])
		if err != nil {
			return nil, 0, err
		}
		sum.Add(sum, v)
		n++
	}
	if n == 0 {
		return nil, 0, fmt.Errorf("no reward data for percentile column %d", col)
	}
	return new(big.Int).Div(sum, big.NewInt(int64(n))), n, nil
}

// recommend builds tiers from a fee history and the legacy gas price.
func recommend(gasPrice *big.Int, hist *feeHistory) (oracle, error) {
	o := oracle{GasPrice: gasPrice}
	if hist == nil || len(hist.BaseFeePerGas) == 0 || len(hist.Reward) == 0 {
		return legacyFallback(o, "endpoint returned no fee history (pre-London chain or method disabled)"), nil
	}
	baseNext, err := parseHexBig(hist.BaseFeePerGas[len(hist.BaseFeePerGas)-1])
	if err != nil {
		return o, fmt.Errorf("baseFeePerGas: %w", err)
	}
	o.BaseFeeNext = baseNext
	o.Blocks = len(hist.Reward)

	names := []string{"slow", "standard", "fast"}
	for i, name := range names {
		priority, _, err := averageReward(hist.Reward, i)
		if err != nil {
			return o, err
		}
		maxFee := new(big.Int).Add(baseNext, priority)
		o.Tiers = append(o.Tiers, tier{
			Name:        name,
			Percentile:  percentiles[i],
			PriorityFee: priority,
			MaxFee:      maxFee,
		})
	}
	return o, nil
}

// legacyFallback derives tiers from eth_gasPrice alone: 0.9x / 1x / 1.25x.
func legacyFallback(o oracle, why string) oracle {
	o.Fallback = why
	scale := func(num, den int64) *big.Int {
		v := new(big.Int).Mul(o.GasPrice, big.NewInt(num))
		return v.Div(v, big.NewInt(den))
	}
	o.Tiers = []tier{
		{Name: "slow", PriorityFee: scale(9, 10), MaxFee: scale(9, 10)},
		{Name: "standard", PriorityFee: new(big.Int).Set(o.GasPrice), MaxFee: new(big.Int).Set(o.GasPrice)},
		{Name: "fast", PriorityFee: scale(5, 4), MaxFee: scale(5, 4)},
	}
	return o
}

// fetchOracle calls eth_gasPrice, then eth_feeHistory. A fee-history
// failure is not fatal: it degrades to the legacy fallback with the
// reason recorded. A gas-price failure is fatal.
func fetchOracle(ctx context.Context, client *rpcClient, blocks int) (oracle, error) {
	raw, err := client.call(ctx, "eth_gasPrice", nil)
	if err != nil {
		return oracle{}, fmt.Errorf("eth_gasPrice: %w", err)
	}
	var gasHex string
	if err := json.Unmarshal(raw, &gasHex); err != nil {
		return oracle{}, fmt.Errorf("decode eth_gasPrice: %w", err)
	}
	gasPrice, err := parseHexBig(gasHex)
	if err != nil {
		return oracle{}, fmt.Errorf("eth_gasPrice: %w", err)
	}

	raw, err = client.call(ctx, "eth_feeHistory", []any{
		fmt.Sprintf("0x%x", blocks), "latest", percentiles,
	})
	if err != nil {
		return legacyFallback(oracle{GasPrice: gasPrice},
			fmt.Sprintf("eth_feeHistory failed: %v", err)), nil
	}
	var hist feeHistory
	if err := json.Unmarshal(raw, &hist); err != nil {
		return legacyFallback(oracle{GasPrice: gasPrice},
			fmt.Sprintf("eth_feeHistory undecodable: %v", err)), nil
	}
	return recommend(gasPrice, &hist)
}

func printOracle(w io.Writer, rpcURL string, o oracle) {
	fmt.Fprintf(w, "rpc: %s\n", rpcURL)
	fmt.Fprintf(w, "eth_gasPrice: %.3f gwei\n", weiToGwei(o.GasPrice))
	if o.Fallback != "" {
		fmt.Fprintf(w, "fee history unavailable: %s\n", o.Fallback)
		fmt.Fprintln(w, "tiers are legacy multiples of eth_gasPrice (0.9x / 1x / 1.25x), not EIP-1559 estimates")
	} else {
		fmt.Fprintf(w, "next block base fee: %.3f gwei (from eth_feeHistory over %d blocks, reward percentiles 10/50/90)\n",
			weiToGwei(o.BaseFeeNext), o.Blocks)
	}
	fmt.Fprintf(w, "\n%-10s %14s %14s\n", "TIER", "MAX FEE (gwei)", "PRIORITY (gwei)")
	for _, t := range o.Tiers {
		fmt.Fprintf(w, "%-10s %14.3f %14.3f\n", t.Name, weiToGwei(t.MaxFee), weiToGwei(t.PriorityFee))
	}
}

func main() {
	rpcURL := flag.String("rpc", "https://ethereum-rpc.publicnode.com", "EVM JSON-RPC endpoint URL")
	blocks := flag.Int("blocks", 20, "recent blocks to sample with eth_feeHistory (1-1024)")
	timeout := flag.Duration("timeout", 10*time.Second, "per-request timeout")
	flag.Parse()

	if *blocks < 1 || *blocks > 1024 {
		fmt.Fprintln(os.Stderr, "--blocks must be between 1 and 1024")
		os.Exit(2)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2**timeout)
	defer cancel()

	o, err := fetchOracle(ctx, newRPCClient(*rpcURL, *timeout), *blocks)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	printOracle(os.Stdout, *rpcURL, o)
}
