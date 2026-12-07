// Package runtime provides optional, read-only Go runtime diagnostic tools
// (memory, GC, goroutines, and process health) that hosts can register on demand.
package runtime

import (
	"context"
	"encoding/json"
	"runtime"
	"runtime/debug"
	"time"

	"agentkit"
)

var processStartTime = time.Now().UTC()

// All returns the full set of built-in Go runtime diagnostic tools.
func All() []agentkit.Tool {
	return []agentkit.Tool{
		StatsTool(),
		GCStatsTool(),
		HealthTool(),
	}
}

// StatsTool reports Go runtime memory, goroutine count, CPU count, and Go version.
func StatsTool() agentkit.Tool {
	return agentkit.NewFuncTool(
		"runtime_stats",
		"Inspect current Go runtime statistics including goroutine count, heap allocation, memory usage, NumCPU, and Go version.",
		nil,
		func(_ context.Context, _ json.RawMessage) (string, error) {
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			payload := map[string]any{
				"go_version":      runtime.Version(),
				"goos":            runtime.GOOS,
				"goarch":          runtime.GOARCH,
				"num_cpu":         runtime.NumCPU(),
				"num_goroutine":   runtime.NumGoroutine(),
				"heap_alloc_mb":   round2(float64(ms.HeapAlloc) / (1024 * 1024)),
				"heap_inuse_mb":   round2(float64(ms.HeapInuse) / (1024 * 1024)),
				"heap_objects":    ms.HeapObjects,
				"sys_mb":          round2(float64(ms.Sys) / (1024 * 1024)),
				"num_gc":          ms.NumGC,
				"gc_cpu_fraction": ms.GCCPUFraction,
			}
			b, err := json.Marshal(payload)
			return string(b), err
		},
	)
}

// GCStatsTool reports garbage collection pause history and total pause time.
func GCStatsTool() agentkit.Tool {
	return agentkit.NewFuncTool(
		"runtime_gc_stats",
		"Inspect Go garbage collector statistics including total GC cycles, pause total duration, and recent GC pause times.",
		nil,
		func(_ context.Context, _ json.RawMessage) (string, error) {
			var stats debug.GCStats
			stats.PauseQuantiles = make([]time.Duration, 5)
			debug.ReadGCStats(&stats)

			quantilesMs := make([]float64, len(stats.PauseQuantiles))
			for i, d := range stats.PauseQuantiles {
				quantilesMs[i] = round2(float64(d.Microseconds()) / 1000.0)
			}

			payload := map[string]any{
				"num_gc":            stats.NumGC,
				"pause_total_ms":    round2(float64(stats.PauseTotal.Microseconds()) / 1000.0),
				"last_gc":           stats.LastGC.UTC().Format(time.RFC3339),
				"pause_quantiles_ms": quantilesMs,
			}
			b, err := json.Marshal(payload)
			return string(b), err
		},
	)
}

// HealthTool reports process uptime and basic liveness indicators.
func HealthTool() agentkit.Tool {
	return agentkit.NewFuncTool(
		"runtime_health",
		"Check process liveness, uptime, start time, and active goroutine count.",
		nil,
		func(_ context.Context, _ json.RawMessage) (string, error) {
			now := time.Now().UTC()
			payload := map[string]any{
				"status":         "healthy",
				"started_at":     processStartTime.Format(time.RFC3339),
				"uptime_seconds": int64(now.Sub(processStartTime).Seconds()),
				"num_goroutine":  runtime.NumGoroutine(),
			}
			b, err := json.Marshal(payload)
			return string(b), err
		},
	)
}

func round2(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}
