package main

import (
	"aluna/minerva/experiments/cli/hivedocs"
	"os"
)

func main() { os.Exit(hivedocs.RunCLI(os.Args[1:], os.Stdout, os.Stderr)) }
