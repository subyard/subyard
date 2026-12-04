package domain

import "path/filepath"

// YardSSHSnippetName is the operator SSH client snippet of a yard, included
// from ~/.ssh/config by the same name.
func YardSSHSnippetName(yard string) string {
	if yard == "" || yard == "default" {
		return "subyard.config"
	}
	return "subyard-" + yard + ".config"
}

// YardNameArtifacts are the owner files keyed by a yard's name outside its
// configuration and state directories. Teardown removes them; rename moves
// the SSH snippet and drops the derived space cache files, so both use this
// one inventory.
type YardNameArtifacts struct {
	SSHSnippet string
	// SpaceCache holds the derived space cache and its lock and staging file.
	SpaceCache []string
}

func NameArtifacts(operatorHome, dataHome, yard string) YardNameArtifacts {
	suffix := ""
	if yard != "" && yard != "default" {
		suffix = "-" + yard
	}
	cache := filepath.Join(dataHome, "space"+suffix+".cache")
	return YardNameArtifacts{
		SSHSnippet: filepath.Join(operatorHome, ".ssh", YardSSHSnippetName(yard)),
		SpaceCache: []string{cache, cache + ".lock", cache + ".tmp"},
	}
}
