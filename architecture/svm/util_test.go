package svm

import "testing"

func TestIsNonRetryableWriteMethod(t *testing.T) {
	t.Parallel()
	cases := []struct {
		method string
		want   bool
	}{
		// Genuinely non-idempotent mint:
		{"requestAirdrop", true},
		{"REQUESTAIRDROP", true},
		// Signed transaction broadcasts are cryptographically idempotent and
		// handled symmetrically with EVM eth_sendRawTransaction:
		{"sendTransaction", false},
		{"sendRawTransaction", false},
		// Read-only / safe to fan out:
		{"simulateTransaction", false},
		{"getSlot", false},
		{"getBlock", false},
		{"getSignatureStatuses", false},
		// EVM names are handled by the evm package, not here:
		{"eth_sendRawTransaction", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := IsNonRetryableWriteMethod(tc.method); got != tc.want {
			t.Errorf("IsNonRetryableWriteMethod(%q) = %v, want %v", tc.method, got, tc.want)
		}
	}
}
