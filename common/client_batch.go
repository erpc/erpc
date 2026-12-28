package common

import "sync"

// ClientBatch is one JSON-RPC batch that a client sent in one HTTP request.
// Every request of the batch, and every sub-request derived from one, points
// to the same ClientBatch, so limits and split slot turns treat the batch as
// one caller.
type ClientBatch struct {
	mu            sync.Mutex
	getLogsBlocks map[string]int64 // network id -> blocks admitted
}

func NewClientBatch() *ClientBatch {
	return &ClientBatch{}
}

// AdmitGetLogsRange adds blocks to the blocks that the batch's eth_getLogs
// calls span on one network, when the sum stays within maxBlocks. It returns
// the sum with blocks added and whether it admitted them; a refused range
// adds nothing.
func (b *ClientBatch) AdmitGetLogsRange(networkId string, blocks, maxBlocks int64) (int64, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.getLogsBlocks == nil {
		b.getLogsBlocks = make(map[string]int64)
	}
	total := b.getLogsBlocks[networkId] + blocks
	if total > maxBlocks {
		return total, false
	}
	b.getLogsBlocks[networkId] = total
	return total, true
}
