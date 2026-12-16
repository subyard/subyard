// Convert workflows to JSON for the Python contract tests.
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"go.yaml.in/yaml/v3"
)

func main() {
	workflows := make(map[string]map[string]any)
	for _, path := range os.Args[1:] {
		data, err := os.ReadFile(path)
		check(err)
		var workflow map[string]any
		check(yaml.Unmarshal(data, &workflow))
		workflows[path] = workflow
	}
	check(json.NewEncoder(os.Stdout).Encode(workflows))
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
