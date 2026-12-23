# gas-oracle-go

Recommend slow / standard / fast gas prices for an EVM chain, in
**Go, standard library only**.

It combines two RPC calls:

- `eth_gasPrice` — the node's legacy gas price suggestion
- `eth_feeHistory` — base fee per gas and priority-fee ("reward")
  percentiles over recent blocks (EIP-1559)

For each tier it averages the reward at a percentile (10 / 50 / 90 for
slow / standard / fast) across the sampled blocks and adds the next
block's base fee, producing a `maxFeePerGas` + `maxPriorityFeePerGas`
pair in gwei. All arithmetic is done in wei with `math/big`; floats are
only used for display.

## Usage

```console
$ go run . --rpc https://ethereum-rpc.publicnode.com --blocks 20
rpc: https://ethereum-rpc.publicnode.com
eth_gasPrice: 0.074 gwei
next block base fee: 0.073 gwei (from eth_feeHistory over 20 blocks, reward percentiles 10/50/90)

TIER       MAX FEE (gwei) PRIORITY (gwei)
slow                0.073          0.000
standard            0.139          0.066
fast                1.152          1.079
```

(Real run against the public Ethereum endpoint during a quiet period —
hence the sub-0.1 gwei base fee. The fast tier's priority fee is much
higher than standard because the 90th-percentile reward is dominated
by a few aggressive transactions; that spread is real fee-market data,
not a bug.)

BSC, where the base fee is effectively zero and the reward percentiles
track the legacy price:

```console
$ go run . --rpc https://bsc-dataseed.binance.org
rpc: https://bsc-dataseed.binance.org
eth_gasPrice: 0.050 gwei
next block base fee: 0.000 gwei (from eth_feeHistory over 20 blocks, reward percentiles 10/50/90)

TIER       MAX FEE (gwei) PRIORITY (gwei)
slow                0.033          0.033
standard            0.050          0.050
fast                0.062          0.062
```

Options:

- `--rpc URL` — endpoint (default `https://ethereum-rpc.publicnode.com`)
- `--blocks N` — recent blocks to sample with `eth_feeHistory`
  (default `20`, range 1–1024)
- `--timeout 10s` — per-request timeout

## Fallback when fee history is unavailable

On pre-London chains or endpoints that disable `eth_feeHistory`, the
tool does not fail: it falls back to legacy multiples of
`eth_gasPrice` (0.9x / 1x / 1.25x) and prints why, so the numbers are
never silently presented as EIP-1559 estimates. A failure of
`eth_gasPrice` itself is fatal (exit `1`) — without it there is
nothing honest to recommend.

## Build & test

```console
$ go build -o gas-oracle-go .
$ go test ./...
$ go vet ./...
```

Tests use `httptest` mock RPC servers with known values (base fee
20 gwei, reward averages 1/2/5 gwei → max fees 21/22/25 gwei), the
fee-history-missing fallback, fatal `eth_gasPrice` failure, and
hex/wei conversion including values beyond `uint64`.

## Limitations

- A recommendation is a snapshot, not a guarantee of inclusion. The
  base fee can rise up to 12.5% per block; `maxFeePerGas` here is
  next-block base fee + average priority fee, with no headroom added
  for several blocks of base-fee growth. For a transaction that must
  land within N blocks, raise the max fee accordingly.
- Reward percentiles are averaged, not median-filtered, so a few
  outlier blocks (or one aggressive sender) can inflate the fast tier,
  as in the Ethereum example above.
- It does not estimate gas *usage* (`eth_estimateGas`) or total
  transaction cost — only the price per gas.
- Public endpoints rate-limit; this is two calls per run, but do not
  loop it every second against a shared public RPC.

## License

MIT
