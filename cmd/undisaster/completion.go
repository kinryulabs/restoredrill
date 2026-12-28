package main

import (
	"embed"
	"errors"
	"fmt"
	"io"

	"github.com/kinryulabs/undisaster/internal/config"
)

//go:embed completion
var completions embed.FS

// completion prints the script for a shell. The scripts call it back with "drills" for
// the names in the config; if that cannot be read there is nothing to suggest.
func completion(names []string, file string, out io.Writer) (int, error) {
	if len(names) == 1 {
		switch names[0] {
		case "bash", "zsh", "fish":
			script, err := completions.ReadFile("completion/undisaster." + names[0])
			if err != nil {
				return 2, err
			}
			_, err = out.Write(script)
			return 0, err
		case "drills":
			cfg, err := config.Load(file)
			if err != nil {
				return 2, nil
			}
			for _, d := range cfg.Drills {
				fmt.Fprintln(out, d.Name)
			}
			return 0, nil
		}
	}
	return 2, errors.New("name your shell: undisaster completion bash, zsh or fish")
}
