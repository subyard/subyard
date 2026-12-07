package config

// Test VM admission defaults are resolved by the engine. Physical shell
// adapters receive these values through the prepared environment.
const (
	DefaultTestVMDiskBudget    = "0GiB"
	DefaultTestVMCacheBudget   = "24GiB"
	DefaultTestVMDiskReserve   = "5GiB"
	DefaultTestVMMemoryReserve = "4GiB"
	DefaultTestVMOverhead      = "512MiB"
	// Ceilings of an agent-requested VM shape; host admission still applies.
	DefaultTestVMMaxCPU    = "auto" // CPUs visible to the broker
	DefaultTestVMMaxMemory = "12GiB"
	DefaultTestVMMaxDisk   = "100GiB"
)
