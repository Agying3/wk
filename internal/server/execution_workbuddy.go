package server

import "encoding/json"

func workBuddyResponseCredit(payload []byte) (float64, bool) {
	var chunk sseStatsChunk
	if json.Unmarshal(payload, &chunk) != nil {
		return 0, false
	}
	return chunk.creditUsage()
}
