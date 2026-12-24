package domain

// AdoptedInstallation is deliberately unreadable as creation ownership by older releases.
const AdoptedInstallation = "adopted-v1"

// AdoptionContext excludes released asset paths, which legitimately change
// during update and rollback; persisted owner and native identity remain bound.
func AdoptionContext(yard Context) Context {
	yard.Paths.RepositoryRoot = ""
	yard.Paths.ConfigDir = ""
	return yard
}
