package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// gwei returns n gwei in wei.
func gwei(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), big.NewInt(1_000_000_000)) }

// mockRPC answers eth_gasPrice with 30 gwei and eth_feeHistory with a
// fixed history: next base fee 20 gwei, reward averages 1 / 2 / 5 gwei.
func mockRPC(t *testing.T, feeHistoryFails bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		switch req.Method {
		case "eth_gasPrice":
			// 30 gwei = 0x6fc23ac00
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x6fc23ac00"}`)
		case "eth_feeHistory":
			if feeHistoryFails {
				fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"the method eth_feeHistory does not exist/is not available"}}`)
				return
			}
			// baseFee: 19, 20, 20 gwei (last = next block).
			// rewards per block (10/50/90 pct): [0,1,4] and [2,3,6] gwei
			// -> averages 1, 2, 5 gwei.
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{
				"oldestBlock":"0x100",
				"baseFeePerGas":["0x462d53c00","0x4a817c800","0x4a817c800"],
				"gasUsedRatio":[0.5,0.6],
				"reward":[["0x0","0x3b9aca00","0xee6b2800"],
				          ["0x77359400","0xb2d05e00","0x165a0bc00"]]
			}}`)
		default:
			t.Errorf("unexpected method %q", req.Method)
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"method not found"}}`)
		}
	}))
}

func TestFetchOracleEIP1559(t *testing.T) {
	srv := mockRPC(t, false)
	defer srv.Close()

	o, err := fetchOracle(context.Background(), newRPCClient(srv.URL, time.Second), 2)
	if err != nil {
		t.Fatal(err)
	}
	if o.Fallback != "" {
		t.Fatalf("unexpected fallback: %s", o.Fallback)
	}
	if o.GasPrice.Cmp(gwei(30)) != 0 {
		t.Errorf("gasPrice = %s wei, want 30 gwei", o.GasPrice)
	}
	if o.BaseFeeNext.Cmp(gwei(20)) != 0 {
		t.Errorf("baseFeeNext = %s wei, want 20 gwei", o.BaseFeeNext)
	}
	wantPriority := []int64{1, 2, 5}
	wantMaxFee := []int64{21, 22, 25}
	if len(o.Tiers) != 3 {
		t.Fatalf("tiers = %d, want 3", len(o.Tiers))
	}
	for i, tier := range o.Tiers {
		if tier.PriorityFee.Cmp(gwei(wantPriority[i])) != 0 {
			t.Errorf("%s priority = %s wei, want %d gwei", tier.Name, tier.PriorityFee, wantPriority[i])
		}
		if tier.MaxFee.Cmp(gwei(wantMaxFee[i])) != 0 {
			t.Errorf("%s maxFee = %s wei, want %d gwei", tier.Name, tier.MaxFee, wantMaxFee[i])
		}
	}
	// Tiers must be ordered slow <= standard <= fast.
	for i := 1; i < len(o.Tiers); i++ {
		if o.Tiers[i].MaxFee.Cmp(o.Tiers[i-1].MaxFee) < 0 {
			t.Errorf("tier %s cheaper than %s", o.Tiers[i].Name, o.Tiers[i-1].Name)
		}
	}

	var out strings.Builder
	printOracle(&out, srv.URL, o)
	for _, want := range []string{"eth_gasPrice: 30.000 gwei", "next block base fee: 20.000 gwei", "slow", "standard", "fast"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output missing %q:\n%s", want, out.String())
		}
	}
}

func TestFetchOracleFallbackWhenFeeHistoryMissing(t *testing.T) {
	srv := mockRPC(t, true)
	defer srv.Close()

	o, err := fetchOracle(context.Background(), newRPCClient(srv.URL, time.Second), 20)
	if err != nil {
		t.Fatal(err)
	}
	if o.Fallback == "" || !strings.Contains(o.Fallback, "eth_feeHistory failed") {
		t.Fatalf("fallback = %q, want eth_feeHistory failure reason", o.Fallback)
	}
	// Legacy multiples of 30 gwei: 27 / 30 / 37.5 gwei.
	want := []float64{27, 30, 37.5}
	for i, tier := range o.Tiers {
		if got := weiToGwei(tier.MaxFee); got != want[i] {
			t.Errorf("%s maxFee = %v gwei, want %v", tier.Name, got, want[i])
		}
	}
}

func TestFetchOracleGasPriceFailureIsFatal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusBadGateway)
	}))
	defer srv.Close()

	if _, err := fetchOracle(context.Background(), newRPCClient(srv.URL, time.Second), 20); err == nil {
		t.Fatal("expected error when eth_gasPrice fails")
	}
}

func TestParseHexBigAndWeiToGwei(t *testing.T) {
	n, err := parseHexBig("0x4a817c800") // 20 gwei
	if err != nil {
		t.Fatal(err)
	}
	if weiToGwei(n) != 20 {
		t.Errorf("weiToGwei = %v, want 20", weiToGwei(n))
	}
	// Value beyond uint64 must still parse.
	big1, err := parseHexBig("0x3635c9adc5dea00000") // 1000 ether in wei
	if err != nil {
		t.Fatal(err)
	}
	if weiToGwei(big1) != 1e12 {
		t.Errorf("weiToGwei(1000 ether) = %v, want 1e12", weiToGwei(big1))
	}
	for _, in := range []string{"", "123", "0xzz"} {
		if _, err := parseHexBig(in); err == nil {
			t.Errorf("parseHexBig(%q) succeeded, want error", in)
		}
	}
}

func TestRecommendEmptyHistoryFallsBack(t *testing.T) {
	o, err := recommend(gwei(10), &feeHistory{})
	if err != nil {
		t.Fatal(err)
	}
	if o.Fallback == "" {
		t.Error("empty fee history should trigger fallback")
	}
}
