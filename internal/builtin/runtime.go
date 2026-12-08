package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"sort"
	"strconv"
	"strings"
	"time"
)

var processStartTime = time.Now().UTC()

// RuntimeTools returns all built-in Go runtime & host system diagnostic tools.
func RuntimeTools(workDir string) []ToolSpec {
	return []ToolSpec{
		RuntimeStatsTool(),
		RuntimeGCStatsTool(),
		RuntimeHealthTool(),
		RuntimeGoroutinesTool(),
		SystemInfoTool(workDir),
	}
}

// RuntimeStatsTool reports Go runtime memory, goroutine count, CPU count, and Go version.
func RuntimeStatsTool() ToolSpec {
	return &FuncTool{
		ToolName:     "runtime_stats",
		ToolDesc:     "Inspect current Go runtime statistics including goroutine count, heap allocation, memory usage, NumCPU, and Go version.",
		IsReadOnly:   true,
		NeedsConfirm: false,
		Handler: func(_ context.Context, _ json.RawMessage) (string, error) {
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
	}
}

// RuntimeGCStatsTool reports garbage collection pause history and total pause time.
func RuntimeGCStatsTool() ToolSpec {
	return &FuncTool{
		ToolName:     "runtime_gc_stats",
		ToolDesc:     "Inspect Go garbage collector statistics including total GC cycles, pause total duration, and recent GC pause times.",
		IsReadOnly:   true,
		NeedsConfirm: false,
		Handler: func(_ context.Context, _ json.RawMessage) (string, error) {
			var stats debug.GCStats
			stats.PauseQuantiles = make([]time.Duration, 5)
			debug.ReadGCStats(&stats)

			quantilesMs := make([]float64, len(stats.PauseQuantiles))
			for i, d := range stats.PauseQuantiles {
				quantilesMs[i] = round2(float64(d.Microseconds()) / 1000.0)
			}

			payload := map[string]any{
				"num_gc":             stats.NumGC,
				"pause_total_ms":     round2(float64(stats.PauseTotal.Microseconds()) / 1000.0),
				"last_gc":            stats.LastGC.UTC().Format(time.RFC3339),
				"pause_quantiles_ms": quantilesMs,
			}
			b, err := json.Marshal(payload)
			return string(b), err
		},
	}
}

// RuntimeHealthTool reports process uptime and basic liveness indicators.
func RuntimeHealthTool() ToolSpec {
	return &FuncTool{
		ToolName:     "runtime_health",
		ToolDesc:     "Check process liveness, uptime, start time, and active goroutine count.",
		IsReadOnly:   true,
		NeedsConfirm: false,
		Handler: func(_ context.Context, _ json.RawMessage) (string, error) {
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
	}
}

// SystemInfoTool reports current UTC/local time, timezone, hostname, OS/arch, and workspace path.
func SystemInfoTool(workDir string) ToolSpec {
	return &FuncTool{
		ToolName:     "system_info",
		ToolDesc:     "Inspect current server time (UTC & local), timezone, hostname, OS/architecture, Go version, and workspace directory.",
		IsReadOnly:   true,
		NeedsConfirm: false,
		Handler: func(_ context.Context, _ json.RawMessage) (string, error) {
			now := time.Now()
			zone, offset := now.Zone()
			hostname, _ := os.Hostname()
			cwd, _ := os.Getwd()
			if workDir == "" {
				workDir = cwd
			}
			payload := map[string]any{
				"utc_time":           now.UTC().Format(time.RFC3339),
				"local_time":         now.Format(time.RFC3339),
				"timezone":           zone,
				"tz_offset_seconds":  offset,
				"hostname":           hostname,
				"goos":               runtime.GOOS,
				"goarch":             runtime.GOARCH,
				"go_version":         runtime.Version(),
				"workspace_dir":      workDir,
				"process_started_at": processStartTime.Format(time.RFC3339),
			}
			b, err := json.Marshal(payload)
			return string(b), err
		},
	}
}

// RuntimeGoroutinesTool captures aggregated goroutine stacks via runtime/pprof.Lookup("goroutine").
func RuntimeGoroutinesTool() ToolSpec {
	return &FuncTool{
		ToolName:     "runtime_goroutines",
		ToolDesc:     "Inspect aggregated Go goroutine stack groups (count + stack frames) to diagnose leaks, deadlocks, or blocked calls. Supports limit (default 15) and case-insensitive substring filter.",
		IsReadOnly:   true,
		NeedsConfirm: false,
		Schema: ObjectSchema(map[string]SchemaProp{
			"limit":  {Type: "integer", Description: "Maximum stack groups to return (1-50, default 15)"},
			"filter": {Type: "string", Description: "Optional case-insensitive substring filter applied to stack traces"},
		}),
		Handler: func(_ context.Context, rawArgs json.RawMessage) (string, error) {
			var in struct {
				Limit  int    `json:"limit"`
				Filter string `json:"filter"`
			}
			if len(strings.TrimSpace(string(rawArgs))) > 0 {
				if err := json.Unmarshal(rawArgs, &in); err != nil {
					return "", err
				}
			}
			limit := in.Limit
			if limit <= 0 {
				limit = 15
			}
			if limit > 50 {
				limit = 50
			}
			filter := strings.ToLower(strings.TrimSpace(in.Filter))

			var buf bytes.Buffer
			if p := pprof.Lookup("goroutine"); p != nil {
				_ = p.WriteTo(&buf, 1)
			}

			totalGoroutines, allGroups := parseGoroutineProfile(buf.String())
			var matched []goroutineStackGroup
			for _, g := range allGroups {
				if filter != "" && !strings.Contains(strings.ToLower(g.Stack), filter) {
					continue
				}
				matched = append(matched, g)
			}
			sort.SliceStable(matched, func(i, j int) bool {
				return matched[i].Count > matched[j].Count
			})
			totalGroups := len(matched)
			if len(matched) > limit {
				matched = matched[:limit]
			}
			if totalGoroutines == 0 {
				totalGoroutines = runtime.NumGoroutine()
			}

			b, err := json.Marshal(map[string]any{
				"total_goroutines": totalGoroutines,
				"total_groups":     totalGroups,
				"returned_groups":  len(matched),
				"groups":           matched,
			})
			return string(b), err
		},
	}
}

type goroutineStackGroup struct {
	Count    int    `json:"count"`
	TopFrame string `json:"top_frame,omitempty"`
	Stack    string `json:"stack"`
}

func parseGoroutineProfile(raw string) (int, []goroutineStackGroup) {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	var total int
	blocks := strings.Split(normalized, "\n\n")
	groups := make([]goroutineStackGroup, 0, len(blocks))

	for _, block := range blocks {
		b := strings.TrimSpace(block)
		if b == "" {
			continue
		}
		lines := strings.Split(b, "\n")
		first := strings.TrimSpace(lines[0])
		if strings.HasPrefix(first, "goroutine profile: total ") {
			if n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(first, "goroutine profile: total "))); err == nil {
				total = n
			}
			if len(lines) == 1 {
				continue
			}
			lines = lines[1:]
			first = strings.TrimSpace(lines[0])
		}
		if idx := strings.Index(first, " @"); idx > 0 {
			count, err := strconv.Atoi(strings.TrimSpace(first[:idx]))
			if err != nil {
				continue
			}
			stack := TruncateUTF8(strings.Join(lines[1:], "\n"), 1800)
			topFrame := ""
			for _, ln := range lines[1:] {
				t := strings.TrimSpace(ln)
				if strings.HasPrefix(t, "#") && !strings.HasPrefix(t, "#\tlabels:") {
					topFrame = strings.TrimSpace(strings.TrimPrefix(t, "#"))
					break
				}
			}
			groups = append(groups, goroutineStackGroup{
				Count:    count,
				TopFrame: topFrame,
				Stack:    stack,
			})
		}
	}
	return total, groups
}

func round2(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}
