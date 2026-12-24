package evm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"
)

func TestZZProbe(t *testing.T) {
	if os.Getenv("ZZPROBE") == "" {
		t.Skip()
	}
	type c struct {
		name string
		id   int64
		url  string
		lo   int64
		hi   int64
	}
	chains := []c{
		{"xlayer 0-10M", 196, "https://xlayerrpc.okx.com", 1000, 10_000_000},
		{"xlayer 10M-42M", 196, "https://xlayerrpc.okx.com", 10_000_000, 42_000_000},
		{"xlayer 42M-79M", 196, "https://xlayerrpc.okx.com", 43_000_000, 79_000_000},
		{"monad 0-20M", 143, "https://rpc.monad.xyz", 1000, 20_000_000},
		{"monad 20M+", 143, "https://rpc.monad.xyz", 20_000_000, 40_000_000},
		{"hyperevm", 999, "https://rpc.hyperliquid.xyz/evm", 1_000_000, 15_000_000},
		{"injective", 1776, "https://sentry.evm-rpc.injective.network", 0, 0},
		{"kaia", 8217, "https://public-en.node.kaia.io", 0, 0},
		{"flow", 747, "https://mainnet.evm.nodes.onflow.org", 0, 0},
		{"bsc-testnet", 97, "https://bsc-testnet-rpc.publicnode.com", 0, 0},
		{"base", 8453, "https://mainnet.base.org", 0, 0},
		{"linea", 59144, "https://rpc.linea.build", 0, 0},
		{"conflux", 1030, "https://evm.confluxrpc.com", 0, 0},
		{"celo", 42220, "https://forno.celo.org", 0, 0},
		{"mantle", 5000, "https://rpc.mantle.xyz", 0, 0},
	}
	cl := &http.Client{Timeout: 12 * time.Second}
	call := func(url, method, params string) json.RawMessage {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"%s","params":%s}`, method, params)
		for i := 0; i < 3; i++ {
			r, err := cl.Post(url, "application/json", bytes.NewBufferString(body))
			if err != nil {
				time.Sleep(300 * time.Millisecond)
				continue
			}
			b, _ := io.ReadAll(r.Body)
			r.Body.Close()
			var o struct{ Result json.RawMessage }
			if json.Unmarshal(b, &o) == nil && len(o.Result) > 0 && string(o.Result) != "null" {
				return o.Result
			}
			time.Sleep(300 * time.Millisecond)
		}
		return nil
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, ch := range chains {
		wg.Add(1)
		go func(ch c) {
			defer wg.Done()
			if ch.hi == 0 {
				var s string
				_ = json.Unmarshal(call(ch.url, "eth_blockNumber", "[]"), &s)
				fmt.Sscanf(s, "0x%x", &ch.hi)
				ch.hi -= 5000
				ch.lo = ch.hi - ch.hi/3
			}
			got, noTx, says, ver, both, rcptEmpty, rcptN := 0, 0, 0, 0, 0, 0, 0
			fails := map[string]int{}
			for i := 0; i < 24 && ch.hi > 0; i++ {
				n := ch.lo + rand.Int63n(ch.hi-ch.lo)
				ref := fmt.Sprintf("0x%x", n)
				raw := call(ch.url, "eth_getBlockByNumber", `["`+ref+`",false]`)
				if raw == nil {
					fails["nohdr"]++
					continue
				}
				h, err := parseChainHeader(raw)
				if err != nil {
					fails["parse"]++
					continue
				}
				got++
				var x struct{ Transactions []json.RawMessage }
				_ = json.Unmarshal(raw, &x)
				h.verify(ch.id)
				if h.verified.Load() {
					ver++
				}
				if len(x.Transactions) == 0 {
					noTx++
					if h.saysEmpty() {
						says++
						if h.verified.Load() {
							both++
						}
					}
					if rcptN < 4 {
						rc := call(ch.url, "eth_getBlockReceipts", `["`+ref+`"]`)
						if rc != nil {
							rcptN++
							if string(bytes.TrimSpace(rc)) == "[]" {
								rcptEmpty++
							}
						}
					}
				}
			}
			mu.Lock()
			fmt.Printf("%-16s got %2d  hash-verified %2d  no-tx blocks %2d  header-says-empty %2d  provable %2d  receipts [] %d/%d  fails %v\n", ch.name, got, ver, noTx, says, both, rcptEmpty, rcptN, fails)
			mu.Unlock()
		}(ch)
	}
	wg.Wait()
}
