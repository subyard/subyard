package hostruntime

// MissingPackages returns the packages that the first root stage of yard init
// installs on any host because PATH lacks their command. Each package has the
// name of its command; scripts/01-install-incus.sh installs the same list.
func MissingPackages(path string) []string {
	var missing []string
	for _, tool := range []string{"jq", "git", "curl"} {
		if _, found := FindTool(tool, path); !found {
			missing = append(missing, tool)
		}
	}
	return missing
}
