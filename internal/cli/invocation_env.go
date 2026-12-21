package cli

// The environment is the wire to child processes and scripts, which read
// these entries as they always have. This process also decides by them: a
// CLI's env and baseEnv are read and written by these names only through
// the accessors below. Environment maps built for another process or a
// fresh engine context still set or drop entries directly.
const (
	envOperationID         = "SUBYARD_OPERATION_ID"
	envSudoPreauthorized   = "SUBYARD_SUDO_PREAUTHORIZED"
	envNoAudit             = "SUBYARD_NO_AUDIT"
	envYardExplicit        = "SUBYARD_YARD_EXPLICIT"
	envSelectedYard        = "SUBYARD_YARD"
	envInventorySelector   = "SUBYARD_INVENTORY_SELECTOR"
	envPreserveVMReporting = "SUBYARD_PRESERVE_VM_REPORTING"
)

// operationID is the operation this invocation runs as; empty before one is
// assigned.
func (cli *CLI) operationID() string { return cli.env[envOperationID] }

func (cli *CLI) setOperationID(id string) { cli.env[envOperationID] = id }

// sudoPreauthorized: this process verified the operator's sudo authorization.
func (cli *CLI) sudoPreauthorized() bool { return cli.env[envSudoPreauthorized] == "1" }

func (cli *CLI) setSudoPreauthorized() { cli.env[envSudoPreauthorized] = "1" }

// noAudit: the command's own owner records it; the generic audit is skipped.
func (cli *CLI) noAudit() bool { return cli.env[envNoAudit] != "" }

func (cli *CLI) setNoAudit() { cli.env[envNoAudit] = "1" }

// yardExplicit: the operator selected the yard.
func (cli *CLI) yardExplicit() bool { return cli.env[envYardExplicit] != "" }

func (cli *CLI) setYardExplicit() { cli.env[envYardExplicit] = "1" }

// selectedYard is the yard selector this invocation runs for.
func (cli *CLI) selectedYard() string { return cli.env[envSelectedYard] }

func (cli *CLI) setSelectedYard(yard string) { cli.env[envSelectedYard] = yard }

// inventorySelector is the remote canonical selector an owner inventory
// route resolved.
func (cli *CLI) inventorySelector() string { return cli.env[envInventorySelector] }

func (cli *CLI) setInventorySelector(selector string) { cli.env[envInventorySelector] = selector }

// preserveVMReporting keeps reporting-only VM values through recovery.
func (cli *CLI) preserveVMReporting() bool { return cli.env[envPreserveVMReporting] == "1" }

func (cli *CLI) setPreserveVMReporting() { cli.env[envPreserveVMReporting] = "1" }
