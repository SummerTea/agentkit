// Package runtime provides optional, read-only Go runtime and host system diagnostic tools
// (memory, GC, goroutines, process health, and system info) that hosts can register on demand.
package runtime

import (
	"github.com/SummerTea/agentkit"
	"github.com/SummerTea/agentkit/internal/builtin"
)

// All returns the full set of built-in Go runtime & system diagnostic tools.
func All() []agentkit.Tool {
	return []agentkit.Tool{
		StatsTool(),
		GCStatsTool(),
		HealthTool(),
		GoroutinesTool(),
		SystemInfoTool(),
	}
}

// StatsTool reports Go runtime memory, goroutine count, CPU count, and Go version.
func StatsTool() agentkit.Tool {
	return builtin.RuntimeStatsTool()
}

// GCStatsTool reports garbage collection pause history and total pause time.
func GCStatsTool() agentkit.Tool {
	return builtin.RuntimeGCStatsTool()
}

// HealthTool reports process uptime and basic liveness indicators.
func HealthTool() agentkit.Tool {
	return builtin.RuntimeHealthTool()
}

// GoroutinesTool reports aggregated goroutine stack groups using runtime/pprof.
func GoroutinesTool() agentkit.Tool {
	return builtin.RuntimeGoroutinesTool()
}

// SystemInfoTool reports server time, timezone, hostname, OS/arch, and workspace path.
func SystemInfoTool() agentkit.Tool {
	return builtin.SystemInfoTool("")
}
