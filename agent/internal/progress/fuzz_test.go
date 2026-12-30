package progress

import (
	"math"
	"testing"

	"github.com/TBS093A/xgpu-agent/agent/internal/protocol"
)

func FuzzProgressParserFeed(f *testing.F) {
	f.Add(`Progress:(\d+)`, "percent", "Progress:50\nProgress:100")
	f.Add(`Fra:(\d+)`, "frame", "Fra:1 Mem:10M\nFra:5 Mem:12M\nFra:3")
	f.Add(`([0-9.]+)`, "fraction", "0.25\n0.99\n1.5\n-0.3")
	f.Add(`[unclosed`, "percent", "Progress:10")
	f.Add(`(.*)`, "unknown", "anything")

	f.Fuzz(func(t *testing.T, pattern, kind, lines string) {
		// Guard against pathological regexes with absurdly long fuzz inputs.
		if len(pattern) > 256 || len(lines) > 4096 {
			return
		}
		start, end := 1, 100
		p := NewParser(&protocol.ProgressSpec{
			Pattern:    pattern,
			Kind:       kind,
			FrameStart: &start,
			FrameEnd:   &end,
		})
		var prev float64
		seen := false
		startIdx := 0
		for i := 0; i <= len(lines); i++ {
			if i < len(lines) && lines[i] != '\n' {
				continue
			}
			line := lines[startIdx:i]
			startIdx = i + 1
			val, ok := p.Feed(line)
			if !ok {
				continue
			}
			if math.IsNaN(val) || math.IsInf(val, 0) || val < 0 || val > 1 {
				t.Fatalf("progress out of [0,1] bounds: %v (kind=%q pattern=%q line=%q)", val, kind, pattern, line)
			}
			if seen && val <= prev {
				t.Fatalf("progress was not strictly increasing: prev=%v next=%v", prev, val)
			}
			prev, seen = val, true
		}
	})
}
