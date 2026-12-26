package cliutil

import (
	"flag"
	"strings"
)

type boolFlag interface {
	IsBoolFlag() bool
}

// ParseInterspersed parses flags anywhere in args (both before and after positional arguments),
// matching standard POSIX/GNU CLI expectations without external dependencies.
func ParseInterspersed(fs *flag.FlagSet, args []string) error {
	var flags []string
	var positionals []string

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positionals = append(positionals, args[i+1:]...)
			break
		}
		if len(arg) < 2 || arg[0] != '-' {
			positionals = append(positionals, arg)
			continue
		}

		// Handle -flag=value or --flag=value
		if strings.Contains(arg, "=") {
			flags = append(flags, arg)
			continue
		}

		name := strings.TrimLeft(arg, "-")
		f := fs.Lookup(name)
		flags = append(flags, arg)
		if f != nil {
			if bf, ok := f.Value.(boolFlag); ok && bf.IsBoolFlag() {
				continue
			}
			if i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
		}
	}

	reordered := make([]string, 0, len(flags)+len(positionals))
	reordered = append(reordered, flags...)
	reordered = append(reordered, positionals...)
	return fs.Parse(reordered)
}
