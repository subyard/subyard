package githubbroker

import (
	"context"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const githubHTTPS = "https://github.com/"

var pastBridge = regexp.MustCompile(`(?i)^https?://([^/@]*@)?(www\.)?github\.com(:[0-9]*)?/`)

type gitRewrite struct{ setting, from, to string }

// gitConflict finds a GitHub address that Git would contact over HTTP without
// the bridge: Git rewrites an address only once, so the result of a rewrite of
// the user, or an address with a user name, never reaches the bridge's own.
// It reports whether the command certainly uses that address. The message never
// shows an address, which may contain a password.
func gitConflict(ctx context.Context, command []string) (message string, certain bool) {
	var global, arguments []string
	switch filepath.Base(command[0]) {
	case "git":
		arguments = command[1:]
		for len(arguments) > 0 && strings.HasPrefix(arguments[0], "-") {
			count := 1
			if slices.Contains([]string{"-C", "-c", "--git-dir", "--work-tree", "--namespace", "--config-env"}, arguments[0]) {
				count = min(2, len(arguments))
			}
			global, arguments = append(global, arguments[:count]...), arguments[count:]
		}
		if len(arguments) == 0 || !slices.Contains([]string{"clone", "fetch", "pull", "push", "ls-remote", "remote", "submodule"}, arguments[0]) ||
			arguments[0] == "remote" && !slices.Contains(arguments, "update") {
			return "", false
		}
	case "gh":
		if len(command) < 2 || command[1] != "repo" && command[1] != "pr" {
			return "", false // no other gh command talks Git
		}
	}
	probe := gitCommand(ctx, append(global, "config", "--null", "--get-regexp", `^(url|remote)\.`)...)
	output, _ := probe.Output() // without settings there is nothing to rewrite
	fetch, push := []gitRewrite{}, []gitRewrite{}
	remotes, pushURL := [][3]string{}, map[string]bool{}
	for _, entry := range strings.Split(string(output), "\x00") {
		key, value, _ := strings.Cut(entry, "\n")
		section, rest, _ := strings.Cut(key, ".")
		dot := strings.LastIndex(rest, ".")
		if dot < 0 {
			continue
		}
		name, variable := rest[:dot], rest[dot+1:]
		setting := key
		if strings.Contains(name, "@") {
			setting = section + ".*." + variable
		}
		switch section + "." + variable {
		case "url.insteadof":
			fetch = append(fetch, gitRewrite{setting, value, name})
		case "url.pushinsteadof":
			push = append(push, gitRewrite{setting, value, name})
		case "remote.url", "remote.pushurl":
			remotes = append(remotes, [3]string{name, setting, value})
			pushURL[name] = pushURL[name] || variable == "pushurl"
		}
	}
	fetch = append(fetch, gitRewrite{"", githubHTTPS, "bridge:"})
	check := func(setting, address string, pushes bool) string {
		rewrite, matched := longestRewrite(push, address)
		if !pushes || !matched {
			rewrite, matched = longestRewrite(fetch, address)
		}
		if matched {
			address = rewrite.to + strings.TrimPrefix(address, rewrite.from)
			setting = rewrite.setting
		}
		if !pastBridge.MatchString(address) {
			return ""
		}
		return setting + " leads Git past the owner's broker; use " + githubHTTPS + "OWNER/REPO.git as the address"
	}
	named := false
	for index, argument := range arguments {
		if index == 0 || strings.HasPrefix(argument, "-") {
			continue
		}
		if strings.Contains(argument, ":") {
			for _, pushes := range []bool{false, arguments[0] == "push"} {
				if message = check("the address in the command", argument, pushes); message != "" {
					return message, true
				}
			}
		}
		named = named || slices.ContainsFunc(remotes, func(remote [3]string) bool { return remote[0] == argument })
	}
	if len(arguments) > 0 && arguments[0] == "clone" {
		return "", false // the remotes here are those of another repository
	}
	for _, remote := range remotes {
		if named && !slices.Contains(arguments, remote[0]) {
			continue
		}
		pushes := len(arguments) == 0 || arguments[0] == "push"
		for _, forPush := range []bool{false, pushes && !pushURL[remote[0]]} {
			if text := check(remote[1], remote[2], forPush); text != "" {
				return text, named || len(arguments) > 0 && len(remotes) == 1
			}
		}
	}
	return "", false
}

// longestRewrite picks what Git picks: the longest match, of equals the first.
func longestRewrite(rewrites []gitRewrite, address string) (best gitRewrite, matched bool) {
	for _, rewrite := range rewrites {
		if strings.HasPrefix(address, rewrite.from) && (!matched || len(rewrite.from) > len(best.from)) {
			best, matched = rewrite, true
		}
	}
	return best, matched
}
