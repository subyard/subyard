// ci-apt-policy checks authored commands, including literal nested shell scripts.
package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

func main() {
	var scripts map[string]string
	err := json.NewDecoder(os.Stdin).Decode(&scripts)
	for _, name := range slices.Sorted(maps.Keys(scripts)) {
		if err == nil {
			err = check(scripts[name], name)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func check(script, name string) error {
	file, err := syntax.NewParser().Parse(strings.NewReader(script), name)
	if err != nil {
		return err
	}
	syntax.Walk(file, func(node syntax.Node) bool {
		stmt, ok := node.(*syntax.Stmt)
		if err != nil || !ok {
			return err == nil
		}
		call, ok := stmt.Cmd.(*syntax.CallExpr)
		if !ok {
			return true
		}
		var args []string
		for _, word := range call.Args {
			args = append(args, literal(word.Parts))
		}
		args = unwrap(args)
		if len(args) == 0 {
			return true
		}
		switch path.Base(args[0]) {
		case "apt", "apt-get", "aptitude":
			err = fmt.Errorf("%s:%d: %s bypasses apt-install.sh", name, stmt.Pos().Line(), args[0])
		case "bash", "sh", "dash", "zsh", "ksh":
			for i, arg := range args[1:] {
				if !strings.HasPrefix(arg, "-") || arg == "--" {
					break
				}
				if !strings.HasPrefix(arg, "--") && strings.ContainsRune(arg, 'c') && i+2 < len(args) {
					err = check(args[i+2], name+" (shell -c)")
					return err == nil
				}
			}
			for _, redirect := range stmt.Redirs {
				body := redirect.Hdoc
				if redirect.Op == syntax.WordHdoc {
					body = redirect.Word
				}
				if body != nil {
					err = check(literal(body.Parts), name+" (shell stdin)")
					if err != nil {
						return false
					}
				}
			}
		case "eval":
			err = check(strings.Join(args[1:], " "), name+" (eval)")
		}
		return err == nil
	})
	return err
}

func unwrap(args []string) []string {
	for len(args) > 0 && slices.Contains([]string{"sudo", "env", "command", "exec", "timeout"}, path.Base(args[0])) {
		wrapper := path.Base(args[0])
		args = args[1:]
		for len(args) > 0 && (strings.HasPrefix(args[0], "-") || strings.Contains(args[0], "=")) {
			option := args[0]
			args = args[1:]
			if wrapper == "command" && (option == "-v" || option == "-V") {
				return nil
			}
			if len(args) > 0 && (option == "-u" || option == "--user" || option == "-k" && wrapper == "timeout") {
				args = args[1:]
			}
		}
		if wrapper == "timeout" && len(args) > 0 {
			args = args[1:]
		}
	}
	return args
}

func literal(parts []syntax.WordPart) string {
	var result strings.Builder
	for _, part := range parts {
		switch part := part.(type) {
		case *syntax.Lit:
			result.WriteString(part.Value)
		case *syntax.SglQuoted:
			result.WriteString(part.Value)
		case *syntax.DblQuoted:
			result.WriteString(literal(part.Parts))
		default:
			result.WriteByte('?') // Preserve the position of a runtime expansion.
		}
	}
	return result.String()
}
