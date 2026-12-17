// yaml-to-json decodes YAML test inputs supplied on stdin or as files.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"

	"go.yaml.in/yaml/v3"
)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(paths []string, input io.Reader, output io.Writer) error {
	encoder := json.NewEncoder(output)
	if len(paths) == 0 {
		return decode(input, encoder)
	}
	for _, path := range paths {
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		err = decode(file, encoder)
		file.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	return nil
}

func decode(input io.Reader, output *json.Encoder) error {
	var document any
	if err := yaml.NewDecoder(input).Decode(&document); err != nil {
		return err
	}
	return output.Encode(document)
}
